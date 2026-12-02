package logpolicy

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestDedicatedPolicyKeepsPoolWhenAddingNodeSelectors(t *testing.T) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"targetRef":    map[string]any{"kind": "Deployment", "name": "demo"},
			"mode":         ModeDaemonSet,
			"nodeSelector": map[string]any{"topology.kubernetes.io/zone": "us-west-1a"},
			"sls":          map[string]any{"region": "us-west-1", "project": "test-project", "logstore": "logs"},
		},
	}}
	spec, err := decodeSpec(obj, Options{})
	if err != nil || spec.NodeSelector[NodePoolLabel] != "dedicated" ||
		spec.NodeSelector["topology.kubernetes.io/zone"] != "us-west-1a" {
		t.Fatalf("custom selector did not retain the dedicated pool: selector=%v err=%v", spec.NodeSelector, err)
	}
	for key, value := range map[string]string{NodePoolLabel: "shared", SharedNodeLabel: "shared-other"} {
		input := obj.DeepCopy()
		if err := unstructured.SetNestedField(input.Object, value, "spec", "nodeSelector", key); err != nil {
			t.Fatal(err)
		}
		if _, err := decodeSpec(input, Options{}); err == nil {
			t.Fatalf("policy must reject an incompatible node selector %s", key)
		}
	}
}
