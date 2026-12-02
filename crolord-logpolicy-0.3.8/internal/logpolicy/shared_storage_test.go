package logpolicy

import (
	"context"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const sharedTestGroup = "k8s-group-shared-test"

func TestVerifySharedStorageRequiresEveryApprovedNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PolicySpec, *v1.PodSpec, *v1.Node, *v1.Pod)
		want   string
	}{
		{name: "both approved with a decoy"},
		{name: "stale peer boot", mutate: func(_ *PolicySpec, _ *v1.PodSpec, node *v1.Node, _ *v1.Pod) {
			node.Status.NodeInfo.BootID = "stale-on-second-node"
		}, want: "stale storage attestation"},
		{name: "peer wrong region", mutate: func(_ *PolicySpec, _ *v1.PodSpec, node *v1.Node, _ *v1.Pod) {
			node.Labels[v1.LabelTopologyRegion] = "us-east-1"
		}, want: "match the workload's required placement"},
		{name: "peer cordoned", mutate: func(_ *PolicySpec, _ *v1.PodSpec, node *v1.Node, _ *v1.Pod) {
			node.Spec.Unschedulable = true
		}, want: "must be ready, storage-attested"},
		{name: "peer untolerated taint", mutate: func(_ *PolicySpec, _ *v1.PodSpec, node *v1.Node, _ *v1.Pod) {
			node.Spec.Taints = []v1.Taint{{Key: "example.com/reserved", Effect: v1.TaintEffectNoSchedule}}
		}, want: "untolerated scheduling taint"},
		{name: "peer identity label changed", mutate: func(_ *PolicySpec, _ *v1.PodSpec, node *v1.Node, _ *v1.Pod) {
			delete(node.Labels, SharedNodeLabel)
		}, want: "match the workload's required placement"},
		{name: "unbounded affinity term", mutate: func(_ *PolicySpec, template *v1.PodSpec, _ *v1.Node, _ *v1.Pod) {
			affinity := template.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			affinity.NodeSelectorTerms[1].MatchFields = nil
		}, want: "by name and protected identity"},
		{name: "base affinity excludes peer", mutate: func(_ *PolicySpec, template *v1.PodSpec, _ *v1.Node, _ *v1.Pod) {
			affinity := template.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			affinity.NodeSelectorTerms[1].MatchExpressions = append(affinity.NodeSelectorTerms[1].MatchExpressions, v1.NodeSelectorRequirement{
				Key: "example.com/ssd", Operator: v1.NodeSelectorOpExists,
			})
		}, want: "match the workload's required placement"},
		{name: "peer collector unavailable", mutate: func(_ *PolicySpec, _ *v1.PodSpec, _ *v1.Node, pod *v1.Pod) {
			pod.Status.ContainerStatuses[0].Ready = false
		}, want: "lacks a ready LoongCollector Pod"},
		{name: "peer collector machine group differs", mutate: func(_ *PolicySpec, _ *v1.PodSpec, _ *v1.Node, pod *v1.Pod) {
			pod.Spec.Containers[0].Env[1].Value = "k8s-group-other"
		}, want: "does not agree with its DaemonSet machine group"},
		{name: "file proof stale only on peer", mutate: func(spec *PolicySpec, _ *v1.PodSpec, node *v1.Node, _ *v1.Pod) {
			spec.Files = []FileLog{{}}
			delete(node.Annotations, VerifiedDSFilesBootID)
		}, want: "lacks a current boot's DaemonSet view"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, first, second, peer, objects := sharedStorageFixture()
			desired, err := PlanTemplate(&v1.PodTemplateSpec{}, testPolicyUID, spec, Options{})
			if err != nil {
				t.Fatal(err)
			}
			decoy := second.DeepCopy()
			decoy.Name = "decoy"
			delete(decoy.Annotations, VerifiedBootID)
			if tc.mutate != nil {
				tc.mutate(&spec, &desired.Spec, second, peer)
			}
			storage, err := VerifyStorageForTemplate(context.Background(), fake.NewClientset(append(objects, decoy)...), spec, &desired.Spec)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(storage.nodes) != 0 {
					t.Fatalf("want empty nodes and %q, got %v, %v", tc.want, storage.nodes, err)
				}
				return
			}
			_, firstVerified := storage.nodes[first.Name]
			_, secondVerified := storage.nodes[second.Name]
			if err != nil || len(storage.nodes) != 2 || !firstVerified || !secondVerified || storage.daemonSetGroup != sharedTestGroup {
				t.Fatalf("want precisely both approved nodes with managed group, got %+v, %v", storage, err)
			}
		})
	}
}

func TestSharedRolloutRechecksStorageAfterDryRun(t *testing.T) {
	spec, first, second, _, objects := sharedStorageFixture()
	spec.SLS = SLS{Region: "us-west-1", Project: "test-project", Logstore: "test-store"}
	spec.ContainerNames = []string{"app"}
	const namespace = "apps"
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "logging.crolord.roliyal.com/v1alpha1", "kind": "LogPolicy",
		"spec": map[string]any{
			"targetRef": map[string]any{"kind": "Deployment", "name": "workload"},
			"mode": ModeDaemonSet, "sharedNodes": []any{first.Name, second.Name},
			"sls": map[string]any{"region": spec.SLS.Region, "project": spec.SLS.Project, "logstore": spec.SLS.Logstore},
		},
	}}
	policy.SetName("log-policy")
	policy.SetNamespace(namespace)
	policy.SetUID(testPolicyUID)
	policy.SetGeneration(1)
	deployment := &apps.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace, UID: "workload-uid", Generation: 1},
		Spec: apps.DeploymentSpec{Template: v1.PodTemplateSpec{Spec: v1.PodSpec{Containers: []v1.Container{{Name: "app"}}}}},
		Status: apps.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1, UpdatedReplicas: 1},
	}
	options := Options{CollectorRef: spec.CollectorRef, MachineGroup: sharedTestGroup}
	decoded, err := decodeSpec(policy, options)
	if err != nil {
		t.Fatal(err)
	}
	preview := deployment.DeepCopy()
	preview.Spec.Template, err = PlanTemplate(&deployment.Spec.Template, testPolicyUID, decoded, options)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := BuildPipelines(namespace, testPolicyUID, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		rule.Object["status"] = map[string]any{"success": true, "lastAppliedConfig": rule.DeepCopy().Object["spec"]}
	}
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		PolicyResource: "LogPolicyList", PipelineResource: "ClusterAliyunPipelineConfigList",
	}, policy, rules[0])
	kube := fake.NewClientset(append(objects, deployment)...)
	patches := 0
	kube.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
		patches++
		return true, preview.DeepCopy(), nil
	})
	reads := 0
	kube.PrependReactor("list", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		reads++
		if reads == 1 {
			return false, nil, nil
		}
		rebooted := second.DeepCopy()
		rebooted.Status.NodeInfo.BootID = "fresh-boot"
		return true, &v1.NodeList{Items: []v1.Node{*first.DeepCopy(), *rebooted}}, nil
	})
	reconciler := Reconciler{Kube: kube, Dynamic: dynamic, Options: options}
	state, err := reconciler.reconcile(context.Background(), policy)
	if err != nil || state.reason != "WaitingForVerifiedStorage" || state.storageReady || patches != 1 || reads != 2 {
		t.Fatalf("stale proof after preview must stop the live patch; got %+v, error=%v, patches=%d, node reads=%d", state, err, patches, reads)
	}
}

func sharedStorageFixture() (PolicySpec, *v1.Node, *v1.Node, *v1.Pod, []runtime.Object) {
	spec, ds, first, pod := storageFixture()
	second, peer := first.DeepCopy(), pod.DeepCopy()
	second.Name, peer.Name = "ack-node-002", "logtail-ds-pod-peer"
	peer.Spec.NodeName = second.Name
	for _, node := range []*v1.Node{first, second} {
		node.Spec.Taints = nil
		node.Labels[NodePoolLabel] = sharedNodePool
		node.Labels[SharedNodeLabel] = sharedNodeIdentity(node.Name)
		node.Annotations[VerifiedDSFilesBootID] = node.Status.NodeInfo.BootID
	}
	for _, template := range []*v1.PodSpec{&ds.Spec.Template.Spec, &pod.Spec, &peer.Spec} {
		template.Containers[0].Env = append(template.Containers[0].Env, v1.EnvVar{Name: collectorDefaultGroupEnv, Value: sharedTestGroup})
	}
	spec.Mode = ModeDaemonSet
	spec.NodeSelector = map[string]string{NodePoolLabel: sharedNodePool}
	spec.SharedNodes = []string{first.Name, second.Name}
	objects := append([]runtime.Object{ds, first, second, pod, peer}, collectorGuardFixture(spec.CollectorRef, first.Annotations[VerifiedCachePath])...)
	return spec, first, second, peer, objects
}
