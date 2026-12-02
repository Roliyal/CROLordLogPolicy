package logpolicy

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

func collectorFixture() (types.UID, PolicySpec, Options) {
	return "12345-policy", PolicySpec{
		ContainerNames: []string{"web", "nginx", "nginx"},
		SLS:            SLS{Region: "us-west-1", Project: "demo-project", Logstore: "demo-logstore"},
		Files:          []FileLog{{Container: "nginx", Directory: "/var/app/log", Pattern: "*.log", SizeLimit: "64Mi"}},
	}, Options{
		MachineGroup: "k8s-group-demo",
		AccountID:    "1234567890123456",
		SidecarImage: "registry.example/loongcollector@sha256:" + strings.Repeat("1", 64),
	}
}

func TestPipelineSourcesAreExclusive(t *testing.T) {
	for _, mode := range []string{"DaemonSet", "Sidecar"} {
		t.Run(mode, func(t *testing.T) {
			uid, spec, options := collectorFixture()
			spec.Mode = mode
			pipelines, err := BuildPipelines("apps.example", uid, spec, options)
			if err == nil {
				t.Fatal("accepted an invalid Kubernetes namespace")
			}
			pipelines, err = BuildPipelines("apps-example", uid, spec, options)
			if err != nil || len(pipelines) != 2 {
				t.Fatalf("one native stdio and one file pipeline required, got %d: %v", len(pipelines), err)
			}
			identity := PolicyIdentity(uid)
			for _, rule := range pipelines {
				p, _, _ := unstructured.NestedMap(rule.Object, "spec", "project")
				if !reflect.DeepEqual(p, map[string]any{"name": "demo-project"}) {
					t.Fatalf("Project credentials must be left to ACK operator, got %v", p)
				}
				if rule.GetAnnotations()[PolicyUIDAnnotation] != string(uid) || rule.GetLabels()[PolicyLabelKey] != identity {
					t.Fatal("missing policy ownership")
				}
				if got := pipelineShippingRegion(rule.Object["spec"].(map[string]any)); got != spec.SLS.Region {
					t.Errorf("unverified output endpoint, region %q", got)
				}
			}
			stdio := onlyPlugin(t, pipelines[0])
			if stdio["Type"] != "input_container_stdio" || stdio["IgnoringStdout"] != false || stdio["IgnoringStderr"] != false ||
				stdio["AllowingIncludedByMultiConfigs"] != false {
				t.Fatalf("incorrect native stdio input: %v", stdio)
			}
			groups, _, _ := unstructured.NestedSlice(pipelines[0].Object, "spec", "machineGroups")
			if !equalCollectorJSON(groups, []any{map[string]any{"name": options.MachineGroup}}) {
				t.Fatalf("stdio must use the DaemonSet group: %v", groups)
			}
			filters := stdio["ContainerFilters"].(map[string]any)
			if filters["K8sContainerRegex"] != "^(nginx|web)$" || filters["K8sNamespaceRegex"] != "^apps-example$" ||
				!equalCollectorJSON(filters["IncludeK8sLabel"], map[string]any{PolicyLabelKey: identity}) {
				t.Fatalf("native stdio selection too broad: %v", filters)
			}
			file := onlyPlugin(t, pipelines[1])
			groups, _, _ = unstructured.NestedSlice(pipelines[1].Object, "spec", "machineGroups")
			wantGroup, wantPath := options.MachineGroup, "/var/app/log/*.log"
			if mode == "Sidecar" {
				wantGroup, wantPath = identity, "/ack-memory-logs/input/nginx/files-0/*.log"
			}
			if file["Type"] != "input_file" || !equalCollectorJSON(file["FilePaths"], []any{wantPath}) ||
				file["EnableContainerDiscovery"] != (mode == "DaemonSet") ||
				!equalCollectorJSON(groups, []any{map[string]any{"name": wantGroup}}) {
				t.Fatalf("file pipeline for %s is incorrect: %v, %v", mode, groups, file)
			}
			if mode == "DaemonSet" && file["ContainerFilters"].(map[string]any)["K8sContainerRegex"] != "^nginx$" {
				t.Fatalf("file log collector is not scoped to the declared app container")
			}
			if mode == "Sidecar" && file["ContainerFilters"] != nil {
				t.Fatalf("Sidecar reads only its local mounted files, filters=%v", file["ContainerFilters"])
			}
		})
	}
}

func TestPipelineAcknowledgeEffectiveScope(t *testing.T) {
	uid, spec, options := collectorFixture()
	spec.Mode = "Sidecar"
	rules, err := BuildPipelines("apps", uid, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		want := rule.Object["spec"].(map[string]any)
		applied := rule.DeepCopy().Object["spec"].(map[string]any)
		config := applied["config"].(map[string]any)
		config["name"] = rule.GetName()
		config["configTags"] = map[string]any{"sls.crd.cluster": "demo"}
		applied["project"].(map[string]any)["endpoint"] = "us-west-1.log.aliyuncs.com"
		input := config["inputs"].([]any)[0].(map[string]any)
		delete(input, "IgnoringStdout")
		delete(input, "FileEncoding")
		if filters, ok := input["ContainerFilters"].(map[string]any); ok {
			filters["ExcludeEnv"] = map[string]any{}
		}
		rule.Object["status"] = map[string]any{"success": true, "lastAppliedConfig": applied}
		if ok, note := PipelineReady(rule, options.AccountID); !ok {
			t.Fatal(note)
		}
		if match := PipelineSpecDifference(rule.GetName(), options.AccountID, want, rule.Object["spec"]); match != "" {
			t.Fatal(match)
		}
		applied["machineGroups"] = []any{map[string]any{"name": "another-policy"}}
		if ok, note := PipelineReady(rule, options.AccountID); ok {
			t.Fatalf("accepted an unrelated machine group: %s", note)
		}
	}
}

func TestPipelineDelegatesMissingGroupToACKDefault(t *testing.T) {
	uid, spec, options := collectorFixture()
	spec.Mode = ModeSidecar
	options.MachineGroup = ""
	rules, err := BuildPipelines("apps", uid, spec, options)
	if err != nil {
		t.Fatal(err)
	}
	native := rules[0]
	if _, found, err := unstructured.NestedSlice(native.Object, "spec", "machineGroups"); err != nil || found {
		t.Fatal("native rule must omit machineGroups when delegating to ACK")
	}
	groups, _, _ := unstructured.NestedSlice(rules[1].Object, "spec", "machineGroups")
	if !equalCollectorJSON(groups, []any{map[string]any{"name": PolicyIdentity(uid)}}) {
		t.Fatal("Sidecar still needs the ID of its own file group")
	}
	requested := native.Object["spec"].(map[string]any)
	applied := native.DeepCopy().Object["spec"].(map[string]any)
	cloudConfig := applied["config"].(map[string]any)
	cloudConfig["configTags"] = map[string]any{"sls.crd.cluster": "c-test-west"}
	native.Object["status"] = map[string]any{"success": true, "lastAppliedConfig": applied}
	for _, tc := range []struct {
		name   string
		groups []any
		ready  bool
	}{
		{"resolved default", []any{map[string]any{"name": "k8s-group-c-test-west"}}, true},
		{"missing group", nil, false},
		{"different cluster", []any{map[string]any{"name": "k8s-group-c-test-east"}}, false},
		{"multiple groups", []any{map[string]any{"name": "k8s-group-c-test-west"}, map[string]any{"name": "foreign"}}, false},
		{"malformed entry", []any{map[string]any{"name": "k8s-group-c-test-west", "unexpected": true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applied["machineGroups"] = tc.groups
			if ready, note := PipelineReady(native, ""); ready != tc.ready {
				t.Fatalf("got ready=%v, want %v (%s)", ready, tc.ready, note)
			}
		})
	}
	admitted := native.DeepCopy().Object["spec"].(map[string]any)
	admitted["machineGroups"] = []any{}
	if diff := PipelineSpecDifference(native.GetName(), "", requested, admitted); diff != "" {
		t.Fatal(diff)
	}
}

func TestSidecarOnlyMountsFileInputsAndUsesMemory(t *testing.T) {
	uid, spec, options := collectorFixture()
	spec.Mode = "Sidecar"
	size := resource.MustParse("64Mi")
	pod := &corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "nginx", Image: "app:original", Args: []string{"original"}}},
		InitContainers: []corev1.Container{{Name: "original-init", Image: "app:init"}},
		Volumes: []corev1.Volume{{
			Name: FileVolumeName(0), VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumMemory, SizeLimit: &size,
			}},
		}},
	}
	original := pod.Containers[0].DeepCopy()
	if err := AttachSidecar(pod, uid, spec, options); err != nil {
		t.Fatal(err)
	}
	sidecar := pod.InitContainers[1]
	if len(pod.Containers) != 1 || !reflect.DeepEqual(original, &pod.Containers[0]) ||
		len(pod.InitContainers) != 3 || pod.InitContainers[0].Name != SidecarSeedName ||
		sidecar.Name != SidecarContainerName || sidecar.RestartPolicy == nil ||
		*sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways ||
		pod.InitContainers[2].Name != "original-init" {
		t.Fatalf("original workloads or sidecar lifecycle were modified incorrectly")
	}
	if mount := sidecar.VolumeMounts[0]; mount.Name != FileVolumeName(0) || !mount.ReadOnly ||
		mount.MountPath != "/ack-memory-logs/input/nginx/files-0" {
		t.Fatalf("file mount must be local and read-only, got %+v", mount)
	}
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds != 120 {
		t.Fatal("file collector requires enough shared termination grace for drain")
	}
	settings := make(map[string]string)
	for _, env := range sidecar.Env {
		settings[env.Name] = env.Value
	}
	if settings["enable_full_drain_mode"] != "true" || settings["LOONG_CHECK_POINT_DUMP_INTERVAL"] != "60" {
		t.Fatal("full drain and bounded checkpoint cadence must be enabled")
	}
	for _, volume := range pod.Volumes {
		if volume.EmptyDir == nil || volume.EmptyDir.Medium != corev1.StorageMediumMemory ||
			volume.EmptyDir.SizeLimit == nil || volume.EmptyDir.SizeLimit.Sign() <= 0 {
			t.Fatalf("unexpected non-memory or unbounded mount %+v", volume)
		}
	}
	planned := pod.DeepCopy()
	if err := AttachSidecar(pod, uid, spec, options); err != nil || !reflect.DeepEqual(planned, pod) {
		t.Fatalf("reattaching must be idempotent: %v", err)
	}
	legacy := planned.DeepCopy()
	legacy.InitContainers[1] = previousCollector(legacy.InitContainers[1])
	longerGrace := int64(180)
	legacy.TerminationGracePeriodSeconds = &longerGrace
	if err := AttachSidecar(legacy, uid, spec, options); err != nil ||
		!reflect.DeepEqual(legacy.InitContainers, planned.InitContainers) || *legacy.TerminationGracePeriodSeconds != longerGrace {
		t.Fatalf("the exact previous managed collector must upgrade and preserve a longer grace period: %v", err)
	}
	pod.InitContainers[1].VolumeMounts[0].ReadOnly = false
	if err := AttachSidecar(pod, uid, spec, options); err == nil {
		t.Fatal("expected unsafe managed Sidecar drift rejection")
	}
}

func onlyPlugin(t *testing.T, rule *unstructured.Unstructured) map[string]any {
	t.Helper()
	inputs, _, _ := unstructured.NestedSlice(rule.Object, "spec", "config", "inputs")
	if len(inputs) != 1 {
		t.Fatalf("expected exactly one input on %s", rule.GetName())
	}
	return inputs[0].(map[string]any)
}
