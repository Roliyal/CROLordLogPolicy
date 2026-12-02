package autoattest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	admission "k8s.io/api/admissionregistration/v1"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"roliyal.com/crolord/logpolicy/internal/logpolicy"
)

func TestAttestorPatchesOnlyBootProofOnDedicatedNode(t *testing.T) {
	ctx := context.Background()
	fixture := newAttestorFixture()
	fixture.node.Spec.Unschedulable = true
	a, kube := fixture.client(t)
	if err := a.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	node, err := kube.CoreV1().Nodes().Get(ctx, fixture.node.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if node.Labels[logpolicy.VerifiedNodeLabel] != "true" || node.Annotations[logpolicy.VerifiedBootID] != fixture.proof.BootID ||
		node.Annotations[automaticOwnerAnnotation] != automaticOwnerVersion ||
		node.Annotations[logpolicy.VerifiedCachePath] != fixture.proof.CachePath || node.Labels["operator-keep"] != "label" ||
		node.Annotations["operator-keep"] != "annotation" || !reflect.DeepEqual(node.Spec, fixture.node.Spec) {
		t.Fatalf("unexpected node mutation: labels=%v annotations=%v spec=%#v", node.Labels, node.Annotations, node.Spec)
	}
	patches := nodePatches(kube)
	if len(patches) != 1 || patches[0].GetPatchType() != types.MergePatchType || fixture.dryRuns != 1 {
		t.Fatalf("expected exactly one optimistic merge patch, got %+v", patches)
	}
	var payload map[string]any
	if err := json.Unmarshal(patches[0].GetPatch(), &payload); err != nil {
		t.Fatal(err)
	}
	metadata := payload["metadata"].(map[string]any)
	if len(payload) != 1 || len(metadata) != 3 || metadata["resourceVersion"] != fixture.node.ResourceVersion ||
		len(metadata["labels"].(map[string]any)) != 1 || len(metadata["annotations"].(map[string]any)) != 3 {
		t.Fatalf("patch identity or scope is incorrect: %v", payload)
	}
	if err := a.reconcile(ctx); err != nil || fixture.reads != 2 || fixture.dryRuns != 1 || len(nodePatches(kube)) != 1 {
		t.Fatalf("already current boot proof was rewritten: reads=%d err=%v", fixture.reads, err)
	}
	var lists, gets int
	for _, action := range kube.Actions() {
		if action.Matches("list", "nodes") {
			lists++
		} else if action.Matches("get", "nodes") {
			gets++
		}
	}
	if lists != 2 || gets != 1 {
		t.Fatalf("expected one batched Node list per cycle and only the test's explicit Node GET: lists=%d gets=%d", lists, gets)
	}
}

func TestAttestorRejectsUntrustedOrStaleProof(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*attestorFixture)
	}{
		{"falsified DaemonSet owner", func(f *attestorFixture) { f.pod.OwnerReferences[0].UID = "other-owner" }},
		{"different image", func(f *attestorFixture) { f.pod.Spec.Containers[0].Image = "local.example/tools/collector:mutable" }},
		{"extra arguments", func(f *attestorFixture) { f.pod.Spec.Containers[0].Args = []string{"--other"} }},
		{"wrong command", func(f *attestorFixture) { f.pod.Spec.Containers[0].Command = []string{"/controller"} }},
		{"probe container not running", func(f *attestorFixture) { f.pod.Status.ContainerStatuses[0].State.Running = nil }},
		{"wrong Pod UID", func(f *attestorFixture) { f.proof.PodUID = "stale-pod" }},
		{"wrong node", func(f *attestorFixture) { f.proof.NodeName = "other-node" }},
		{"wrong cache path", func(f *attestorFixture) { f.proof.CachePath = "/var/log/another-cache" }},
		{"wrong boot ID", func(f *attestorFixture) { f.proof.BootID = "old-boot" }},
		{"old check", func(f *attestorFixture) { f.proof.CheckedAt = f.now.Add(-61 * time.Second) }},
		{"future check", func(f *attestorFixture) { f.proof.CheckedAt = f.now.Add(11 * time.Second) }},
		{"peer probe not ready", func(f *attestorFixture) { f.proof.Ready = false }},
		{"wrong proof version", func(f *attestorFixture) { f.proof.Version = 2 }},
		{"too many bytes", func(f *attestorFixture) { f.raw = strings.Repeat(" ", maxProofBytes+1) }},
		{"invalid proof JSON", func(f *attestorFixture) { f.raw = "{badJSON}" }},
		{"probe logs inaccessible", func(f *attestorFixture) { f.readErr = errors.New("logs unavailable") }},
		{"shared label present", func(f *attestorFixture) { f.node.Labels[logpolicy.SharedNodeLabel] = "" }},
		{"shared pool", func(f *attestorFixture) { f.node.Labels[logpolicy.NodePoolLabel] = "shared" }},
		{"wrong region", func(f *attestorFixture) { f.node.Labels[core.LabelTopologyRegion] = "us-east-1" }},
		{"wrong taint value", func(f *attestorFixture) { f.node.Spec.Taints[0].Value = "optional" }},
		{"node is not Ready", func(f *attestorFixture) { f.node.Status.Conditions[0].Status = core.ConditionFalse }},
		{"no Ready collector on probe node", func(f *attestorFixture) { f.collectorPresent = false }},
		{"missing admission policy", func(f *attestorFixture) { f.policy = nil }},
		{"missing admission binding", func(f *attestorFixture) { f.binding = nil }},
		{"different policy principal", func(f *attestorFixture) { f.policy.Spec.MatchConditions[0].Expression = "false" }},
		{"non-update guard", func(f *attestorFixture) {
			f.policy.Spec.MatchConstraints.ResourceRules[0].Operations = []admission.OperationType{admission.Create}
		}},
		{"non-enforcing guard", func(f *attestorFixture) {
			f.binding.Spec.ValidationActions = []admission.ValidationAction{admission.Warn}
		}},
		{"guard absent from active admission", func(f *attestorFixture) { f.dryRunAllowed = true }},
		{"guard denied dry run for a different reason", func(f *attestorFixture) { f.denyMessage = "another admission check refused this patch" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newAttestorFixture()
			tt.mutate(fixture)
			a, kube := fixture.client(t)
			if err := a.reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if patches := nodePatches(kube); len(patches) != 0 {
				t.Fatalf("invalid evidence attempted to patch Node: %+v", patches)
			}
		})
	}
}

func TestAttestorWithdrawsBootMismatchOrExplicitProbeFailure(t *testing.T) {
	for _, reason := range []string{"old boot", "explicit failure"} {
		t.Run(reason, func(t *testing.T) {
			fixture := newAttestorFixture()
			fixture.approve(automaticOwnerVersion)
			if reason == "old boot" {
				fixture.node.Annotations[logpolicy.VerifiedBootID] = "old-boot"
			} else {
				fixture.proof.Ready = false
				fixture.proof.BootID = ""
			}
			a, kube := fixture.client(t)
			if err := a.reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			assertWithdrawn(t, kube, fixture)
			fixture.proof.Ready = true
			fixture.proof.BootID = fixture.node.Status.NodeInfo.BootID
			if err := a.reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			restored, err := kube.CoreV1().Nodes().Get(context.Background(), fixture.node.Name, metav1.GetOptions{})
			if err != nil || restored.Labels[logpolicy.VerifiedNodeLabel] != "true" || len(nodePatches(kube)) != 2 {
				t.Fatalf("fresh proof after withdrawal did not restore approval: node=%+v err=%v", restored, err)
			}
		})
	}
}

func TestAttestorWaitsForBriefProbeAndCollectorOutage(t *testing.T) {
	for _, source := range []string{"probe logs", "collector"} {
		t.Run(source, func(t *testing.T) {
			fixture := newAttestorFixture()
			fixture.approve(automaticOwnerVersion)
			if source == "probe logs" {
				fixture.readErr = errors.New("probe transport unavailable")
			} else {
				fixture.collectorPresent = false
			}
			a, kube := fixture.client(t)
			for _, elapsed := range []time.Duration{0, evidenceGrace - time.Second} {
				fixture.now = fixture.now.Add(elapsed)
				fixture.proof.CheckedAt = fixture.now
				if err := a.reconcile(context.Background()); err != nil || len(nodePatches(kube)) != 0 {
					t.Fatalf("withdrew approval before storage grace elapsed: err=%v", err)
				}
			}
			fixture.now = fixture.now.Add(time.Second)
			fixture.proof.CheckedAt = fixture.now
			if err := a.reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			assertWithdrawn(t, kube, fixture)
		})
	}
}

func TestAttestorWithdrawsStaleBootWhenBothEvidenceSourcesAreUnavailable(t *testing.T) {
	ctx := context.Background()
	fixture := newAttestorFixture()
	fixture.approve(automaticOwnerVersion)
	fixture.node.Annotations[logpolicy.VerifiedBootID] = "old-boot"
	a, kube := fixture.client(t)
	if err := kube.AppsV1().DaemonSets(a.options.Namespace).Delete(ctx, attestationProbeName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	a.collectorReady = func(context.Context) (map[string]struct{}, error) {
		return nil, errors.New("ACK DaemonSet lookup timed out")
	}
	if err := a.reconcile(ctx); err == nil {
		t.Fatal("expected the unavailable evidence sources to be reported")
	}
	assertWithdrawn(t, kube, fixture)
}

func TestAttestorLeavesManualAndUnknownOwnersUnlessOptedIn(t *testing.T) {
	for _, test := range []struct {
		owner string
		adopt bool
		write bool
	}{
		{owner: ""}, {owner: "", adopt: true, write: true}, {owner: "v2", adopt: true},
	} {
		fixture := newAttestorFixture()
		fixture.approve(test.owner)
		a, kube := fixture.client(t)
		a.options.AdoptExistingProofs = test.adopt
		if err := a.reconcile(context.Background()); err != nil || (len(nodePatches(kube)) != 0) != test.write {
			t.Fatalf("unexpected owner adoption for %q (flag %t): err=%v", test.owner, test.adopt, err)
		}
		if !test.write && fixture.reads != 0 {
			t.Fatal("manual node was read even though it was outside automatic ownership")
		}
	}
}

func assertWithdrawn(t *testing.T, kube *fake.Clientset, fixture *attestorFixture) {
	t.Helper()
	node, err := kube.CoreV1().Nodes().Get(context.Background(), fixture.node.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, hasVerified := node.Labels[logpolicy.VerifiedNodeLabel]
	_, hasBoot := node.Annotations[logpolicy.VerifiedBootID]
	_, hasCache := node.Annotations[logpolicy.VerifiedCachePath]
	if hasVerified || hasBoot || hasCache || node.Annotations[automaticOwnerAnnotation] != automaticOwnerVersion ||
		node.Annotations["operator-keep"] != "annotation" || node.Labels["operator-keep"] != "label" ||
		!reflect.DeepEqual(node.Spec, fixture.node.Spec) || len(nodePatches(kube)) != 1 {
		t.Fatalf("withdrawal changed more than the eligibility fields: labels=%v annotations=%v spec=%v", node.Labels, node.Annotations, node.Spec)
	}
}

func TestAttestorRetriesNodeResourceVersionConflict(t *testing.T) {
	ctx := context.Background()
	fixture := newAttestorFixture()
	a, kube := fixture.client(t)
	conflicts := 0
	kube.PrependReactor("patch", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if !isDryRun(action) && conflicts == 0 {
			conflicts++
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, fixture.node.Name, errors.New("kubelet updated the node"))
		}
		return false, nil, nil
	})
	if err := a.reconcile(ctx); err != nil || conflicts != 1 {
		t.Fatalf("expected the first pass to see a conflict: count=%d err=%v", conflicts, err)
	}
	if err := a.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	node, err := kube.CoreV1().Nodes().Get(ctx, fixture.node.Name, metav1.GetOptions{})
	if err != nil || node.Labels[logpolicy.VerifiedNodeLabel] != "true" || len(nodePatches(kube)) != 2 {
		t.Fatalf("second pass did not apply the proof after optimistic conflict: node=%+v err=%v", node, err)
	}
}

func TestAttestorChecksStalledProbeLogsWithBoundedConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fixture := newAttestorFixture()
	a, kube := fixture.client(t)
	nodeCount := maxEvidenceWorkers + 3
	collectors := make(map[string]struct{}, nodeCount)
	collectors[fixture.node.Name] = struct{}{}
	for i := 1; i < nodeCount; i++ {
		node := fixture.node.DeepCopy()
		node.Name = fmt.Sprintf("dedicated-node-%d", i)
		node.UID = types.UID(node.Name)
		if _, err := kube.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		collectors[node.Name] = struct{}{}
		pod := fixture.pod.DeepCopy()
		pod.Name = fmt.Sprintf("node-probe-%d", i)
		pod.UID = types.UID(pod.Name)
		pod.Spec.NodeName = node.Name
		if _, err := kube.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	a.collectorReady = func(context.Context) (map[string]struct{}, error) { return collectors, nil }
	started := make(chan struct{}, nodeCount)
	release := make(chan struct{})
	var active, peak atomic.Int32
	a.read = func(ctx context.Context, _ string) ([]byte, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for previous := peak.Load(); n > previous && !peak.CompareAndSwap(previous, n); previous = peak.Load() {
		}
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return nil, errors.New("simulated kubelet log timeout")
		}
	}
	completed := make(chan error, 1)
	go func() { completed <- a.reconcile(ctx) }()
	// The first group must all reach the slow transport before any can return.
	for range maxEvidenceWorkers {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("stalled probes were checked serially")
		}
	}
	close(release)
	select {
	case err := <-completed:
		if err != nil || peak.Load() != maxEvidenceWorkers || len(nodePatches(kube)) != 0 {
			t.Fatalf("unexpected evidence sweep: peak=%d patches=%d error=%v", peak.Load(), len(nodePatches(kube)), err)
		}
	case <-ctx.Done():
		t.Fatal("evidence sweep did not drain after the stalled probes returned")
	}
}

func nodePatches(client *fake.Clientset) []ktesting.PatchAction {
	var patches []ktesting.PatchAction
	for _, action := range client.Actions() {
		if action.Matches("patch", "nodes") && !isDryRun(action) {
			patches = append(patches, action.(ktesting.PatchAction))
		}
	}
	return patches
}

func isDryRun(action ktesting.Action) bool {
	flags, ok := action.(interface{ GetPatchOptions() metav1.PatchOptions })
	return ok && len(flags.GetPatchOptions().DryRun) != 0
}

type attestorFixture struct {
	daemon           *apps.DaemonSet
	pod              *core.Pod
	node             *core.Node
	policy           *admission.ValidatingAdmissionPolicy
	binding          *admission.ValidatingAdmissionPolicyBinding
	proof            Proof
	now              time.Time
	image            string
	reads            int
	readErr          error
	raw              string
	dryRuns          int
	dryRunAllowed    bool
	denyMessage      string
	collectorPresent bool
}

func newAttestorFixture() *attestorFixture {
	namespace, nodeName, podName := "lp-system", "dedicated-node", "node-probe-example"
	image := "registry.example.test/tools/collector@sha256:" + strings.Repeat("a", 64)
	cache := "/var/lib/loongcollector/checkpoint"
	now := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	metadata := metav1.ObjectMeta{Labels: map[string]string{attestationProbeLabel: attestationProbeName}}
	spec := fixtureProbeSpec(cache)
	spec.Containers[0].Image = image
	spec.Containers[0].Command = []string{"/controller", "--node-probe"}
	daemon := &apps.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: attestationProbeName, Namespace: namespace, UID: "current-daemon", Generation: 2},
		Spec:       apps.DaemonSetSpec{Template: core.PodTemplateSpec{ObjectMeta: metadata, Spec: spec}},
		Status:     apps.DaemonSetStatus{ObservedGeneration: 2},
	}
	pod := &core.Pod{
		ObjectMeta: *metadata.DeepCopy(),
		Spec:       *spec.DeepCopy(),
		Status: core.PodStatus{
			Phase:      core.PodRunning,
			Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}},
			ContainerStatuses: []core.ContainerStatus{
				{Name: attestationContainerName, Ready: true, State: core.ContainerState{Running: &core.ContainerStateRunning{}}},
			},
		},
	}
	pod.Name, pod.Namespace, pod.UID, pod.Spec.NodeName = podName, namespace, "current-pod", nodeName
	pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(daemon, apps.SchemeGroupVersion.WithKind("DaemonSet"))}
	node := &core.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName, UID: "unique-node", ResourceVersion: "987",
			Labels: map[string]string{
				core.LabelTopologyRegion: "us-west-1", core.LabelOSStable: "linux", logpolicy.NodePoolLabel: "dedicated", "operator-keep": "label",
			},
			Annotations: map[string]string{"operator-keep": "annotation"},
		},
		Spec: core.NodeSpec{Taints: []core.Taint{
			{Key: logpolicy.MemoryNodeTaint, Value: "required", Effect: core.TaintEffectNoSchedule},
		}},
		Status: core.NodeStatus{
			NodeInfo:   core.NodeSystemInfo{BootID: "current-boot", OperatingSystem: "linux"},
			Conditions: []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}},
		},
	}
	fail := admission.Fail
	policy := &admission.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: attestationGuardName},
		Spec: admission.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admission.MatchResources{ResourceRules: []admission.NamedRuleWithOperations{{
				RuleWithOperations: admission.RuleWithOperations{
					Operations: []admission.OperationType{admission.Update},
					Rule:       admission.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"nodes"}},
				},
			}}},
			MatchConditions: []admission.MatchCondition{{
				Name:       "only-attestor",
				Expression: "request.userInfo.username == 'system:serviceaccount:" + namespace + ":" + attestationAccountName + "'",
			}},
			Validations: []admission.Validation{{Expression: "object.metadata.name == oldObject.metadata.name"}},
		},
	}
	binding := &admission.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: attestationGuardName},
		Spec:       admission.ValidatingAdmissionPolicyBindingSpec{PolicyName: attestationGuardName, ValidationActions: []admission.ValidationAction{admission.Deny}},
	}
	return &attestorFixture{
		daemon: daemon, pod: pod, node: node, policy: policy, binding: binding, now: now, image: image,
		collectorPresent: true,
		proof:            Proof{Version: 1, NodeName: nodeName, PodUID: string(pod.UID), BootID: node.Status.NodeInfo.BootID, CachePath: cache, CheckedAt: now, Ready: true},
	}
}

func (f *attestorFixture) approve(owner string) {
	f.node.Labels[logpolicy.VerifiedNodeLabel] = "true"
	f.node.Annotations[logpolicy.VerifiedBootID] = f.proof.BootID
	f.node.Annotations[logpolicy.VerifiedCachePath] = f.proof.CachePath
	if owner != "" {
		f.node.Annotations[automaticOwnerAnnotation] = owner
	}
}

func (f *attestorFixture) client(t *testing.T) (attestor, *fake.Clientset) {
	t.Helper()
	objects := []runtime.Object{f.daemon, f.pod, f.node}
	if f.policy != nil {
		objects = append(objects, f.policy)
	}
	if f.binding != nil {
		objects = append(objects, f.binding)
	}
	kube := fake.NewClientset(objects...)
	kube.PrependReactor("patch", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
		if !isDryRun(action) {
			return false, nil, nil
		}
		f.dryRuns++
		if f.dryRunAllowed {
			return true, f.node.DeepCopy(), nil
		}
		message := f.denyMessage
		if message == "" {
			message = "ValidatingAdmissionPolicy '" + attestationGuardName + "' with binding '" + attestationGuardName + "' denied request: invalid change"
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, f.node.Name, errors.New(message))
	})
	a := attestor{
		kube:    kube,
		options: AttestorOptions{Namespace: f.pod.Namespace, Image: f.image, CachePath: "/var/lib/loongcollector/checkpoint"},
		now:     func() time.Time { return f.now }, missingSince: make(map[types.UID]time.Time),
		collectorReady: func(context.Context) (map[string]struct{}, error) {
			if !f.collectorPresent {
				return nil, nil
			}
			return map[string]struct{}{f.node.Name: {}}, nil
		},
		read: func(_ context.Context, pod string) ([]byte, error) {
			f.reads++
			if pod != f.pod.Name {
				t.Fatalf("read wrong probe Pod: %s", pod)
			}
			if f.readErr != nil || f.raw != "" {
				return []byte(f.raw), f.readErr
			}
			return json.Marshal(f.proof)
		},
	}
	return a, kube
}
