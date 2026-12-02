package logpolicy

import (
	"context"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

const sharedTestNode = "us-west-1.192.0.2.19"

func TestDecodeSharedNodePolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		annotation *string
		selectors  map[string]any
		want       string
	}{
		{name: "dedicated by default"},
		{name: "exact shared node", annotation: ptr.To(sharedTestNode)},
		{name: "empty annotation", annotation: ptr.To(""), want: "must name an existing Kubernetes node"},
		{name: "wildcard", annotation: ptr.To("us-west-*"), want: "must name an existing Kubernetes node"},
		{name: "conflicting pool", annotation: ptr.To(sharedTestNode), selectors: map[string]any{NodePoolLabel: "dedicated"}, want: NodePoolLabel},
		{name: "conflicting approval", annotation: ptr.To(sharedTestNode), selectors: map[string]any{SharedNodeLabel: "some-other-node"}, want: SharedNodeLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			specMap := map[string]any{"targetRef": map[string]any{"kind": "Deployment", "name": "demo"}, "mode": ModeDaemonSet}
			if tc.selectors != nil {
				specMap["nodeSelector"] = tc.selectors
			}
			policy := &unstructured.Unstructured{Object: map[string]any{"spec": specMap}}
			if tc.annotation != nil {
				policy.SetAnnotations(map[string]string{SharedNodeAnnotation: *tc.annotation})
			}
			spec, err := decodeSpec(policy, Options{DefaultSLS: SLS{Region: "us-west-1", Project: "demo-project", Logstore: "demo-logs"}})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("want error containing %q, got %v", tc.want, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.annotation == nil {
				if spec.SharedNode != "" || spec.NodeSelector[NodePoolLabel] != "dedicated" || spec.NodeSelector[SharedNodeLabel] != "" {
					t.Fatalf("dedicated default changed: %+v", spec)
				}
				return
			}
			if spec.SharedNode != sharedTestNode || spec.NodeSelector[NodePoolLabel] != sharedNodePool ||
				spec.NodeSelector[SharedNodeLabel] != "shared-8994b274a5f646b03ad5" {
				t.Fatalf("unexpected shared selector or id: %+v", spec)
			}
		})
	}
}

func TestPlanSharedNodePreservesAffinityAndPinsEveryTerm(t *testing.T) {
	source, spec, options := testPlanInputs()
	spec.SharedNode = sharedTestNode
	spec.NodeSelector = map[string]string{NodePoolLabel: sharedNodePool, SharedNodeLabel: sharedNodeIdentity(sharedTestNode)}
	source.Spec.Affinity = &core.Affinity{NodeAffinity: &core.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
			{},
			{MatchExpressions: []core.NodeSelectorRequirement{{Key: "tier", Operator: core.NodeSelectorOpIn, Values: []string{"test"}}}},
			{MatchFields: []core.NodeSelectorRequirement{{Key: "metadata.name", Operator: core.NodeSelectorOpNotIn, Values: []string{"other"}}}},
		}},
	}}
	planned, err := PlanTemplate(source, testPolicyUID, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	if planned.Annotations[SharedNodeAnnotation] != sharedTestNode || len(planned.Spec.Tolerations) != 0 ||
		planned.Spec.NodeSelector[SharedNodeLabel] != sharedNodeIdentity(sharedTestNode) {
		t.Fatal("shared placement requires explicit binding and the protected selector, without the dedicated toleration")
	}
	terms := planned.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms[0].MatchFields) != 0 || !hasSharedNodeMatch(terms[1].MatchFields, sharedTestNode) ||
		!hasSharedNodeMatch(terms[2].MatchFields, sharedTestNode) || len(terms[2].MatchFields) != 2 ||
		terms[1].MatchExpressions[0].Key != "tier" {
		t.Fatalf("existing affinity did not retain semantics: %+v", terms)
	}
	if replanned, err := PlanTemplate(&planned, testPolicyUID, spec, options); err != nil || !equality.Semantic.DeepEqual(planned, replanned) {
		t.Fatalf("shared placement planning must be idempotent: %v", err)
	}
	spec.SharedNode = "different-node"
	if _, err := PlanTemplate(&planned, testPolicyUID, spec, options); err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("changing a managed shared-node binding must be refused, got %v", err)
	}
	_, spec, options = testPlanInputs()
	if _, err := PlanTemplate(&planned, testPolicyUID, spec, options); err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("clearing a managed shared-node binding must be refused, got %v", err)
	}
}

func TestVerifyStorageOnSharedNodeRequiresApprovedNameAndFreshProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*core.Node, *core.PodSpec)
		want   string
	}{
		{name: "approved without dedicated taint"},
		{name: "missing protected approval", mutate: func(node *core.Node, _ *core.PodSpec) { delete(node.Labels, SharedNodeLabel) }, want: "not ready, storage-attested and approved"},
		{name: "decoy with copied protected labels", mutate: func(node *core.Node, _ *core.PodSpec) { node.Name = "decoy-node" }, want: "not ready, storage-attested and approved"},
		{name: "stale boot", mutate: func(node *core.Node, _ *core.PodSpec) { node.Status.NodeInfo.BootID = "new-boot" }, want: "current boot"},
		{name: "missing exact-name affinity", mutate: func(_ *core.Node, pod *core.PodSpec) { pod.Affinity = nil }, want: "restricted to shared node"},
		{name: "dedicated taint still present", mutate: func(node *core.Node, _ *core.PodSpec) {
			node.Spec.Taints = []core.Taint{{Key: MemoryNodeTaint, Value: "required", Effect: core.TaintEffectNoSchedule}}
		}, want: "still has the dedicated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, ds, node, pod := storageFixture()
			spec.SharedNode = node.Name
			spec.NodeSelector = map[string]string{NodePoolLabel: sharedNodePool, SharedNodeLabel: sharedNodeIdentity(node.Name)}
			for key, value := range spec.NodeSelector {
				node.Labels[key] = value
			}
			node.Spec.Taints = nil
			template := storageTemplate(spec)
			template.Tolerations = nil
			pinToSharedNode(template, node.Name)
			if tc.mutate != nil {
				tc.mutate(node, template)
			}
			pod.Spec.NodeName = node.Name
			objects := append([]runtime.Object{ds, node, pod}, collectorGuardFixture(spec.CollectorRef, node.Annotations[VerifiedCachePath])...)
			storage, err := VerifyStorageForTemplate(context.Background(), fake.NewClientset(objects...), spec, template)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(storage.nodes) != 0 {
					t.Fatalf("want no selected node and %q, got %v and %v", tc.want, storage.nodes, err)
				}
				return
			}
			if _, valid := storage.nodes[node.Name]; err != nil || len(storage.nodes) != 1 || !valid {
				t.Fatalf("want exactly the approved node, got %v and %v", storage.nodes, err)
			}
		})
	}
}
