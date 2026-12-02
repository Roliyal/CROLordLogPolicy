package autoattest

import (
	"strconv"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

// trustedProbeSpec limits reports to the unprivileged chart workload and its
// four expected mounts. A Pod admission hook can change a DaemonSet's template
// when creating Pods, so check both the template and the actual reporting Pod.
func trustedProbeSpec(spec core.PodSpec, cachePath string) bool {
	if spec.ServiceAccountName != attestationProbeName || spec.AutomountServiceAccountToken == nil ||
		*spec.AutomountServiceAccountToken || spec.HostNetwork || spec.HostPID || spec.HostIPC ||
		len(spec.Containers) != 1 || len(spec.InitContainers) != 0 || len(spec.EphemeralContainers) != 0 {
		return false
	}
	podSecurity := spec.SecurityContext
	if podSecurity == nil || podSecurity.RunAsNonRoot == nil || !*podSecurity.RunAsNonRoot ||
		podSecurity.RunAsUser == nil || *podSecurity.RunAsUser != 65532 {
		return false
	}
	c := spec.Containers[0]
	security := c.SecurityContext
	if c.Name != attestationContainerName || c.Stdin || c.TTY || c.Lifecycle != nil ||
		len(c.EnvFrom) != 0 || len(c.VolumeDevices) != 0 || security == nil ||
		(security.Privileged != nil && *security.Privileged) ||
		(security.RunAsUser != nil && *security.RunAsUser != 65532) ||
		(security.RunAsNonRoot != nil && !*security.RunAsNonRoot) ||
		security.AllowPrivilegeEscalation == nil || *security.AllowPrivilegeEscalation ||
		security.ReadOnlyRootFilesystem == nil || !*security.ReadOnlyRootFilesystem ||
		security.Capabilities == nil || len(security.Capabilities.Add) != 0 ||
		len(security.Capabilities.Drop) != 1 || security.Capabilities.Drop[0] != "ALL" {
		return false
	}

	type expectedMount struct {
		source, target string
		kind           core.HostPathType
	}
	expected := map[string]expectedMount{
		"cri":     {"/var/log/pods", probeCRI, core.HostPathDirectory},
		"cache":   {cachePath, probeCache, core.HostPathDirectory},
		"swaps":   {"/proc/swaps", probeSwaps, core.HostPathFile},
		"boot-id": {"/proc/sys/kernel/random/boot_id", probeBootID, core.HostPathFile},
	}
	if len(spec.Volumes) != len(expected) || len(c.VolumeMounts) != len(expected) {
		return false
	}
	mounted := make(map[string]bool, len(expected))
	for _, mount := range c.VolumeMounts {
		want, ok := expected[mount.Name]
		if !ok || mounted[mount.Name] || !mount.ReadOnly || mount.MountPath != want.target ||
			mount.SubPath != "" || mount.SubPathExpr != "" ||
			(mount.MountPropagation != nil && *mount.MountPropagation != core.MountPropagationNone) {
			return false
		}
		mounted[mount.Name] = true
	}
	bound := make(map[string]bool, len(expected))
	for _, volume := range spec.Volumes {
		want, ok := expected[volume.Name]
		host := volume.HostPath
		if !ok || bound[volume.Name] || host == nil || host.Path != want.source || host.Type == nil || *host.Type != want.kind {
			return false
		}
		bound[volume.Name] = true
	}

	fieldSources := map[string]string{"NODE_NAME": "spec.nodeName", "POD_UID": "metadata.uid"}
	limits := map[string]bool{"CRI_MIB": true, "CACHE_MIB": true, "CRI_INODES": true, "CACHE_INODES": true}
	if len(c.Env) != len(fieldSources)+len(limits)+1 {
		return false
	}
	seen := make(map[string]bool, len(c.Env))
	for _, env := range c.Env {
		if seen[env.Name] {
			return false
		}
		seen[env.Name] = true
		switch {
		case env.Name == "CACHE_HOST_PATH":
			if env.ValueFrom != nil || env.Value != cachePath {
				return false
			}
		case fieldSources[env.Name] != "":
			if env.Value != "" || env.ValueFrom == nil || env.ValueFrom.FieldRef == nil ||
				env.ValueFrom.FieldRef.FieldPath != fieldSources[env.Name] {
				return false
			}
		case limits[env.Name]:
			n, err := strconv.ParseUint(env.Value, 10, 32)
			if env.ValueFrom != nil || err != nil || n == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func probeEnvironmentMatches(template, live core.PodSpec) bool {
	return len(template.Containers) == 1 && len(live.Containers) == 1 &&
		equality.Semantic.DeepEqual(template.Containers[0].Env, live.Containers[0].Env)
}
