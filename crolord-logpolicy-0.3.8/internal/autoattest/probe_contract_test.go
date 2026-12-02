package autoattest

import (
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func fixtureProbeSpec(cachePath string) core.PodSpec {
	spec := core.PodSpec{
		ServiceAccountName: attestationProbeName, AutomountServiceAccountToken: ptr.To(false),
		SecurityContext: &core.PodSecurityContext{RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532))},
	}
	container := core.Container{
		Name: attestationContainerName,
		SecurityContext: &core.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
			Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}},
		},
		Env: []core.EnvVar{
			{Name: "NODE_NAME", ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{APIVersion: "v1", FieldPath: "spec.nodeName"}}},
			{Name: "POD_UID", ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
			{Name: "CACHE_HOST_PATH", Value: cachePath},
			{Name: "CRI_MIB", Value: "256"}, {Name: "CACHE_MIB", Value: "512"},
			{Name: "CRI_INODES", Value: "65536"}, {Name: "CACHE_INODES", Value: "65536"},
		},
	}
	for _, mount := range []struct {
		name, source, target string
		kind                 core.HostPathType
	}{
		{"cri", "/var/log/pods", probeCRI, core.HostPathDirectory},
		{"cache", cachePath, probeCache, core.HostPathDirectory},
		{"swaps", "/proc/swaps", probeSwaps, core.HostPathFile},
		{"boot-id", "/proc/sys/kernel/random/boot_id", probeBootID, core.HostPathFile},
	} {
		spec.Volumes = append(spec.Volumes, core.Volume{Name: mount.name, VolumeSource: core.VolumeSource{
			HostPath: &core.HostPathVolumeSource{Path: mount.source, Type: ptr.To(mount.kind)},
		}})
		container.VolumeMounts = append(container.VolumeMounts, core.VolumeMount{Name: mount.name, MountPath: mount.target, ReadOnly: true})
	}
	spec.Containers = []core.Container{container}
	return spec
}

func TestTrustedProbeRejectsAdmissionChanges(t *testing.T) {
	cache := "/var/lib/test-cache"
	spec := fixtureProbeSpec(cache)
	if !trustedProbeSpec(spec, cache) {
		t.Fatal("expected the chart probe contract")
	}
	for name, change := range map[string]func(*core.PodSpec){
		"an injected container":      func(p *core.PodSpec) { p.Containers = append(p.Containers, core.Container{Name: "extra"}) },
		"service account token":      func(p *core.PodSpec) { p.AutomountServiceAccountToken = ptr.To(true) },
		"cache directory changed":    func(p *core.PodSpec) { p.Volumes[1].HostPath.Path = "/var/lib/other-cache" },
		"writable mount":             func(p *core.PodSpec) { p.Containers[0].VolumeMounts[0].ReadOnly = false },
		"incorrect node source":      func(p *core.PodSpec) { p.Containers[0].Env[0].ValueFrom.FieldRef.FieldPath = "metadata.name" },
		"lexical env value injected": func(p *core.PodSpec) { p.Containers[0].Env[3].Value = "$(PROFILE)" },
	} {
		t.Run(name, func(t *testing.T) {
			mutated := spec.DeepCopy()
			change(mutated)
			if trustedProbeSpec(*mutated, cache) {
				t.Fatal("unexpectedly trusted a modified probe")
			}
		})
	}
	live := spec.DeepCopy()
	live.Containers[0].Env[3].Value = "128"
	if !trustedProbeSpec(*live, cache) || probeEnvironmentMatches(spec, *live) {
		t.Fatal("a valid but different requested capacity must not match the DaemonSet environment")
	}
}
