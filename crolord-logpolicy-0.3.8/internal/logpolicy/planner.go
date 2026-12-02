package logpolicy

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

var (
	minFileLogSize = resource.MustParse("1Mi")
	maxFileLogSize = resource.MustParse("1Gi")
)

// PlanTemplate prepares the existing workload's Pod template. It keeps
// application stdout/stderr connected to CRI and leaves application containers
// alone except for the explicitly selected file-log mounts.
func PlanTemplate(source *core.PodTemplateSpec, uid types.UID, spec PolicySpec, options Options) (core.PodTemplateSpec, error) {
	if source == nil || uid == "" {
		return core.PodTemplateSpec{}, fmt.Errorf("a source template and policy UID are required")
	}
	if spec.Mode != ModeDaemonSet && spec.Mode != ModeSidecar {
		return core.PodTemplateSpec{}, fmt.Errorf("unsupported collector mode %q", spec.Mode)
	}
	if spec.Mode == ModeSidecar && len(spec.Files) == 0 {
		return core.PodTemplateSpec{}, fmt.Errorf("Sidecar mode requires a file-log directory")
	}
	if spec.SharedNodes != nil {
		if spec.SharedNode != "" {
			return core.PodTemplateSpec{}, fmt.Errorf("spec.sharedNodes cannot be combined with %s", SharedNodeAnnotation)
		}
		names, err := canonicalSharedNodes(spec.SharedNodes)
		if err != nil {
			return core.PodTemplateSpec{}, err
		}
		spec.SharedNodes = names
	}

	planned := source.DeepCopy()
	managed, err := claimTemplate(planned, uid)
	if err != nil {
		return core.PodTemplateSpec{}, err
	}
	boundNode, hasSharedNode := planned.Annotations[SharedNodeAnnotation]
	if managed && boundNode != spec.SharedNode || !managed && hasSharedNode {
		return core.PodTemplateSpec{}, fmt.Errorf("cannot change the shared-node placement of a managed workload")
	}
	if spec.SharedNode != "" {
		planned.Annotations[SharedNodeAnnotation] = spec.SharedNode
	}
	boundNodes, hasSharedNodes := planned.Annotations[SharedNodesAnnotation]
	sharedNodes := strings.Join(spec.SharedNodes, ",")
	if managed && (boundNodes != sharedNodes || hasSharedNodes != (sharedNodes != "")) || !managed && hasSharedNodes {
		return core.PodTemplateSpec{}, fmt.Errorf("cannot change the shared-nodes placement of a managed workload")
	}
	if sharedNodes != "" {
		planned.Annotations[SharedNodesAnnotation] = sharedNodes
	}
	if err := placeOnMemoryNodes(&planned.Spec, spec); err != nil {
		return core.PodTemplateSpec{}, err
	}
	for _, container := range planned.Spec.Containers {
		if isCollectorContainer(container.Name) {
			return core.PodTemplateSpec{}, fmt.Errorf("application container %q uses a reserved collector name", container.Name)
		}
	}
	for _, container := range planned.Spec.InitContainers {
		if isCollectorContainer(container.Name) && (!managed || spec.Mode != ModeSidecar) {
			return core.PodTemplateSpec{}, fmt.Errorf("existing init container %q uses a reserved collector name", container.Name)
		}
	}

	directories := make(map[[2]string]struct{}, len(spec.Files))
	fileCeilings := make(map[string]resource.Quantity)
	for index, file := range spec.Files {
		target := [2]string{file.Container, file.Directory}
		if _, exists := directories[target]; exists {
			return core.PodTemplateSpec{}, fmt.Errorf("file-log directory %q is repeated for container %q", file.Directory, file.Container)
		}
		directories[target] = struct{}{}
		limit, err := resource.ParseQuantity(file.SizeLimit)
		if err != nil || limit.Cmp(minFileLogSize) < 0 || limit.Cmp(maxFileLogSize) > 0 {
			return core.PodTemplateSpec{}, fmt.Errorf("file-log directory %q requires a sizeLimit between 1Mi and 1Gi", file.Directory)
		}
		if err := planFileLog(&planned.Spec, file, FileVolumeName(index), limit, managed, spec.Mode); err != nil {
			return core.PodTemplateSpec{}, err
		}
		ceiling := fileCeilings[file.Container]
		ceiling.Add(limit)
		fileCeilings[file.Container] = ceiling
	}
	for _, container := range planned.Spec.Containers {
		ceiling := fileCeilings[container.Name]
		limit := container.Resources.Limits.Memory()
		// Kubernetes charges memory-backed volume writes to the application.
		// This validates possible headroom, not the application's working set.
		if !ceiling.IsZero() && limit.Sign() > 0 && ceiling.Cmp(*limit) >= 0 {
			return core.PodTemplateSpec{}, fmt.Errorf("file-log volume limits for container %q total %s and must be below its memory limit %s", container.Name, ceiling.String(), limit.String())
		}
	}
	if spec.Mode == ModeSidecar {
		if err := AttachSidecar(&planned.Spec, uid, spec, options); err != nil {
			return core.PodTemplateSpec{}, err
		}
	}
	return *planned, nil
}

func claimTemplate(template *core.PodTemplateSpec, uid types.UID) (bool, error) {
	for _, metadata := range []map[string]string{template.Annotations, template.Labels} {
		for key := range metadata {
			if strings.HasPrefix(key, "online.memorylogs.example.com/") || strings.HasPrefix(key, "memorylogs.example.com/") {
				return false, fmt.Errorf("source template has older log policy metadata %q", key)
			}
		}
	}
	owner, hasOwner := template.Annotations[PolicyUIDAnnotation]
	label, hasLabel := template.Labels[PolicyLabelKey]
	identity := PolicyIdentity(uid)
	if hasOwner || hasLabel {
		if owner != string(uid) || label != identity {
			return false, fmt.Errorf("source template has conflicting log policy ownership")
		}
		return true, nil
	}
	if template.Annotations == nil {
		template.Annotations = make(map[string]string)
	}
	if template.Labels == nil {
		template.Labels = make(map[string]string)
	}
	template.Annotations[PolicyUIDAnnotation] = string(uid)
	template.Labels[PolicyLabelKey] = identity
	return false, nil
}

func placeOnMemoryNodes(pod *core.PodSpec, spec PolicySpec) error {
	if pod.NodeName != "" || pod.HostNetwork || pod.HostPID || pod.HostIPC ||
		(pod.OS != nil && pod.OS.Name != core.Linux) {
		return fmt.Errorf("verified log storage requires Linux scheduler placement and no host namespaces")
	}
	if scheduler := pod.SchedulerName; scheduler != "" && scheduler != core.DefaultSchedulerName {
		return fmt.Errorf("scheduler %q is not supported by verified log placement", scheduler)
	}
	if len(pod.EphemeralContainers) != 0 {
		return fmt.Errorf("workload template contains ephemeral containers")
	}
	if len(spec.NodeSelector) == 0 || (spec.SLS.Region != "us-west-1" && spec.SLS.Region != "us-east-1") {
		return fmt.Errorf("a verified node pool selector and supported SLS region are required")
	}
	if len(spec.SharedNodes) != 0 {
		if spec.NodeSelector[NodePoolLabel] != sharedNodePool {
			return fmt.Errorf("spec.sharedNodes requires the shared node pool")
		}
		for _, selector := range []map[string]string{spec.NodeSelector, pod.NodeSelector} {
			if _, specified := selector[SharedNodeLabel]; specified {
				return fmt.Errorf("node selector %q cannot be combined with spec.sharedNodes", SharedNodeLabel)
			}
		}
	}

	required := maps.Clone(spec.NodeSelector)
	for key, value := range map[string]string{
		VerifiedNodeLabel:        "true",
		core.LabelOSStable:       "linux",
		core.LabelTopologyRegion: spec.SLS.Region,
	} {
		if current, exists := required[key]; exists && current != value {
			return fmt.Errorf("policy node selector %q conflicts with verified log placement", key)
		}
		required[key] = value
	}
	if pod.NodeSelector == nil {
		pod.NodeSelector = make(map[string]string)
	}
	for _, key := range slices.Sorted(maps.Keys(required)) {
		value := required[key]
		if len(validation.IsQualifiedName(key)) != 0 || len(validation.IsValidLabelValue(value)) != 0 {
			return fmt.Errorf("invalid policy node selector %q", key)
		}
		if current, exists := pod.NodeSelector[key]; exists && current != value {
			return fmt.Errorf("workload node selector %q conflicts with verified log placement", key)
		}
		pod.NodeSelector[key] = value
	}
	if spec.SharedNode != "" {
		pinToSharedNode(pod, spec.SharedNode)
		return nil
	}
	if len(spec.SharedNodes) != 0 {
		return pinToSharedNodes(pod, spec.SharedNodes)
	}
	return tolerateMemoryPool(pod)
}

func pinToSharedNode(pod *core.PodSpec, name string) {
	if pod.Affinity == nil {
		pod.Affinity = &core.Affinity{}
	}
	if pod.Affinity.NodeAffinity == nil {
		pod.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	affinity := pod.Affinity.NodeAffinity
	requirement := core.NodeSelectorRequirement{Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{name}}
	if affinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		affinity.RequiredDuringSchedulingIgnoredDuringExecution = &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{
			{MatchFields: []core.NodeSelectorRequirement{requirement}},
		}}
		return
	}
	terms := affinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for i := range terms {
		term := &terms[i]
		// Every existing non-empty term must also match the approved node.
		// Kubernetes treats an empty OR term as matching no nodes.
		if len(term.MatchFields) == 0 && len(term.MatchExpressions) == 0 {
			continue
		}
		if !hasSharedNodeMatch(term.MatchFields, name) {
			term.MatchFields = append(term.MatchFields, requirement)
		}
	}
}

func hasSharedNodeMatch(fields []core.NodeSelectorRequirement, name string) bool {
	return slices.ContainsFunc(fields, func(field core.NodeSelectorRequirement) bool {
		return field.Key == "metadata.name" && field.Operator == core.NodeSelectorOpIn &&
			len(field.Values) == 1 && field.Values[0] == name
	})
}

func pinToSharedNodes(pod *core.PodSpec, names []string) error {
	if pod.Affinity == nil {
		pod.Affinity = &core.Affinity{}
	}
	if pod.Affinity.NodeAffinity == nil {
		pod.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	affinity := pod.Affinity.NodeAffinity
	required := affinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil {
		terms := make([]core.NodeSelectorTerm, 0, len(names))
		for _, name := range names {
			terms = append(terms, constrainSharedNodeTerm(core.NodeSelectorTerm{}, name))
		}
		affinity.RequiredDuringSchedulingIgnoredDuringExecution = &core.NodeSelector{NodeSelectorTerms: terms}
		return nil
	}

	// Kubernetes requires a singleton value in metadata.name matchFields.
	// Intersect the existing OR terms with the approved names by adding
	// a separate AND term for each compatible node and original term.
	terms := make([]core.NodeSelectorTerm, 0, len(required.NodeSelectorTerms))
	candidates := make(map[string]bool, len(names))
	for _, term := range required.NodeSelectorTerms {
		if len(term.MatchFields) == 0 && len(term.MatchExpressions) == 0 {
			// An explicit empty term matches no nodes.
			terms = append(terms, term)
			continue
		}
		for _, name := range names {
			if nodeNameAllowedByTerm(term.MatchFields, name) {
				terms = append(terms, constrainSharedNodeTerm(term, name))
				candidates[name] = true
			}
		}
	}
	for _, name := range names {
		if !candidates[name] {
			return fmt.Errorf("workload required node affinity excludes %q from spec.sharedNodes", name)
		}
	}
	required.NodeSelectorTerms = terms
	return nil
}

func nodeNameAllowedByTerm(fields []core.NodeSelectorRequirement, name string) bool {
	for _, field := range fields {
		if field.Key != "metadata.name" || len(field.Values) != 1 {
			continue
		}
		if field.Operator == core.NodeSelectorOpIn && field.Values[0] != name ||
			field.Operator == core.NodeSelectorOpNotIn && field.Values[0] == name {
			return false
		}
	}
	return true
}

func constrainSharedNodeTerm(original core.NodeSelectorTerm, name string) core.NodeSelectorTerm {
	term := original.DeepCopy()
	if !hasSharedNodeMatch(term.MatchFields, name) {
		term.MatchFields = append(term.MatchFields, core.NodeSelectorRequirement{
			Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{name},
		})
	}
	if !hasSharedNodeIdentityMatch(term.MatchExpressions, name) {
		term.MatchExpressions = append(term.MatchExpressions, core.NodeSelectorRequirement{
			Key: SharedNodeLabel, Operator: core.NodeSelectorOpIn, Values: []string{sharedNodeIdentity(name)},
		})
	}
	return *term
}

func hasSharedNodeIdentityMatch(expressions []core.NodeSelectorRequirement, name string) bool {
	identity := sharedNodeIdentity(name)
	return slices.ContainsFunc(expressions, func(expression core.NodeSelectorRequirement) bool {
		return expression.Key == SharedNodeLabel && expression.Operator == core.NodeSelectorOpIn &&
			len(expression.Values) == 1 && expression.Values[0] == identity
	})
}

func tolerateMemoryPool(pod *core.PodSpec) error {
	want := core.Toleration{
		Key: MemoryNodeTaint, Operator: core.TolerationOpEqual, Value: "required",
		Effect: core.TaintEffectNoSchedule,
	}
	found := false
	for _, toleration := range pod.Tolerations {
		if toleration.Key != MemoryNodeTaint {
			continue
		}
		if toleration.Operator == "" {
			toleration.Operator = core.TolerationOpEqual
		}
		if toleration != want {
			return fmt.Errorf("workload has a conflicting toleration for %q", MemoryNodeTaint)
		}
		found = true
	}
	if !found {
		pod.Tolerations = append(pod.Tolerations, want)
	}
	return nil
}

func isCollectorContainer(name string) bool {
	return name == SidecarSeedName || name == SidecarContainerName
}

func planFileLog(pod *core.PodSpec, file FileLog, volumeName string, limit resource.Quantity, managed bool, mode string) error {
	i := slices.IndexFunc(pod.Containers, func(container core.Container) bool { return container.Name == file.Container })
	if i < 0 || isCollectorContainer(file.Container) {
		return fmt.Errorf("file-log directory %q names unknown application container %q", file.Directory, file.Container)
	}
	container := &pod.Containers[i]
	if err := validateFileDir(file.Directory, container.TerminationMessagePath); err != nil {
		return err
	}
	mountIndex := -1
	for i, mount := range container.VolumeMounts {
		if mount.MountPath == file.Directory && mountIndex == -1 {
			mountIndex = i
			continue
		}
		if pathsOverlap(mount.MountPath, file.Directory) {
			return fmt.Errorf("file-log directory %q in %q overlaps mount %q", file.Directory, file.Container, mount.MountPath)
		}
	}
	newVolume := core.Volume{Name: volumeName, VolumeSource: core.VolumeSource{
		EmptyDir: &core.EmptyDirVolumeSource{Medium: core.StorageMediumMemory, SizeLimit: &limit},
	}}
	exists := slices.IndexFunc(pod.Volumes, func(volume core.Volume) bool { return volume.Name == volumeName })
	if mountIndex == -1 {
		if exists >= 0 || managed {
			return fmt.Errorf("managed file-log volume %q has lost its mount at %q", volumeName, file.Directory)
		}
		pod.Volumes = append(pod.Volumes, newVolume)
		container.VolumeMounts = append(container.VolumeMounts, core.VolumeMount{Name: volumeName, MountPath: file.Directory})
		return nil
	}

	mount := &container.VolumeMounts[mountIndex]
	if mount.ReadOnly || mount.SubPath != "" || mount.SubPathExpr != "" ||
		(mount.MountPropagation != nil && *mount.MountPropagation != core.MountPropagationNone) {
		return fmt.Errorf("file-log directory %q requires a writable whole-volume mount without propagation", file.Directory)
	}
	volumeIndex := slices.IndexFunc(pod.Volumes, func(volume core.Volume) bool { return volume.Name == mount.Name })
	if volumeIndex < 0 || pod.Volumes[volumeIndex].EmptyDir == nil {
		return fmt.Errorf("file-log directory %q must use a dedicated emptyDir", file.Directory)
	}
	medium := pod.Volumes[volumeIndex].EmptyDir.Medium
	if medium != core.StorageMediumDefault && medium != core.StorageMediumMemory {
		return fmt.Errorf("file-log directory %q has an unsupported storage medium %q", file.Directory, medium)
	}
	if managed {
		if volumeIndex != exists || pod.Volumes[volumeIndex].EmptyDir.Medium != core.StorageMediumMemory ||
			pod.Volumes[volumeIndex].EmptyDir.SizeLimit == nil ||
			pod.Volumes[volumeIndex].EmptyDir.SizeLimit.Cmp(limit) != 0 {
			return fmt.Errorf("managed file-log volume %q differs from the policy", volumeName)
		}
		return checkDedicatedVolume(pod, mount.Name, mode == ModeSidecar)
	}
	if exists >= 0 {
		return fmt.Errorf("file-log volume name %q is already in use", volumeName)
	}
	if err := checkDedicatedVolume(pod, mount.Name, false); err != nil {
		return err
	}
	mount.Name = volumeName
	pod.Volumes[volumeIndex] = newVolume
	return nil
}

func checkDedicatedVolume(pod *core.PodSpec, name string, allowCollector bool) error {
	consumers := 0
	for _, containers := range [][]core.Container{pod.Containers, pod.InitContainers} {
		for _, container := range containers {
			for _, mount := range container.VolumeMounts {
				if mount.Name == name && !(allowCollector && container.Name == SidecarContainerName && mount.ReadOnly) {
					consumers++
				}
			}
			for _, device := range container.VolumeDevices {
				if device.Name == name {
					consumers++
				}
			}
		}
	}
	if consumers != 1 {
		return fmt.Errorf("file-log volume %q is shared with another mount or volume device", name)
	}
	return nil
}

func validateFileDir(directory, terminationPath string) error {
	if !path.IsAbs(directory) || directory == "/" || path.Clean(directory) != directory ||
		strings.ContainsAny(directory, `:*?[]{}\`) || strings.ContainsFunc(directory, unicode.IsControl) {
		return fmt.Errorf("file-log directory %q must be a clean non-root absolute path", directory)
	}
	if terminationPath == "" {
		terminationPath = core.TerminationMessagePathDefault
	}
	for _, reserved := range []string{
		"/dev", "/proc", "/sys", "/etc/hosts", "/etc/hostname", "/etc/resolv.conf",
		"/var/run/secrets", "/run/secrets", terminationPath,
	} {
		if pathsOverlap(directory, reserved) {
			return fmt.Errorf("file-log directory %q overlaps runtime path %q", directory, reserved)
		}
	}
	return nil
}

func pathsOverlap(left, right string) bool {
	left, right = path.Clean(left), path.Clean(right)
	return left == right || left == "/" || right == "/" ||
		strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/")
}
