package logpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

type Reconciler struct {
	Kube    kubernetes.Interface
	Dynamic dynamic.Interface
	Options Options
}

type policyStatus struct {
	ObservedGeneration int64              `json:"observedGeneration"`
	WorkloadUID        types.UID          `json:"workloadUID,omitempty"`
	Pipelines          []string           `json:"pipelines,omitempty"`
	ResolvedSLS        *SLS               `json:"resolvedSLS,omitempty"`
	Conditions         []metav1.Condition `json:"conditions"`
}

type progress struct {
	uid             types.UID
	pipelines       []string
	templateApplied bool
	storageReady    bool
	rulesReady      bool
	resolvedSLS     *SLS
	reason          string
	message         string
}

func (r *Reconciler) Reconcile(ctx context.Context, policy *unstructured.Unstructured) error {
	if policy.GetDeletionTimestamp() != nil {
		return nil
	}
	state, err := r.reconcile(ctx, policy)
	if err != nil {
		state.reason = "ReconcileError"
		state.message = err.Error()
	}
	if statusErr := r.updateStatus(ctx, policy, state); statusErr != nil &&
		!apierrors.IsConflict(statusErr) && !apierrors.IsNotFound(statusErr) {
		return fmt.Errorf("update LogPolicy status: %w", statusErr)
	}
	return err
}

func (r *Reconciler) reconcile(ctx context.Context, policy *unstructured.Unstructured) (progress, error) {
	ns := policy.GetNamespace()
	oldUID, _, _ := unstructured.NestedString(policy.Object, "status", "workloadUID")
	state := progress{uid: types.UID(oldUID), templateApplied: appliedBefore(policy)}
	block := func(reason, message string) (progress, error) {
		state.reason, state.message = reason, message
		return state, nil
	}
	if policy.GetUID() == "" || ns == "" || strings.HasPrefix(ns, "kube-") ||
		ns == "crolord-logpolicy-system" || strings.HasPrefix(ns, "ack-sls-") && strings.HasSuffix(ns, "-system") {
		return block("InvalidTarget", "Select a Deployment in an application namespace.")
	}
	spec, err := decodeSpec(policy, r.Options)
	if err != nil {
		return block("InvalidSpec", err.Error())
	}
	deps := r.Kube.AppsV1().Deployments(ns)
	current, err := deps.Get(ctx, spec.TargetRef.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return block("TargetMissing", "The referenced Deployment does not exist.")
	}
	if err != nil {
		return state, err
	}
	if state.uid != "" && state.uid != current.UID {
		return block("TargetReplaced", "The Deployment UID changed. Use a new policy after checking the replacement.")
	}
	state.uid = current.UID
	if current.DeletionTimestamp != nil || current.Labels["online.memorylogs.example.com/candidate"] != "" {
		return block("InvalidTarget", "Choose the original Deployment rather than an old candidate or deleting Deployment.")
	}
	if message := unsafeRollout(current); message != "" {
		return block("UnsafeRollout", message)
	}
	ownsTemplate := current.Spec.Template.Annotations[PolicyUIDAnnotation] == string(policy.GetUID())
	if state.templateApplied && !ownsTemplate {
		return block("TargetOwnershipRemoved", "A previously applied policy marker was removed from the Deployment template.")
	}
	state.templateApplied = ownsTemplate
	if !ownsTemplate {
		conflict, err := r.conflictingPolicy(ctx, policy, spec.TargetRef.Name)
		if err != nil {
			return state, err
		}
		if conflict != "" {
			return block("TargetConflict", "Another LogPolicy targets this Deployment: "+conflict)
		}
	}
	desired, err := PlanTemplate(&current.Spec.Template, policy.GetUID(), spec, r.Options)
	if err != nil {
		return block("TemplateRejected", err.Error())
	}
	for _, container := range current.Spec.Template.Spec.Containers {
		if container.Name != SidecarContainerName {
			spec.ContainerNames = append(spec.ContainerNames, container.Name)
		}
	}
	storage, err := VerifyStorageForTemplate(ctx, r.Kube, spec, &desired.Spec)
	if err != nil {
		return block("WaitingForVerifiedStorage", err.Error())
	}
	state.storageReady = true
	_, explicitSLS, _ := unstructured.NestedFieldNoCopy(policy.Object, "spec", "sls")
	_, pinnedSLS, _ := unstructured.NestedFieldNoCopy(policy.Object, "status", "resolvedSLS")
	if !explicitSLS && !pinnedSLS {
		// Use the next observed policy, after a resource-version-checked status write,
		// before creating rules. Platform-default changes must never reroute a policy.
		state.resolvedSLS = &spec.SLS
		return block("DestinationResolved", "The platform SLS destination is pinned for this policy.")
	}

	options := r.Options
	if options.MachineGroup == "" {
		options.MachineGroup = storage.daemonSetGroup
	}
	expected, err := BuildPipelines(ns, policy.GetUID(), spec, options)
	if err != nil {
		return block("InvalidPipeline", err.Error())
	}
	for _, pipeline := range expected {
		state.pipelines = append(state.pipelines, pipeline.GetName())
	}
	ok, message, err := r.ensurePipelines(ctx, policy, spec, options.MachineGroup, expected)
	if err != nil {
		return state, err
	}
	state.rulesReady = ok
	if !ok {
		return block("WaitingForPipelines", message)
	}

	if !equality.Semantic.DeepEqual(current.Spec.Template, desired) {
		if !deploymentSettled(current) {
			return block("TargetRolling", "Wait for the current Deployment rollout before applying LogPolicy.")
		}
		patch, err := workloadPatch(current, desired)
		if err != nil {
			return state, err
		}
		preview, err := deps.Patch(ctx, current.Name, types.StrategicMergePatchType, patch,
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}, FieldManager: "crolord-logpolicy"})
		if err != nil {
			return state, fmt.Errorf("validate Deployment template patch: %w", err)
		}
		if preview.UID != current.UID || !equality.Semantic.DeepDerivative(desired, preview.Spec.Template) ||
			!equality.Semantic.DeepEqual(current.Spec.Selector, preview.Spec.Selector) ||
			!equality.Semantic.DeepEqual(current.Spec.Replicas, preview.Spec.Replicas) ||
			!equality.Semantic.DeepEqual(current.Spec.Strategy, preview.Spec.Strategy) {
			return block("AdmissionChangedPlan", "A Deployment admission hook changed the planned template, selector, replica count or update strategy.")
		}
		if (spec.SharedNode != "" || len(spec.SharedNodes) > 0) && (preview.Spec.Template.Spec.NodeName != "" ||
			!equality.Semantic.DeepEqual(desired.Spec.Affinity, preview.Spec.Template.Spec.Affinity)) {
			return block("AdmissionChangedPlan", "A Deployment admission hook changed the planned shared-node placement.")
		}
		if len(spec.SharedNodes) > 0 && (preview.Spec.Template.Spec.SchedulerName != "" &&
			preview.Spec.Template.Spec.SchedulerName != core.DefaultSchedulerName ||
			!equality.Semantic.DeepEqual(desired.Spec.NodeSelector, preview.Spec.Template.Spec.NodeSelector)) {
			return block("AdmissionChangedPlan", "A Deployment admission hook changed the shared-node selector or scheduler.")
		}
		active, err := r.Dynamic.Resource(PolicyResource).Namespace(ns).Get(ctx, policy.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return block("PolicyRemoved", "The policy was removed before the rollout could be submitted.")
		}
		if err != nil {
			return state, err
		}
		if active.GetUID() != policy.GetUID() || active.GetDeletionTimestamp() != nil {
			return block("PolicyRemoved", "The policy identity changed before the rollout could be submitted.")
		}
		if active.GetAnnotations()[SharedNodeAnnotation] != spec.SharedNode {
			return block("PlacementChanged", "The policy shared-node selection changed before the rollout could be submitted.")
		}
		if len(spec.SharedNodes) > 0 {
			fresh, err := decodeSpec(active, r.Options)
			if err != nil || active.GetGeneration() != policy.GetGeneration() ||
				!slices.Equal(fresh.SharedNodes, spec.SharedNodes) || fresh.SLS != spec.SLS {
				return block("PlacementChanged", "The shared-node policy changed before the rollout could be submitted.")
			}
			checked, err := VerifyStorageForTemplate(ctx, r.Kube, spec, &preview.Spec.Template.Spec)
			if err != nil {
				state.storageReady = false
				return block("WaitingForVerifiedStorage", err.Error())
			}
			if checked.daemonSetGroup != storage.daemonSetGroup {
				state.rulesReady = false
				return block("WaitingForPipelines", "The LoongCollector machine group changed during preflight.")
			}
		}
		if _, err := deps.Patch(ctx, current.Name, types.StrategicMergePatchType, patch,
			metav1.PatchOptions{FieldManager: "crolord-logpolicy"}); err != nil {
			return state, fmt.Errorf("patch existing Deployment template: %w", err)
		}
		state.templateApplied = true
		return block("TargetRolling", "Deployment template updated. Waiting for the original workload controller to roll the Pods.")
	}

	if !deploymentSettled(current) {
		return block("TargetRolling", "Waiting for the existing Deployment rollout and available replicas.")
	}
	message, err = r.checkPods(ctx, current, storage.nodes)
	if err != nil {
		return state, err
	}
	if message != "" {
		return block("WaitingForPods", message)
	}
	return block("WorkloadReady", "Deployment rolled out on verified nodes and SLS configuration was acknowledged. Confirm log delivery with a test marker.")
}

func appliedBefore(policy *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(policy.Object, "status", "conditions")
	for _, value := range conditions {
		condition, ok := value.(map[string]any)
		if ok && condition["type"] == "TemplateApplied" && condition["status"] == "True" {
			return true
		}
	}
	return false
}

func (r *Reconciler) conflictingPolicy(ctx context.Context, policy *unstructured.Unstructured, target string) (string, error) {
	list, err := r.Dynamic.Resource(PolicyResource).Namespace(policy.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for _, candidate := range list.Items {
		if candidate.GetUID() == policy.GetUID() || candidate.GetDeletionTimestamp() != nil {
			continue
		}
		name, _, _ := unstructured.NestedString(candidate.Object, "spec", "targetRef", "name")
		kind, _, _ := unstructured.NestedString(candidate.Object, "spec", "targetRef", "kind")
		if name == target && kind == "Deployment" {
			return candidate.GetName(), nil
		}
	}
	return "", nil
}

func unsafeRollout(deployment *apps.Deployment) string {
	if deployment.Spec.Paused || (deployment.Spec.Strategy.Type != "" && deployment.Spec.Strategy.Type != apps.RollingUpdateDeploymentStrategyType) {
		return "Target must allow a RollingUpdate and cannot be paused."
	}
	replicas := deploymentReplicas(deployment)
	if replicas < 1 {
		return "Target must have at least one desired replica."
	}
	maxUnavailable, maxSurge := intstr.FromString("25%"), intstr.FromString("25%")
	if strategy := deployment.Spec.Strategy.RollingUpdate; strategy != nil {
		if strategy.MaxUnavailable != nil {
			maxUnavailable = *strategy.MaxUnavailable
		}
		if strategy.MaxSurge != nil {
			maxSurge = *strategy.MaxSurge
		}
	}
	unavailable, errUnavailable := intstr.GetScaledValueFromIntOrPercent(&maxUnavailable, int(replicas), false)
	surge, errSurge := intstr.GetScaledValueFromIntOrPercent(&maxSurge, int(replicas), true)
	if errUnavailable != nil || errSurge != nil || unavailable != 0 || surge < 1 {
		return "A safe rollout requires effective maxUnavailable=0 and maxSurge>=1 with capacity for a new Pod."
	}
	return ""
}

func (r *Reconciler) ensurePipelines(ctx context.Context, policy *unstructured.Unstructured, spec PolicySpec, daemonSetGroup string, expected []*unstructured.Unstructured) (bool, string, error) {
	client := r.Dynamic.Resource(PipelineResource)
	var pending string
	for index, next := range expected {
		// Native stdio is the first rule, followed by the mode's file rules.
		usesDaemonSet := index == 0 || spec.Mode == ModeDaemonSet
		if usesDaemonSet {
			setPipelineMachineGroup(next, daemonSetGroup)
		}
		live, err := client.Get(ctx, next.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			if _, err := client.Create(ctx, next, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
				return false, next.GetName() + " was created concurrently; rechecking its configuration.", nil
			} else if err != nil {
				return false, "", err
			}
			pending = next.GetName() + " is awaiting the SLS operator acknowledgement."
			continue
		}
		if err != nil {
			return false, "", err
		}
		if live.GetDeletionTimestamp() != nil || live.GetAnnotations()[PolicyUIDAnnotation] != string(policy.GetUID()) {
			return false, next.GetName() + " has conflicting ownership.", nil
		}
		if index == 0 && r.Options.MachineGroup == "" && len(spec.SharedNodes) == 0 {
			// Keep the group already recorded on the owned stdio rule when a
			// 0.3.0 installation removes its explicit Helm override. Reuse it
			// for DaemonSet file rules as well, without touching applied rules.
			liveGroup, _, err := unstructured.NestedFieldNoCopy(live.Object, "spec", "machineGroups")
			group, ok := singleMachineGroup(liveGroup)
			if err != nil || !ok || group == PolicyIdentity(policy.GetUID()) {
				return false, next.GetName() + " has an invalid DaemonSet machine group.", nil
			}
			daemonSetGroup = group
			setPipelineMachineGroup(next, group)
		}
		if diff := PipelineSpecDifference(next.GetName(), r.Options.AccountID, next.Object["spec"], live.Object["spec"]); diff != "" {
			return false, next.GetName() + " differs from the requested configuration at " + diff + ".", nil
		}
		if ready, detail := PipelineReady(live, r.Options.AccountID); !ready {
			pending = next.GetName() + ": " + detail
		}
	}
	return len(expected) != 0 && pending == "", pending, nil
}

func (r *Reconciler) updateStatus(ctx context.Context, policy *unstructured.Unstructured, state progress) error {
	if state.reason == "" {
		return fmt.Errorf("missing reconciliation status reason")
	}
	next := policy.DeepCopy()
	old, _, _ := unstructured.NestedMap(next.Object, "status")
	var status policyStatus
	if old != nil {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(old, &status); err != nil {
			return err
		}
	}
	status.ObservedGeneration = policy.GetGeneration()
	if state.uid != "" {
		status.WorkloadUID = state.uid
	}
	if len(state.pipelines) != 0 {
		status.Pipelines = state.pipelines
	}
	if state.resolvedSLS != nil && status.ResolvedSLS == nil {
		status.ResolvedSLS = state.resolvedSLS
	}
	update := func(kind string, ok bool, reason, message string) {
		condition := metav1.ConditionFalse
		if ok {
			condition = metav1.ConditionTrue
		}
		// A status message should never echo a full admitted manifest or cloud response.
		message = strings.ToValidUTF8(message, "")
		if len(message) > 2048 {
			message = strings.ToValidUTF8(message[:2048], "")
		}
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: kind, Status: condition, ObservedGeneration: status.ObservedGeneration,
			Reason: reason, Message: message,
		})
	}
	update("TemplateApplied", state.templateApplied, "WorkloadBinding", "Tracks whether the original Deployment received this policy.")
	update("StorageReady", state.storageReady, "NodeAttestation", "Tracks verified node CRI storage and active collector storage.")
	update("PipelinesReady", state.rulesReady, "VendorAcknowledgement", "Tracks acknowledgement of the requested SLS configuration.")
	update("Ready", state.reason == "WorkloadReady", state.reason, state.message)
	value, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&status)
	if err != nil || equality.Semantic.DeepEqual(old, value) {
		return err
	}
	if err := unstructured.SetNestedMap(next.Object, value, "status"); err != nil {
		return err
	}
	_, err = r.Dynamic.Resource(PolicyResource).Namespace(policy.GetNamespace()).UpdateStatus(ctx, next, metav1.UpdateOptions{})
	return err
}

func workloadPatch(current *apps.Deployment, template core.PodTemplateSpec) ([]byte, error) {
	before, err := json.Marshal(current)
	if err != nil {
		return nil, err
	}
	changed := current.DeepCopy()
	changed.Spec.Template = template
	after, err := json.Marshal(changed)
	if err != nil {
		return nil, err
	}
	diff, err := strategicpatch.CreateTwoWayMergePatch(before, after, apps.Deployment{})
	if err != nil {
		return nil, err
	}
	var patch map[string]any
	if err := json.Unmarshal(diff, &patch); err != nil {
		return nil, err
	}
	patch["metadata"] = map[string]any{"resourceVersion": current.ResourceVersion}
	return json.Marshal(patch)
}
