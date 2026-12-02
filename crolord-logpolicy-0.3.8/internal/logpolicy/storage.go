package logpolicy

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	collectorHostRoot        = "/logtail_host"
	collectorCacheEnv        = "LOONG_BUFFER_FILE_PATH"
	collectorDefaultGroupEnv = "ALICLOUD_LOG_DEFAULT_MACHINE_GROUP"
)

type verifiedStorage struct {
	nodes          map[string]struct{}
	daemonSetGroup string
}

// VerifyStorageForTemplate checks nodes against the final template's selector
// and required affinity. It requires the running DaemonSet and guard in both
// modes because the DaemonSet reads native CRI streams even in Sidecar mode.
func VerifyStorageForTemplate(ctx context.Context, client kubernetes.Interface, spec PolicySpec, template *v1.PodSpec) (verifiedStorage, error) {
	if template == nil {
		return verifiedStorage{}, fmt.Errorf("planned Pod template is required")
	}
	if spec.SLS.Region != "us-west-1" && spec.SLS.Region != "us-east-1" {
		return verifiedStorage{}, fmt.Errorf("a supported US region is required")
	}
	if template.NodeSelector[VerifiedNodeLabel] != "true" ||
		template.NodeSelector[v1.LabelOSStable] != "linux" ||
		template.NodeSelector[v1.LabelTopologyRegion] != spec.SLS.Region {
		return verifiedStorage{}, fmt.Errorf("planned Pod must select storage-attested Linux nodes in the SLS region")
	}
	sharedNodes := spec.SharedNodes
	if spec.SharedNode == "" && len(sharedNodes) == 0 {
		_, shared := template.NodeSelector[SharedNodeLabel]
		if shared || template.NodeSelector[NodePoolLabel] != "dedicated" || !requiresMemoryNodeTaint(template.Tolerations) {
			return verifiedStorage{}, fmt.Errorf("planned Pod must select the dedicated memory-log pool and tolerate its taint")
		}
	}
	if spec.SharedNode != "" && (template.NodeSelector[NodePoolLabel] != sharedNodePool ||
		template.NodeSelector[SharedNodeLabel] != sharedNodeIdentity(spec.SharedNode)) {
		return verifiedStorage{}, fmt.Errorf("planned Pod must select the approved shared memory-log node")
	}
	if len(sharedNodes) > 0 {
		_, pinnedIdentity := template.NodeSelector[SharedNodeLabel]
		if spec.SharedNode != "" || pinnedIdentity || template.NodeSelector[NodePoolLabel] != sharedNodePool || template.NodeName != "" {
			return verifiedStorage{}, fmt.Errorf("planned Pod must use the shared memory-log pool and scheduler placement for the approved node set")
		}
	}
	for key, value := range spec.NodeSelector {
		if current, exists := template.NodeSelector[key]; !exists || current != value {
			return verifiedStorage{}, fmt.Errorf("planned Pod selector does not preserve policy label %s", key)
		}
	}
	nodeAffinity, err := requiredNodeTerms(template.Affinity)
	if err != nil {
		return verifiedStorage{}, err
	}
	if spec.SharedNode != "" {
		if nodeAffinity == nil {
			return verifiedStorage{}, fmt.Errorf("planned Pod must be restricted to shared node %s by name", spec.SharedNode)
		}
		for _, term := range nodeAffinity {
			if !hasSharedNodeMatch(term.fields, spec.SharedNode) {
				return verifiedStorage{}, fmt.Errorf("planned Pod affinity can select nodes other than shared node %s", spec.SharedNode)
			}
		}
	}
	if len(sharedNodes) > 0 {
		if err := verifySharedNodeTerms(nodeAffinity, sharedNodes); err != nil {
			return verifiedStorage{}, err
		}
	}
	ref := spec.CollectorRef
	daemonSet, cachePath, err := readCollectorTemplate(ctx, client, ref)
	if err != nil {
		return verifiedStorage{}, err
	}
	if err := verifyCollectorGuard(ctx, client, ref, cachePath); err != nil {
		return verifiedStorage{}, fmt.Errorf("%w: %v", errCollectorGuardRequired, err)
	}
	pods, err := readyCollectorPods(ctx, client, ref, daemonSet, cachePath)
	if err != nil {
		return verifiedStorage{}, err
	}
	templateGroup := collectorManagedGroup(daemonSet.Spec.Template.Spec, ref.Container)
	// Key presence proves collector availability; the value records group
	// agreement across every matching Ready collector on that node.
	groupMatches := make(map[string]bool, len(pods))
	for _, pod := range pods {
		matches := collectorManagedGroup(pod.Spec, ref.Container) == templateGroup
		if previous, exists := groupMatches[pod.Spec.NodeName]; exists {
			matches = matches && previous
		}
		groupMatches[pod.Spec.NodeName] = matches
	}

	nodeFilter := labels.Set(template.NodeSelector)
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: nodeFilter.AsSelector().String()})
	if err != nil {
		return verifiedStorage{}, fmt.Errorf("list eligible nodes: %w", err)
	}
	storage := verifiedStorage{
		nodes:          make(map[string]struct{}, len(nodes.Items)),
		daemonSetGroup: templateGroup,
	}
	for _, node := range nodes.Items {
		sharedNode := spec.SharedNode
		if sharedNode != "" && node.Name != sharedNode {
			continue
		}
		if len(sharedNodes) > 0 {
			if !slices.Contains(sharedNodes, node.Name) {
				continue
			}
			sharedNode = node.Name
		}
		if !matchesRequiredNodeTerms(node, nodeAffinity) {
			continue
		}
		// Validate even inactive nodes which still advertise the protected label.
		if err := verifyAttestation(node, cachePath, sharedNode); err != nil {
			return verifiedStorage{}, err
		}
		if node.DeletionTimestamp != nil || node.Spec.Unschedulable || !nodeReady(node) {
			continue
		}
		if len(sharedNodes) > 0 && !toleratesSchedulingTaints(node.Spec.Taints, template.Tolerations) {
			return verifiedStorage{}, fmt.Errorf("shared node %s has an untolerated scheduling taint", node.Name)
		}
		if spec.Mode == ModeDaemonSet && len(spec.Files) > 0 &&
			node.Annotations[VerifiedDSFilesBootID] != node.Status.NodeInfo.BootID {
			return verifiedStorage{}, fmt.Errorf("node %s lacks a current boot's DaemonSet view of a Pod Memory emptyDir", node.Name)
		}
		matches, ready := groupMatches[node.Name]
		if !ready {
			return verifiedStorage{}, fmt.Errorf("node %s lacks a ready LoongCollector Pod with the verified cache mapping", node.Name)
		}
		if !matches {
			if len(sharedNodes) > 0 {
				return verifiedStorage{}, fmt.Errorf("LoongCollector on shared node %s does not agree with its DaemonSet machine group", node.Name)
			}
			storage.daemonSetGroup = ""
		}
		storage.nodes[node.Name] = struct{}{}
	}
	for _, name := range sharedNodes {
		if _, eligible := storage.nodes[name]; !eligible {
			return verifiedStorage{}, fmt.Errorf("shared node %s must be ready, storage-attested and match the workload's required placement", name)
		}
	}
	if len(storage.nodes) == 0 && spec.SharedNode != "" {
		return verifiedStorage{}, fmt.Errorf("shared node %s is not ready, storage-attested and approved for workload scheduling", spec.SharedNode)
	}
	if len(storage.nodes) == 0 {
		return verifiedStorage{}, fmt.Errorf("no currently ready, storage-attested nodes match the workload node selector and required node affinity")
	}
	return storage, nil
}

// Only the literal managed ACK group is suitable for asking the SLS operator
// to create a same-name group in the destination Project.
func collectorManagedGroup(spec v1.PodSpec, name string) string {
	for _, container := range spec.Containers {
		if container.Name != name {
			continue
		}
		var group string
		for _, env := range container.Env {
			if env.Name != collectorDefaultGroupEnv {
				continue
			}
			if group != "" || env.ValueFrom != nil || !strings.HasPrefix(env.Value, "k8s-group-") ||
				!collectorGroup.MatchString(env.Value) {
				return ""
			}
			group = env.Value
		}
		return group
	}
	return ""
}

func requiresMemoryNodeTaint(tolerations []v1.Toleration) bool {
	for _, toleration := range tolerations {
		if toleration.Key == MemoryNodeTaint && (toleration.Operator == v1.TolerationOpEqual || toleration.Operator == "") &&
			toleration.Value == "required" && toleration.Effect == v1.TaintEffectNoSchedule {
			return true
		}
	}
	return false
}

type nodeTerm struct {
	selector    labels.Selector
	fields      []v1.NodeSelectorRequirement
	expressions []v1.NodeSelectorRequirement
}

func verifySharedNodeTerms(terms []nodeTerm, names []string) error {
	if len(terms) == 0 {
		return fmt.Errorf("planned Pod requires node affinity for the approved shared node set")
	}
	for _, term := range terms {
		if !slices.ContainsFunc(names, func(name string) bool {
			return hasSharedNodeMatch(term.fields, name) && hasSharedNodeIdentityMatch(term.expressions, name)
		}) {
			return fmt.Errorf("every nonempty required node affinity term must match an approved shared node by name and protected identity")
		}
	}
	return nil
}

func toleratesSchedulingTaints(taints []v1.Taint, tolerations []v1.Toleration) bool {
	for _, taint := range taints {
		if taint.Effect != v1.TaintEffectNoSchedule && taint.Effect != v1.TaintEffectNoExecute {
			continue
		}
		if !slices.ContainsFunc(tolerations, func(toleration v1.Toleration) bool {
			// Comparison operators depend on a cluster feature gate we cannot assume.
			return toleration.ToleratesTaint(klog.Background(), &taint, false)
		}) {
			return false
		}
	}
	return true
}

// Kubernetes ORs terms and ANDs the requirements within each term. An omitted
// selector is unrestricted, while an explicit empty term matches no nodes.
func requiredNodeTerms(affinity *v1.Affinity) ([]nodeTerm, error) {
	if affinity == nil || affinity.NodeAffinity == nil ||
		affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil, nil
	}
	raw := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	terms := make([]nodeTerm, 0, len(raw))
	operators := map[v1.NodeSelectorOperator]selection.Operator{
		v1.NodeSelectorOpIn: selection.In, v1.NodeSelectorOpNotIn: selection.NotIn,
		v1.NodeSelectorOpExists: selection.Exists, v1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
		v1.NodeSelectorOpGt: selection.GreaterThan, v1.NodeSelectorOpLt: selection.LessThan,
	}
	for _, item := range raw {
		if len(item.MatchExpressions) == 0 && len(item.MatchFields) == 0 {
			continue
		}
		term := nodeTerm{selector: labels.NewSelector(), fields: item.MatchFields, expressions: item.MatchExpressions}
		for _, expression := range item.MatchExpressions {
			requirement, err := labels.NewRequirement(expression.Key, operators[expression.Operator], expression.Values)
			if err != nil {
				return nil, fmt.Errorf("invalid workload required node affinity expression for %q: %w", expression.Key, err)
			}
			term.selector = term.selector.Add(*requirement)
		}
		for _, field := range term.fields {
			if field.Key != "metadata.name" || len(field.Values) != 1 ||
				(field.Operator != v1.NodeSelectorOpIn && field.Operator != v1.NodeSelectorOpNotIn) {
				return nil, fmt.Errorf("invalid workload required node affinity field %q", field.Key)
			}
		}
		terms = append(terms, term)
	}
	return terms, nil
}

func matchesRequiredNodeTerms(node v1.Node, terms []nodeTerm) bool {
	if terms == nil {
		return true
	}
	for _, term := range terms {
		if !term.selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		matches := true
		for _, field := range term.fields {
			if (node.Name == field.Values[0]) != (field.Operator == v1.NodeSelectorOpIn) {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func verifyAttestation(node v1.Node, cachePath, sharedNode string) error {
	bootID := node.Status.NodeInfo.BootID
	if bootID == "" || node.Annotations[VerifiedBootID] != bootID {
		return fmt.Errorf("node %s has missing or stale storage attestation for its current boot", node.Name)
	}
	if node.Annotations[VerifiedCachePath] != cachePath {
		return fmt.Errorf("node %s was not attested for the current collector cache host path", node.Name)
	}
	if sharedNode != "" {
		if node.Name != sharedNode || node.Labels[SharedNodeLabel] != sharedNodeIdentity(sharedNode) ||
			node.Labels[NodePoolLabel] != sharedNodePool {
			return fmt.Errorf("node %s is not approved for shared memory-log placement", node.Name)
		}
		for _, taint := range node.Spec.Taints {
			if taint.Key == MemoryNodeTaint {
				return fmt.Errorf("shared node %s still has the dedicated memory-log pool taint", node.Name)
			}
		}
		return nil
	}
	if _, shared := node.Labels[SharedNodeLabel]; shared || node.Labels[NodePoolLabel] != "dedicated" {
		return fmt.Errorf("node %s is not approved for dedicated memory-log placement", node.Name)
	}
	for _, taint := range node.Spec.Taints {
		if taint.Key == MemoryNodeTaint && taint.Value == "required" && taint.Effect == v1.TaintEffectNoSchedule {
			return nil
		}
	}
	return fmt.Errorf("node %s lacks the required dedicated-pool taint", node.Name)
}

func collectorCachePath(spec v1.PodSpec, name string) (string, error) {
	var collector *v1.Container
	for i := range spec.Containers {
		if spec.Containers[i].Name == name {
			collector = &spec.Containers[i]
			break
		}
	}
	if collector == nil {
		return "", fmt.Errorf("LoongCollector container %q not found", name)
	}
	var cache string
	for _, env := range collector.Env {
		if env.Name != collectorCacheEnv {
			continue
		}
		if cache != "" || env.ValueFrom != nil || !path.IsAbs(env.Value) ||
			strings.Contains(env.Value, "$") || path.Clean(env.Value) != env.Value || env.Value == "/" {
			return "", fmt.Errorf("LoongCollector must set a single literal absolute %s", collectorCacheEnv)
		}
		cache = env.Value
	}
	if cache == "" {
		return "", fmt.Errorf("LoongCollector has no literal %s to verify", collectorCacheEnv)
	}

	hostVolumes := make(map[string]string)
	for _, volume := range spec.Volumes {
		if volume.HostPath != nil {
			hostVolumes[volume.Name] = volume.HostPath.Path
		}
	}
	var best *v1.VolumeMount
	var bestPath string
	hostRootVisible := false
	mountsByPath := make(map[string]*v1.VolumeMount, len(collector.VolumeMounts))
	for i := range collector.VolumeMounts {
		mount := &collector.VolumeMounts[i]
		mountPath := path.Clean(mount.MountPath)
		// Managed ACK uses a trailing slash on ancillary mounts such as /var/run/.
		// Allow exactly that spelling difference and compare effective paths below.
		if !path.IsAbs(mountPath) || (mountPath != mount.MountPath &&
			(mountPath == "/" || mount.MountPath != mountPath+"/")) {
			return "", fmt.Errorf("LoongCollector mount %q path %q is not an unambiguous absolute path", mount.Name, mount.MountPath)
		}
		if other, ok := mountsByPath[mountPath]; ok {
			return "", fmt.Errorf("LoongCollector mounts %q and %q share the effective path %q", other.Name, mount.Name, mountPath)
		}
		mountsByPath[mountPath] = mount
		if mountPath == collectorHostRoot && mount.MountPath == mountPath && hostVolumes[mount.Name] == "/" &&
			mount.SubPath == "" && mount.SubPathExpr == "" && mount.ReadOnly &&
			mount.MountPropagation != nil && *mount.MountPropagation == v1.MountPropagationHostToContainer {
			hostRootVisible = true
		}
		if cache == mountPath || strings.HasPrefix(cache, strings.TrimSuffix(mountPath, "/")+"/") {
			if best == nil || len(mountPath) > len(bestPath) {
				best = mount
				bestPath = mountPath
			}
		}
	}
	if !hostRootVisible {
		return "", fmt.Errorf("LoongCollector requires the documented read-only /logtail_host host root with HostToContainer propagation")
	}
	if best == nil || best.ReadOnly || best.SubPath != "" || best.SubPathExpr != "" {
		return "", fmt.Errorf("LoongCollector's cache must have an unambiguous writable hostPath volume mount")
	}
	if best.MountPath != bestPath {
		return "", fmt.Errorf("LoongCollector cache mount %q must use canonical path %q", best.Name, bestPath)
	}
	for mountPath, mount := range mountsByPath {
		if mount != best && strings.HasPrefix(mountPath, bestPath+"/") {
			return "", fmt.Errorf("LoongCollector mount %q at %q hides part of the cache", mount.Name, mount.MountPath)
		}
		if mountPath != collectorHostRoot &&
			(hostMountOverlap(mountPath, collectorHostRoot+"/var/log/pods") ||
				hostMountOverlap(mountPath, collectorHostRoot+"/var/lib/kubelet/pods")) {
			return "", fmt.Errorf("LoongCollector mount %q at %q hides the verified host logs", mount.Name, mount.MountPath)
		}
	}
	hostPath := hostVolumes[best.Name]
	if !path.IsAbs(hostPath) || path.Clean(hostPath) != hostPath || hostPath == "/" {
		return "", fmt.Errorf("LoongCollector's cache volume must map to a dedicated absolute node path")
	}
	suffix := strings.TrimPrefix(cache, bestPath)
	return path.Join(hostPath, suffix), nil
}

func hostMountOverlap(first, second string) bool {
	return first == "/" || second == "/" || first == second ||
		strings.HasPrefix(first, second+"/") || strings.HasPrefix(second, first+"/")
}

func nodeReady(node v1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == v1.NodeReady {
			return condition.Status == v1.ConditionTrue
		}
	}
	return false
}

func collectorPodReady(pod v1.Pod, container string) bool {
	if pod.Status.Phase != v1.PodRunning {
		return false
	}
	ready := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.PodReady && condition.Status == v1.ConditionTrue {
			ready = true
			break
		}
	}
	if !ready {
		return false
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == container {
			return status.Ready && status.State.Running != nil
		}
	}
	return false
}
