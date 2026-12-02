package logpolicy

import (
	"context"
	"testing"

	admission "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

func collectorGuardFixture(ref CollectorRef, cachePath string) []runtime.Object {
	fail := admission.Fail
	var fixtures []runtime.Object
	for _, name := range collectorGuardNames(ref) {
		fixtures = append(fixtures,
			&admission.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
					guardContractAnnotation: "v1", guardContainerAnnotation: ref.Container, VerifiedCachePath: cachePath,
				}},
				Spec: admission.ValidatingAdmissionPolicySpec{
					FailurePolicy: &fail, MatchConstraints: &admission.MatchResources{},
					MatchConditions: []admission.MatchCondition{{Name: "collector", Expression: "true"}},
					Validations:     []admission.Validation{{Expression: "true"}},
				},
			},
			&admission.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: admission.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: name, ValidationActions: []admission.ValidationAction{admission.Deny},
				},
			},
		)
	}
	return fixtures
}

func TestCollectorGuardRequiresBothDenyBindingsAndMatchingCache(t *testing.T) {
	ctx := context.Background()
	ref := CollectorRef{Namespace: "kube-system", Name: "collector", Container: "agent"}
	path := "/var/lib/collector/cache"
	kube := kubefake.NewClientset(collectorGuardFixture(ref, path)...)
	if err := verifyCollectorGuard(ctx, kube, ref, path); err != nil {
		t.Fatal(err)
	}
	if err := verifyCollectorGuard(ctx, kube, ref, "/var/lib/other"); err == nil {
		t.Fatal("collector guard must match the verified cache")
	}
	name := collectorGuardNames(ref)[1]
	bindings := kube.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings()
	binding, err := bindings.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	binding.Spec.ValidationActions = []admission.ValidationAction{admission.Warn}
	if _, err := bindings.Update(ctx, binding, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := verifyCollectorGuard(ctx, kube, ref, path); err == nil {
		t.Fatal("collector guard must deny unsafe replacement Pods")
	}
}
