package logpolicy

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestDecodeSharedNodes(t *testing.T) {
	tooMany := make([]any, 17)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("node-%d", index)
	}
	for _, tc := range []struct {
		name        string
		nodes       any
		annotations map[string]string
		selector    map[string]any
		want        string
	}{
		{name: "sorts the node set and retains selectors", nodes: []any{"node-b", "node-a"}, selector: map[string]any{"disk": "ssd"}},
		{name: "single node", nodes: []any{"node-a"}, want: "between 2 and 16"},
		{name: "empty node set", nodes: []any{}, want: "between 2 and 16"},
		{name: "null node set", nodes: nil, want: "between 2 and 16"},
		{name: "too many nodes", nodes: tooMany, want: "between 2 and 16"},
		{name: "repeated node", nodes: []any{"node-a", "node-a"}, want: "repeats"},
		{name: "invalid node name", nodes: []any{"node-a", "node-*"}, want: "invalid Kubernetes node name"},
		{name: "legacy annotation", nodes: []any{"node-a", "node-b"}, annotations: map[string]string{SharedNodeAnnotation: "node-a"}, want: SharedNodeAnnotation},
		{name: "legacy selector", nodes: []any{"node-a", "node-b"}, selector: map[string]any{SharedNodeLabel: sharedNodeIdentity("node-a")}, want: SharedNodeLabel},
		{name: "dedicated selector", nodes: []any{"node-a", "node-b"}, selector: map[string]any{NodePoolLabel: "dedicated"}, want: NodePoolLabel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
				"targetRef":   map[string]any{"kind": "Deployment", "name": "demo"},
				"mode":        ModeDaemonSet,
				"nodeSelector": tc.selector,
				"sharedNodes":  tc.nodes,
			}}}
			policy.SetAnnotations(tc.annotations)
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
			if spec.SharedNode != "" || !slices.Equal(spec.SharedNodes, []string{"node-a", "node-b"}) ||
				spec.NodeSelector[NodePoolLabel] != sharedNodePool || spec.NodeSelector["disk"] != "ssd" {
				t.Fatalf("unexpected decoded policy: %+v", spec)
			}
		})
	}
}

func TestPlanSharedNodesIntersectsExistingAffinity(t *testing.T) {
	source, spec, options := testPlanInputs()
	spec.SharedNodes = []string{"node-b", "node-a"}
	spec.NodeSelector[NodePoolLabel] = sharedNodePool
	source.Spec.Affinity = &core.Affinity{
		NodeAffinity: &core.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
				{},
				{MatchExpressions: []core.NodeSelectorRequirement{{Key: "tier", Operator: core.NodeSelectorOpIn, Values: []string{"test"}}}},
				{
					MatchFields:      []core.NodeSelectorRequirement{{Key: "metadata.name", Operator: core.NodeSelectorOpNotIn, Values: []string{"node-b"}}},
					MatchExpressions: []core.NodeSelectorRequirement{{Key: "rack", Operator: core.NodeSelectorOpIn, Values: []string{"rack1"}}},
				},
			}},
			PreferredDuringSchedulingIgnoredDuringExecution: []core.PreferredSchedulingTerm{{
				Weight:     50,
				Preference: core.NodeSelectorTerm{MatchExpressions: []core.NodeSelectorRequirement{{Key: "tier", Operator: core.NodeSelectorOpIn, Values: []string{"test"}}}},
			}},
		},
		PodAntiAffinity: &core.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []core.PodAffinityTerm{{
			TopologyKey: core.LabelHostname,
		}}},
	}
	before := source.DeepCopy()
	planned, err := PlanTemplate(source, testPolicyUID, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(source, before) ||
		!equality.Semantic.DeepEqual(source.Spec.Affinity.PodAntiAffinity, planned.Spec.Affinity.PodAntiAffinity) ||
		!equality.Semantic.DeepEqual(source.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
			planned.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) {
		t.Fatal("planning changed the source template or the original preference/Pod anti-affinity")
	}
	if planned.Annotations[SharedNodesAnnotation] != "node-a,node-b" || planned.Annotations[SharedNodeAnnotation] != "" ||
		planned.Spec.NodeSelector[NodePoolLabel] != sharedNodePool || planned.Spec.NodeSelector[VerifiedNodeLabel] != "true" ||
		planned.Spec.NodeSelector[core.LabelOSStable] != "linux" || planned.Spec.NodeSelector[core.LabelTopologyRegion] != "us-west-1" ||
		planned.Spec.NodeSelector["disktype"] != "ssd" || len(planned.Spec.Tolerations) != 0 {
		t.Fatalf("unexpected shared template bindings: %+v %+v", planned.Annotations, planned.Spec.NodeSelector)
	}
	terms, err := requiredNodeTerms(planned.Spec.Affinity)
	if err != nil || len(terms) != 3 {
		t.Fatalf("want three active node affinity terms, got %v and %v", terms, err)
	}
	for _, tc := range []struct {
		name, identity, tier, rack string
		want                      bool
	}{
		{name: "node-a", identity: "node-a", tier: "test", want: true},
		{name: "node-b", identity: "node-b", tier: "test", want: true},
		{name: "node-a", identity: "node-a", rack: "rack1", want: true},
		{name: "node-b", identity: "node-b", rack: "rack1"},
		{name: "node-a", identity: "node-b", tier: "test"},
		{name: "unapproved-node", identity: "node-a", tier: "test", rack: "rack1"},
		{name: "node-a", identity: "node-a"},
	} {
		node := core.Node{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Labels: map[string]string{
			SharedNodeLabel: sharedNodeIdentity(tc.identity), "tier": tc.tier, "rack": tc.rack,
		}}}
		if got := matchesRequiredNodeTerms(node, terms); got != tc.want {
			t.Errorf("unexpected eligibility for %+v: %t", tc, got)
		}
	}
	spec.SharedNodes = []string{"node-a", "node-b"}
	if replanned, err := PlanTemplate(&planned, testPolicyUID, spec, options); err != nil || !equality.Semantic.DeepEqual(planned, replanned) {
		t.Fatalf("replanning the same shared set must not add affinity terms: %v", err)
	}
	spec.SharedNodes = []string{"node-a", "node-c"}
	if _, err := PlanTemplate(&planned, testPolicyUID, spec, options); err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("changing a managed shared-nodes binding must be refused, got %v", err)
	}
	spec.SharedNodes = nil
	spec.NodeSelector[NodePoolLabel] = "dedicated"
	if _, err := PlanTemplate(&planned, testPolicyUID, spec, options); err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("clearing a managed shared-nodes binding must be refused, got %v", err)
	}
}

func TestPlanSharedNodesRejectsConflictingPlacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*core.PodTemplateSpec)
		want   string
	}{
		{name: "unowned marker", mutate: func(template *core.PodTemplateSpec) {
			template.Annotations[SharedNodesAnnotation] = "node-a,node-b"
		}, want: "cannot change"},
		{name: "shared identity selector", mutate: func(template *core.PodTemplateSpec) {
			template.Spec.NodeSelector[SharedNodeLabel] = sharedNodeIdentity("node-a")
		}, want: SharedNodeLabel},
		{name: "unmatchable empty term", mutate: func(template *core.PodTemplateSpec) {
			template.Spec.Affinity = affinityFromTerms(core.NodeSelectorTerm{})
		}, want: `excludes "node-a"`},
		{name: "unapproved existing name", mutate: func(template *core.PodTemplateSpec) {
			template.Spec.Affinity = affinityFromTerms(core.NodeSelectorTerm{MatchFields: []core.NodeSelectorRequirement{{
				Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{"another-node"},
			}}})
		}, want: `excludes "node-a"`},
		{name: "existing name permits only one selected node", mutate: func(template *core.PodTemplateSpec) {
			template.Spec.Affinity = affinityFromTerms(core.NodeSelectorTerm{MatchFields: []core.NodeSelectorRequirement{{
				Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{"node-a"},
			}}})
		}, want: `excludes "node-b"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, spec, options := testPlanInputs()
			spec.SharedNodes = []string{"node-a", "node-b"}
			spec.NodeSelector[NodePoolLabel] = sharedNodePool
			tc.mutate(source)
			if _, err := PlanTemplate(source, testPolicyUID, spec, options); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func affinityFromTerms(terms ...core.NodeSelectorTerm) *core.Affinity {
	return &core.Affinity{NodeAffinity: &core.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &core.NodeSelector{NodeSelectorTerms: terms},
	}}
}
