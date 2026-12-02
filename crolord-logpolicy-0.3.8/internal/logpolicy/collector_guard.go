package logpolicy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	admission "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	guardContractAnnotation  = "memorylogs.example.com/guard-contract"
	guardContainerAnnotation = "memorylogs.example.com/collector-container"
)

var errCollectorGuardRequired = errors.New("collector storage admission guard is unavailable")

func collectorGuardNames(ref CollectorRef) [2]string {
	digest := sha256.Sum256([]byte(ref.Namespace + "/" + ref.Name))
	prefix := fmt.Sprintf("memory-logs-cache-%x", digest[:6])
	return [2]string{prefix + "-daemonsets", prefix + "-pods"}
}

func verifyCollectorGuard(ctx context.Context, kube kubernetes.Interface, ref CollectorRef, cachePath string) error {
	client := kube.AdmissionregistrationV1()
	for _, name := range collectorGuardNames(ref) {
		policy, err := client.ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read admission policy %s: %w", name, err)
		}
		if policy.DeletionTimestamp != nil || policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admission.Fail ||
			policy.Spec.ParamKind != nil ||
			policy.Annotations[guardContractAnnotation] != "v1" || policy.Annotations[VerifiedCachePath] != cachePath ||
			policy.Annotations[guardContainerAnnotation] != ref.Container || policy.Spec.MatchConstraints == nil ||
			len(policy.Spec.MatchConditions) == 0 || len(policy.Spec.Validations) == 0 ||
			(policy.Status.TypeChecking != nil && len(policy.Status.TypeChecking.ExpressionWarnings) != 0) {
			return fmt.Errorf("admission policy %s is invalid for the verified collector storage contract", name)
		}
		binding, err := client.ValidatingAdmissionPolicyBindings().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read admission binding %s: %w", name, err)
		}
		if binding.DeletionTimestamp != nil || binding.Spec.PolicyName != name || binding.Spec.MatchResources != nil || binding.Spec.ParamRef != nil ||
			!slices.Contains(binding.Spec.ValidationActions, admission.Deny) {
			return fmt.Errorf("admission binding %s does not enforce the collector storage policy", name)
		}
	}
	return nil
}
