package logpolicy

import (
	"context"
	"fmt"
	"strings"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func deploymentReplicas(deployment *apps.Deployment) int32 {
	return ptr.Deref(deployment.Spec.Replicas, 1)
}

func deploymentSettled(deployment *apps.Deployment) bool {
	count := deploymentReplicas(deployment)
	return deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.Replicas == count && deployment.Status.UpdatedReplicas == count &&
		deployment.Status.ReadyReplicas == count && deployment.Status.AvailableReplicas == count
}

func (r *Reconciler) checkPods(ctx context.Context, deployment *apps.Deployment, verified map[string]struct{}) (string, error) {
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil || selector.Empty() {
		return "", fmt.Errorf("Deployment has no usable selector")
	}
	ns := deployment.Namespace
	pods, err := r.Kube.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return "", err
	}
	ownerCache := map[types.UID]bool{}
	ready := int32(0)
	for _, pod := range pods.Items {
		if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
			continue
		}
		ref := metav1.GetControllerOf(&pod)
		if ref == nil || ref.Kind != "ReplicaSet" || ref.UID == "" {
			continue
		}
		belongs, checked := ownerCache[ref.UID]
		if !checked {
			set, err := r.Kube.AppsV1().ReplicaSets(ns).Get(ctx, ref.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return "Waiting for ReplicaSet ancestry to settle.", nil
			}
			if err != nil {
				return "", err
			}
			owner := metav1.GetControllerOf(set)
			belongs = set.UID == ref.UID && owner != nil && owner.Kind == "Deployment" &&
				owner.UID == deployment.UID && owner.Name == deployment.Name
			ownerCache[ref.UID] = belongs
		}
		if !belongs {
			continue
		}
		if pod.DeletionTimestamp != nil || pod.Labels[PolicyLabelKey] != deployment.Spec.Template.Labels[PolicyLabelKey] {
			return "Waiting for old or terminating Deployment Pods.", nil
		}
		if _, valid := verified[pod.Spec.NodeName]; !valid || !podReady(pod) {
			return "Waiting for Ready Pods on storage-verified nodes.", nil
		}
		if detail := podStorageIssue(deployment.Spec.Template.Spec, pod.Spec); detail != "" {
			return "Pod " + pod.Name + ": " + detail, nil
		}
		ready++
	}
	if ready != deploymentReplicas(deployment) {
		return "Waiting for the desired count of verified, Ready Pods.", nil
	}
	return "", nil
}

func podReady(pod core.Pod) bool {
	if pod.Status.Phase != core.PodRunning {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == core.PodReady && c.Status == core.ConditionTrue {
			return true
		}
	}
	return false
}

func podStorageIssue(expected, actual core.PodSpec) string {
	if actual.HostNetwork || actual.HostPID || actual.HostIPC {
		return "unexpected host namespace."
	}
	expectedVolumes := map[string]core.Volume{}
	liveVolumes := map[string]core.Volume{}
	for _, volume := range actual.Volumes {
		liveVolumes[volume.Name] = volume
	}
	for _, volume := range expected.Volumes {
		if !strings.HasPrefix(volume.Name, "crolord-log-") && !strings.HasPrefix(volume.Name, "crolord-collector-") {
			continue
		}
		expectedVolumes[volume.Name] = volume
		live, found := liveVolumes[volume.Name]
		if !found || !equality.Semantic.DeepEqual(volume.VolumeSource, live.VolumeSource) {
			return "managed volume " + volume.Name + " differs from the template."
		}
	}
	checkMounts := func(want, got []core.Container) string {
		for _, container := range want {
			for _, mount := range container.VolumeMounts {
				if _, managed := expectedVolumes[mount.Name]; !managed {
					continue
				}
				found := false
				for _, actualContainer := range got {
					if actualContainer.Name != container.Name {
						continue
					}
					for _, actualMount := range actualContainer.VolumeMounts {
						if equality.Semantic.DeepDerivative(mount, actualMount) &&
							mount.ReadOnly == actualMount.ReadOnly &&
							mount.SubPath == actualMount.SubPath && mount.SubPathExpr == actualMount.SubPathExpr {
							found = true
							break
						}
					}
				}
				if !found {
					return "managed volume mount " + container.Name + "/" + mount.Name + " differs from the template."
				}
			}
		}
		return ""
	}
	if issue := checkMounts(expected.Containers, actual.Containers); issue != "" {
		return issue
	}
	return checkMounts(expected.InitContainers, actual.InitContainers)
}
