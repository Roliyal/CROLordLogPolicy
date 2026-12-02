package logpolicy

import (
	"context"
	"fmt"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ReadyCollectorNodes reports nodes with running LoongCollector Pods owned by
// the configured current DaemonSet and using the expected host cache mapping.
func ReadyCollectorNodes(ctx context.Context, client kubernetes.Interface, ref CollectorRef, expectedCachePath string) (map[string]struct{}, error) {
	daemonSet, cachePath, err := readCollectorTemplate(ctx, client, ref)
	if err != nil {
		return nil, err
	}
	if cachePath != expectedCachePath {
		return nil, fmt.Errorf("LoongCollector DaemonSet cache path %q does not match expected path %q", cachePath, expectedCachePath)
	}
	pods, err := readyCollectorPods(ctx, client, ref, daemonSet, cachePath)
	if err != nil {
		return nil, err
	}
	nodes := make(map[string]struct{}, len(pods))
	for _, pod := range pods {
		nodes[pod.Spec.NodeName] = struct{}{}
	}
	return nodes, nil
}

func readCollectorTemplate(ctx context.Context, client kubernetes.Interface, ref CollectorRef) (*apps.DaemonSet, string, error) {
	daemonSet, err := client.AppsV1().DaemonSets(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, "", fmt.Errorf("read LoongCollector DaemonSet: %w", err)
	}
	if daemonSet.UID == "" || daemonSet.DeletionTimestamp != nil {
		return nil, "", fmt.Errorf("LoongCollector DaemonSet must have a UID and be active")
	}
	cachePath, err := collectorCachePath(daemonSet.Spec.Template.Spec, ref.Container)
	if err != nil {
		return nil, "", err
	}
	return daemonSet, cachePath, nil
}

func readyCollectorPods(ctx context.Context, client kubernetes.Interface, ref CollectorRef, daemonSet *apps.DaemonSet, cachePath string) ([]*core.Pod, error) {
	if daemonSet.Generation == 0 || daemonSet.Status.ObservedGeneration != daemonSet.Generation {
		return nil, fmt.Errorf("LoongCollector DaemonSet is reconciling a new template")
	}
	podSelector, err := metav1.LabelSelectorAsSelector(daemonSet.Spec.Selector)
	if err != nil || podSelector.Empty() {
		return nil, fmt.Errorf("LoongCollector DaemonSet has no usable Pod selector")
	}
	pods, err := client.CoreV1().Pods(ref.Namespace).List(ctx, metav1.ListOptions{LabelSelector: podSelector.String()})
	if err != nil {
		return nil, fmt.Errorf("list live LoongCollector Pods: %w", err)
	}
	ready := make([]*core.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOfNoCopy(pod)
		if owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "DaemonSet" ||
			owner.Name != daemonSet.Name || owner.UID != daemonSet.UID || pod.Spec.NodeName == "" ||
			pod.DeletionTimestamp != nil || !collectorPodReady(*pod, ref.Container) {
			continue
		}
		if actual, err := collectorCachePath(pod.Spec, ref.Container); err == nil && actual == cachePath {
			ready = append(ready, pod)
		}
	}
	return ready, nil
}
