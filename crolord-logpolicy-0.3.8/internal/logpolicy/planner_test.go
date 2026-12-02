package logpolicy

import (
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const testPolicyUID types.UID = "33333333-3333-4333-8333-333333333333"

func testPlanInputs() (*core.PodTemplateSpec, PolicySpec, Options) {
	return &core.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{"app": "nginx"}, Annotations: map[string]string{"app.example.org/config": "preserve"},
		},
		Spec: core.PodSpec{
			NodeSelector: map[string]string{"disktype": "ssd"},
			Containers: []core.Container{{
				Name: "nginx", Image: "nginx:1.14.2", Command: []string{"nginx"},
				Args: []string{"-g", "daemon off;"}, Stdin: true,
				VolumeMounts: []core.VolumeMount{{Name: "oldlogs", MountPath: "/var/log/app"}},
				Resources: core.ResourceRequirements{
					Requests: core.ResourceList{core.ResourceMemory: resource.MustParse("64Mi")},
				},
			}},
			InitContainers: []core.Container{{Name: "legacy-init", Image: "busybox:1.36"}},
			Volumes: []core.Volume{{Name: "oldlogs", VolumeSource: core.VolumeSource{
				EmptyDir: &core.EmptyDirVolumeSource{},
			}}},
		},
	}, PolicySpec{
		Mode:         ModeDaemonSet,
		SLS:          SLS{Region: "us-west-1", Project: "silicon-test", Logstore: "online-no-disk"},
		NodeSelector: map[string]string{"memorylogs.example.com/pool": "dedicated"},
		Files: []FileLog{{
			Container: "nginx", Directory: "/var/log/app", Pattern: "*.log", SizeLimit: "24Mi",
		}},
	}, Options{
		MachineGroup: "k8s-group-test",
		AccountID:    "1234567890123456",
		SidecarImage: "registry.example.com/vendor/loongcollector@sha256:" + strings.Repeat("a", 64),
	}
}

func TestPlanTemplatePreservesNativeStreamsAndApplication(t *testing.T) {
	source, spec, options := testPlanInputs()
	before := source.DeepCopy()
	planned, err := PlanTemplate(source, testPolicyUID, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(source, before) {
		t.Fatal("the original Pod template was mutated")
	}
	if planned.Labels["app"] != "nginx" || planned.Labels[PolicyLabelKey] != PolicyIdentity(testPolicyUID) ||
		planned.Annotations[PolicyUIDAnnotation] != string(testPolicyUID) ||
		planned.Annotations["app.example.org/config"] != "preserve" {
		t.Fatalf("unexpected template metadata %+v", planned.ObjectMeta)
	}
	expected := before.Spec.Containers[0].DeepCopy()
	expected.VolumeMounts[0].Name = FileVolumeName(0)
	if !equality.Semantic.DeepEqual(&planned.Spec.Containers[0], expected) {
		t.Fatal("application fields have changed beyond the selected mount")
	}
	if !equality.Semantic.DeepEqual(planned.Spec.InitContainers, source.Spec.InitContainers) {
		t.Fatal("unrelated init containers have changed")
	}
	volume := planned.Spec.Volumes[0]
	limit := resource.MustParse("24Mi")
	if volume.Name != FileVolumeName(0) || volume.EmptyDir == nil ||
		volume.EmptyDir.Medium != core.StorageMediumMemory || volume.EmptyDir.SizeLimit.Cmp(limit) != 0 {
		t.Fatalf("unexpected file-log volume %+v", volume)
	}
	if planned.Spec.NodeSelector[VerifiedNodeLabel] != "true" ||
		planned.Spec.NodeSelector[core.LabelTopologyRegion] != "us-west-1" ||
		planned.Spec.NodeSelector["disktype"] != "ssd" ||
		len(planned.Spec.Tolerations) != 1 || planned.Spec.Tolerations[0].Key != MemoryNodeTaint {
		t.Fatal("planning did not retain selectors and add verified scheduling")
	}
	replanned, err := PlanTemplate(&planned, testPolicyUID, spec, options)
	if err != nil || !equality.Semantic.DeepEqual(&planned, &replanned) {
		t.Fatalf("replanning was not idempotent: %v", err)
	}
}

func TestPlanTemplateRejectsConflictsBeforeMutation(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*core.PodTemplateSpec, *PolicySpec)
		want string
	}{
		{"plm", func(p *core.PodTemplateSpec, _ *PolicySpec) {
			p.Labels["online.memorylogs.example.com/candidate"] = "old"
		}, "older log policy"},
		{"different owner", func(p *core.PodTemplateSpec, _ *PolicySpec) {
			p.Annotations[PolicyUIDAnnotation] = "another-policy"
		}, "conflicting log policy ownership"},
		{"node conflict", func(p *core.PodTemplateSpec, _ *PolicySpec) {
			p.Spec.NodeSelector[core.LabelTopologyRegion] = "us-east-1"
		}, "node selector"},
		{"parent mount", func(p *core.PodTemplateSpec, _ *PolicySpec) {
			p.Spec.Containers[0].VolumeMounts[0].MountPath = "/var/log"
		}, "overlaps mount"},
		{"shared logs", func(p *core.PodTemplateSpec, _ *PolicySpec) {
			p.Spec.InitContainers[0].VolumeMounts = []core.VolumeMount{{Name: "oldlogs", MountPath: "/var/log/other"}}
		}, "shared with another mount"},
		{"pvc", func(p *core.PodTemplateSpec, _ *PolicySpec) {
			p.Spec.Volumes[0].VolumeSource = core.VolumeSource{
				PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "my-pvc"},
			}
		}, "dedicated emptyDir"},
		{"runtime path", func(_ *core.PodTemplateSpec, p *PolicySpec) {
			p.Files[0].Directory = "/var/run"
		}, "overlaps runtime path"},
		{"volume size", func(_ *core.PodTemplateSpec, p *PolicySpec) {
			p.Files[0].SizeLimit = "2Gi"
		}, "sizeLimit between"},
		{"aggregate file budget", func(source *core.PodTemplateSpec, p *PolicySpec) {
			source.Spec.Containers[0].Resources.Limits = core.ResourceList{core.ResourceMemory: resource.MustParse("64Mi")}
			p.Files = append(p.Files, FileLog{Container: "nginx", Directory: "/var/log/other", Pattern: "*.log", SizeLimit: "40Mi"})
		}, "total 64Mi and must be below its memory limit 64Mi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, spec, options := testPlanInputs()
			tc.edit(source, &spec)
			before := source.DeepCopy()
			_, err := PlanTemplate(source, testPolicyUID, spec, options)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("wanted rejection containing %q, got %v", tc.want, err)
			}
			if !equality.Semantic.DeepEqual(source, before) {
				t.Fatal("the original Pod template was mutated")
			}
		})
	}
}

func TestPlanTemplateAddsMissingFileMountAndRejectsStorageDrift(t *testing.T) {
	source, spec, options := testPlanInputs()
	source.Spec.Containers[0].VolumeMounts = nil
	source.Spec.Volumes = nil

	planned, err := PlanTemplate(source, testPolicyUID, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(planned.Spec.Containers[0].VolumeMounts) != 1 || planned.Spec.Containers[0].VolumeMounts[0].MountPath != spec.Files[0].Directory ||
		len(planned.Spec.Volumes) != 1 || planned.Spec.Volumes[0].EmptyDir == nil ||
		planned.Spec.Volumes[0].EmptyDir.Medium != core.StorageMediumMemory {
		t.Fatal("the missing log volume was not added as a memory-backed mount")
	}
	planned.Spec.Volumes[0].EmptyDir.Medium = core.StorageMediumDefault
	_, err = PlanTemplate(&planned, testPolicyUID, spec, options)
	if err == nil || !strings.Contains(err.Error(), "differs from the policy") {
		t.Fatalf("expected managed volume drift rejection, got %v", err)
	}
}

func TestPlanTemplateSidecarOnlyReadsDeclaredFiles(t *testing.T) {
	source, spec, options := testPlanInputs()
	spec.Mode = ModeSidecar
	planned, err := PlanTemplate(source, testPolicyUID, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	if len(planned.Spec.Containers) != 1 || len(planned.Spec.InitContainers) != 3 {
		t.Fatalf("unexpected regular/init containers %d/%d", len(planned.Spec.Containers), len(planned.Spec.InitContainers))
	}
	collector := planned.Spec.InitContainers[1]
	if collector.Name != SidecarContainerName || collector.RestartPolicy == nil || *collector.RestartPolicy != core.ContainerRestartPolicyAlways {
		t.Fatal("collector is not an application-independent native sidecar")
	}
	mounted := false
	for _, mount := range collector.VolumeMounts {
		if mount.Name == FileVolumeName(0) {
			mounted = mount.ReadOnly
		}
	}
	if !mounted {
		t.Fatal("collector does not read the selected file volume")
	}
	if !equality.Semantic.DeepEqual(planned.Spec.InitContainers[2], source.Spec.InitContainers[0]) {
		t.Fatal("Sidecar planning did not retain the existing init container")
	}
	replanned, err := PlanTemplate(&planned, testPolicyUID, spec, options)
	if err != nil || !equality.Semantic.DeepEqual(&planned, &replanned) {
		t.Fatalf("Sidecar replanning was not idempotent: %v", err)
	}
}
