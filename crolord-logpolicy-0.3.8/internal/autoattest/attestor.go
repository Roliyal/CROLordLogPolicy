package autoattest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	admission "k8s.io/api/admissionregistration/v1"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"roliyal.com/crolord/logpolicy/internal/logpolicy"
)

const (
	attestationProbeName     = "crolord-logpolicy-node-probe"
	attestationProbeLabel    = "app.kubernetes.io/name"
	attestationContainerName = "node-probe"
	attestationGuardName     = "crolord-logpolicy-node-attestation"
	attestationAccountName   = "crolord-logpolicy-node-attestor"
	attestationDryRunLabel   = "logging.crolord.roliyal.com/attestation-dry-run"
	automaticOwnerAnnotation = "logging.crolord.roliyal.com/automatic-attestation"
	automaticOwnerVersion    = "v1"
	evidenceGrace            = 75 * time.Second
	maxProofBytes            = 2048
	maxEvidenceWorkers       = 8
)

var (
	attestationImage = regexp.MustCompile(`^[a-z0-9][a-z0-9:.\-]*(/[a-z0-9][a-z0-9._-]*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]*)?@sha256:[a-f0-9]{64}$`)
	attestationPath  = regexp.MustCompile(`^/var/(log|lib)/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
)

type AttestorOptions struct {
	Namespace           string
	Image               string
	CachePath           string
	Collector           logpolicy.CollectorRef
	AdoptExistingProofs bool
}

type attestor struct {
	kube           kubernetes.Interface
	options        AttestorOptions
	read           func(context.Context, string) ([]byte, error)
	collectorReady func(context.Context) (map[string]struct{}, error)
	now            func() time.Time
	missingSince   map[types.UID]time.Time
}

// RunAttestor validates storage evidence from the platform's node probe and
// reconciles the dedicated nodes' boot-scoped attestation metadata.
func RunAttestor(ctx context.Context, kube kubernetes.Interface, options AttestorOptions) error {
	if len(validation.IsDNS1123Label(options.Namespace)) != 0 || !attestationImage.MatchString(options.Image) ||
		path.Clean(options.CachePath) != options.CachePath || !attestationPath.MatchString(options.CachePath) ||
		options.Collector.Namespace == "" || options.Collector.Name == "" || options.Collector.Container == "" {
		return fmt.Errorf("configure the attestation namespace, immutable probe image, canonical cache path and existing ACK collector")
	}
	a := attestor{kube: kube, options: options, now: time.Now, missingSince: make(map[types.UID]time.Time)}
	a.read = a.readLatestProof
	a.collectorReady = func(ctx context.Context) (map[string]struct{}, error) {
		return logpolicy.ReadyCollectorNodes(ctx, kube, options.Collector, options.CachePath)
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := a.reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("node attestation reconciliation delayed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func (a *attestor) reconcile(ctx context.Context) error {
	selector := labels.Set{
		core.LabelOSStable:       "linux",
		core.LabelTopologyRegion: "us-west-1",
		logpolicy.NodePoolLabel:  "dedicated",
	}.AsSelector()
	nodes, err := a.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return fmt.Errorf("list dedicated logging nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		clear(a.missingSince)
		return nil
	}

	probes := make(map[string]*core.Pod)
	daemon, probeErr := a.kube.AppsV1().DaemonSets(a.options.Namespace).Get(ctx, attestationProbeName, metav1.GetOptions{})
	if probeErr == nil {
		probes, probeErr = a.readyProbes(ctx, daemon)
	}
	collectors, collectorErr := a.collectorReady(ctx)
	type result struct {
		since time.Time
		err   error
	}
	results := make([]result, len(nodes.Items))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range min(len(nodes.Items), maxEvidenceWorkers) {
		workers.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				node := &nodes.Items[i]
				_, collectorReady := collectors[node.Name]
				results[i].since, results[i].err = a.reconcileNode(ctx, node, probes[node.Name], collectorErr == nil && collectorReady)
			}
		})
	}
	for i := 0; i < len(nodes.Items) && ctx.Err() == nil; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
		}
	}
	close(jobs)
	workers.Wait()
	if ctx.Err() != nil {
		return nil
	}

	// Workers only read the previous grace periods, then each result replaces
	// its node's grace period after all outstanding checks have finished.
	remaining := make(map[types.UID]time.Time)
	for i, checked := range results {
		node := &nodes.Items[i]
		if !checked.since.IsZero() {
			remaining[node.UID] = checked.since
		}
		if checked.err != nil {
			slog.Warn("node attestation reconcile delayed", "node", node.Name, "error", checked.err)
		}
	}
	a.missingSince = remaining
	return errors.Join(probeErr, collectorErr)
}

func (a *attestor) readyProbes(ctx context.Context, daemon *apps.DaemonSet) (map[string]*core.Pod, error) {
	if daemon.UID == "" || daemon.DeletionTimestamp != nil || daemon.Status.ObservedGeneration < daemon.Generation ||
		daemon.Spec.Template.Labels[attestationProbeLabel] != attestationProbeName || !a.probeContainer(daemon.Spec.Template.Spec) {
		return nil, fmt.Errorf("the probe DaemonSet template is not current or does not match the configured probe")
	}
	pods := a.kube.CoreV1().Pods(a.options.Namespace)
	options := metav1.ListOptions{LabelSelector: attestationProbeLabel + "=" + attestationProbeName, Limit: 100}
	probes := make(map[string]*core.Pod)
	for ctx.Err() == nil {
		list, err := pods.List(ctx, options)
		if err != nil {
			return nil, fmt.Errorf("list node probe Pods: %w", err)
		}
		for i := range list.Items {
			pod := &list.Items[i]
			if !a.probeReady(pod, daemon.UID) || !probeEnvironmentMatches(daemon.Spec.Template.Spec, pod.Spec) {
				continue
			}
			if _, found := probes[pod.Spec.NodeName]; found {
				// Use grace when two replacement Pods could be the source.
				probes[pod.Spec.NodeName] = nil
				continue
			}
			probes[pod.Spec.NodeName] = pod
		}
		if list.Continue == "" {
			return probes, nil
		}
		options.Continue = list.Continue
	}
	return nil, ctx.Err()
}

func (a attestor) probeContainer(spec core.PodSpec) bool {
	for _, container := range spec.Containers {
		if container.Name == attestationContainerName {
			return container.Image == a.options.Image && len(container.Args) == 0 &&
				slices.Equal(container.Command, []string{"/controller", "--node-probe"}) && trustedProbeSpec(spec, a.options.CachePath)
		}
	}
	return false
}

func (a attestor) probeReady(pod *core.Pod, daemonUID types.UID) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	if pod.UID == "" || pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" || pod.Namespace != a.options.Namespace ||
		pod.Labels[attestationProbeLabel] != attestationProbeName || pod.Status.Phase != core.PodRunning ||
		owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "DaemonSet" || owner.Name != attestationProbeName ||
		owner.UID != daemonUID || !a.probeContainer(pod.Spec) {
		return false
	}
	return slices.ContainsFunc(pod.Status.Conditions, func(condition core.PodCondition) bool {
		return condition.Type == core.PodReady && condition.Status == core.ConditionTrue
	}) && slices.ContainsFunc(pod.Status.ContainerStatuses, func(status core.ContainerStatus) bool {
		return status.Name == attestationContainerName && status.Ready && status.State.Running != nil
	})
}

func dedicatedReadyNode(node *core.Node) bool {
	if node.Status.NodeInfo.BootID == "" || node.Status.NodeInfo.OperatingSystem != "linux" {
		return false
	}
	return slices.ContainsFunc(node.Status.Conditions, func(condition core.NodeCondition) bool {
		return condition.Type == core.NodeReady && condition.Status == core.ConditionTrue
	}) && slices.ContainsFunc(node.Spec.Taints, func(taint core.Taint) bool {
		return taint.Key == logpolicy.MemoryNodeTaint && taint.Value == "required" && taint.Effect == core.TaintEffectNoSchedule
	})
}

func (a *attestor) reconcileNode(ctx context.Context, node *core.Node, pod *core.Pod, collectorReady bool) (time.Time, error) {
	owner, ownedKey := node.Annotations[automaticOwnerAnnotation]
	owned := owner == automaticOwnerVersion
	_, shared := node.Labels[logpolicy.SharedNodeLabel]
	_, labeled := node.Labels[logpolicy.VerifiedNodeLabel]
	boot, hasBoot := node.Annotations[logpolicy.VerifiedBootID]
	cache, hasCache := node.Annotations[logpolicy.VerifiedCachePath]
	approval := labeled || hasBoot || hasCache
	if node.UID == "" || node.DeletionTimestamp != nil || node.ResourceVersion == "" || shared ||
		ownedKey && !owned || !owned && approval && !a.options.AdoptExistingProofs {
		return time.Time{}, nil
	}
	currentBoot := node.Status.NodeInfo.BootID
	if owned && approval && (cache != a.options.CachePath || currentBoot != "" && boot != currentBoot) {
		return a.withdraw(ctx, node, "the node boot or cache path changed")
	}

	proof, err := a.recentProof(ctx, node.Name, pod)
	if err == nil && !proof.Ready && owned && approval {
		return a.withdraw(ctx, node, "the trusted probe reported failed storage verification")
	}
	if err != nil || !dedicatedReadyNode(node) || !collectorReady || !proof.Ready || proof.BootID != currentBoot {
		if !owned || !approval {
			return time.Time{}, err
		}
		since := a.missingSince[node.UID]
		if since.IsZero() {
			since = a.now()
		}
		if a.now().Sub(since) < evidenceGrace {
			return since, nil
		}
		return a.withdrawSince(ctx, node, "the probe or ACK collector did not confirm storage within the grace interval", since)
	}
	if owned && node.Labels[logpolicy.VerifiedNodeLabel] == "true" && boot == currentBoot && cache == a.options.CachePath {
		return time.Time{}, nil
	}
	return time.Time{}, a.writeApproval(ctx, node, &proof)
}

func (a *attestor) recentProof(ctx context.Context, nodeName string, pod *core.Pod) (Proof, error) {
	if pod == nil {
		return Proof{}, fmt.Errorf("a trusted Ready storage probe is not available")
	}
	data, err := a.read(ctx, pod.Name)
	if err != nil {
		return Proof{}, err
	}
	var proof Proof
	if len(data) > maxProofBytes || json.Unmarshal(data, &proof) != nil {
		return Proof{}, fmt.Errorf("invalid node probe proof format")
	}
	now := a.now()
	if proof.Version != 1 || proof.NodeName != nodeName || proof.PodUID != string(pod.UID) || proof.CachePath != a.options.CachePath ||
		proof.CheckedAt.IsZero() || proof.CheckedAt.Before(now.Add(-time.Minute)) || proof.CheckedAt.After(now.Add(10*time.Second)) {
		return Proof{}, fmt.Errorf("node proof does not match the running probe, cache path or freshness requirements")
	}
	return proof, nil
}

func (a *attestor) withdraw(ctx context.Context, node *core.Node, reason string) (time.Time, error) {
	return a.withdrawSince(ctx, node, reason, a.missingSince[node.UID])
}

func (a *attestor) withdrawSince(ctx context.Context, node *core.Node, reason string, since time.Time) (time.Time, error) {
	if err := a.writeApproval(ctx, node, nil); err != nil {
		return since, err
	}
	slog.Info("withdrew automatic node storage approval", "node", node.Name, "reason", reason)
	return time.Time{}, nil
}

func (a *attestor) writeApproval(ctx context.Context, node *core.Node, proof *Proof) error {
	if err := a.verifyGuard(ctx); err != nil {
		return err
	}
	if err := a.verifyGuardDeniesUnsafePatch(ctx, node); err != nil {
		return err
	}
	labels := map[string]any{logpolicy.VerifiedNodeLabel: nil}
	annotations := map[string]any{logpolicy.VerifiedBootID: nil, logpolicy.VerifiedCachePath: nil}
	if proof != nil {
		if proof.CheckedAt.Before(a.now().Add(-time.Minute)) {
			return fmt.Errorf("node proof expired while checking admission")
		}
		labels[logpolicy.VerifiedNodeLabel] = "true"
		annotations[logpolicy.VerifiedBootID] = proof.BootID
		annotations[logpolicy.VerifiedCachePath] = proof.CachePath
		annotations[automaticOwnerAnnotation] = automaticOwnerVersion
	}
	patch := map[string]any{"metadata": map[string]any{
		"resourceVersion": node.ResourceVersion, "labels": labels, "annotations": annotations,
	}}
	encoded, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if _, err := a.kube.CoreV1().Nodes().Patch(ctx, node.Name, types.MergePatchType, encoded, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("apply boot-scoped node proof: %w", err)
	}
	if proof != nil {
		slog.Info("verified dedicated logging node storage", "node", node.Name, "bootID", proof.BootID)
	}
	return nil
}

func (a attestor) verifyGuardDeniesUnsafePatch(ctx context.Context, node *core.Node) error {
	marker := "probe"
	if node.Labels[attestationDryRunLabel] == marker {
		marker = "probe-changed"
	}
	patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{"%s":"%s"}}}`, attestationDryRunLabel, marker))
	_, err := a.kube.CoreV1().Nodes().Patch(ctx, node.Name, types.MergePatchType, patch, metav1.PatchOptions{
		DryRun: []string{metav1.DryRunAll},
	})
	denial := "ValidatingAdmissionPolicy '" + attestationGuardName + "' with binding '" + attestationGuardName + "' denied request"
	if (apierrors.IsForbidden(err) || apierrors.IsInvalid(err)) && strings.Contains(err.Error(), denial) {
		return nil
	}
	return fmt.Errorf("the installed attestation admission policy did not deny a restricted server dry-run")
}

func (a attestor) readLatestProof(ctx context.Context, pod string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tail, maxBytes := int64(1), int64(maxProofBytes+1)
	request := a.kube.CoreV1().Pods(a.options.Namespace).GetLogs(pod, &core.PodLogOptions{
		Container: attestationContainerName, TailLines: &tail, LimitBytes: &maxBytes,
	})
	stream, err := request.Stream(ctx)
	if err != nil {
		return nil, fmt.Errorf("read latest probe log: %w", err)
	}
	defer stream.Close()
	data, err := io.ReadAll(io.LimitReader(stream, maxBytes))
	if err != nil {
		return nil, fmt.Errorf("read node proof body: %w", err)
	}
	return data, nil
}

func (a attestor) verifyGuard(ctx context.Context) error {
	client := a.kube.AdmissionregistrationV1()
	policy, err := client.ValidatingAdmissionPolicies().Get(ctx, attestationGuardName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read node attestation admission policy: %w", err)
	}
	if policy.DeletionTimestamp != nil || policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admission.Fail ||
		policy.Spec.ParamKind != nil || len(policy.Spec.Validations) == 0 ||
		(policy.Status.TypeChecking != nil && len(policy.Status.TypeChecking.ExpressionWarnings) != 0) ||
		!matchesNodeUpdateRule(policy.Spec.MatchConstraints) {
		return fmt.Errorf("node attestation admission policy is not active for Node updates")
	}
	principal := "request.userInfo.username == 'system:serviceaccount:" + a.options.Namespace + ":" + attestationAccountName + "'"
	conditions := policy.Spec.MatchConditions
	if len(conditions) != 1 || strings.TrimSpace(conditions[0].Expression) != principal {
		return fmt.Errorf("node attestation admission policy does not match only the installed attestor ServiceAccount")
	}
	binding, err := client.ValidatingAdmissionPolicyBindings().Get(ctx, attestationGuardName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read node attestation admission binding: %w", err)
	}
	if binding.DeletionTimestamp != nil || binding.Spec.PolicyName != attestationGuardName || binding.Spec.ParamRef != nil ||
		binding.Spec.MatchResources != nil || !slices.Contains(binding.Spec.ValidationActions, admission.Deny) {
		return fmt.Errorf("node attestation admission binding does not enforce the installed guard")
	}
	return nil
}

func matchesNodeUpdateRule(match *admission.MatchResources) bool {
	if match == nil || len(match.ExcludeResourceRules) != 0 || len(match.ResourceRules) != 1 ||
		!emptySelector(match.NamespaceSelector) || !emptySelector(match.ObjectSelector) {
		return false
	}
	rule := match.ResourceRules[0]
	return len(rule.ResourceNames) == 0 && (rule.Scope == nil || *rule.Scope == admission.ClusterScope || *rule.Scope == admission.AllScopes) &&
		slices.Equal(rule.APIGroups, []string{""}) && slices.Equal(rule.APIVersions, []string{"v1"}) &&
		slices.Equal(rule.Resources, []string{"nodes"}) && slices.Equal(rule.Operations, []admission.OperationType{admission.Update})
}

func emptySelector(selector *metav1.LabelSelector) bool {
	return selector == nil || len(selector.MatchLabels)+len(selector.MatchExpressions) == 0
}
