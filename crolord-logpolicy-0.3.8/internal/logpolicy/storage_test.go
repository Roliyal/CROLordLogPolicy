package logpolicy

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestVerifyStorageRequiresAttestedMountAndLiveCollector(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*v1.Node, *v1.Pod)
		want   string
	}{
		{"ready", func(*v1.Node, *v1.Pod) {}, ""},
		{"stale boot", func(node *v1.Node, _ *v1.Pod) {
			node.Status.NodeInfo.BootID = "new-boot"
		}, "current boot"},
		{"wrong cache", func(node *v1.Node, _ *v1.Pod) {
			node.Annotations[VerifiedCachePath] = "/var/lib/other-cache"
		}, "current collector cache"},
		{"taint missing", func(node *v1.Node, _ *v1.Pod) { node.Spec.Taints = nil }, "dedicated-pool taint"},
		{"pool label missing", func(node *v1.Node, _ *v1.Pod) { delete(node.Labels, NodePoolLabel) }, "no currently ready"},
		{"mixed placement labels", func(node *v1.Node, _ *v1.Pod) { node.Labels[SharedNodeLabel] = "old-shared-id" }, "not approved for dedicated"},
		{"not schedulable", func(node *v1.Node, _ *v1.Pod) { node.Spec.Unschedulable = true }, "no currently ready"},
		{"unknown node backing", func(node *v1.Node, _ *v1.Pod) { delete(node.Labels, VerifiedNodeLabel) }, "no currently ready"},
		{"collector not ready", func(_ *v1.Node, pod *v1.Pod) {
			pod.Status.ContainerStatuses[0].Ready = false
		}, "lacks a ready"},
		{"dominated cache mount", func(_ *v1.Node, pod *v1.Pod) {
			pod.Spec.Volumes = append(pod.Spec.Volumes, v1.Volume{
				Name:         "unverified",
				VolumeSource: v1.VolumeSource{EmptyDir: &v1.EmptyDirVolumeSource{}},
			})
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts,
				v1.VolumeMount{Name: "unverified", MountPath: "/etc/ilogtail/checkpoint/spool"})
		}, "lacks a ready"},
		{"missing mount propagation", func(_ *v1.Node, pod *v1.Pod) {
			pod.Spec.Containers[0].VolumeMounts[0].MountPropagation = nil
		}, "lacks a ready"},
		{"shadowed node files", func(_ *v1.Node, pod *v1.Pod) {
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts,
				v1.VolumeMount{Name: "shadow", MountPath: "/logtail_host/var/lib/kubelet/pods"})
		}, "lacks a ready"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ds, node, pod := storageFixture()
			tc.mutate(node, pod)
			objects := append([]runtime.Object{ds, node, pod},
				collectorGuardFixture(spec.CollectorRef, "/var/lib/kube-system-logtail-ds/checkpoint/spool")...)
			eligible, err := VerifyStorageForTemplate(context.Background(), fake.NewClientset(objects...), spec, storageTemplate(spec))
			count := len(eligible.nodes)
			if tc.want == "" {
				if err != nil || count != 1 {
					t.Fatalf("got eligible=%d, err=%v", count, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || count != 0 {
				t.Fatalf("expected zero eligible nodes and %q, got %d, %v", tc.want, count, err)
			}
		})
	}
}

func TestVerifyStorageDiscoversManagedGroupFromReadyCollectors(t *testing.T) {
	group := v1.EnvVar{Name: collectorDefaultGroupEnv, Value: "k8s-group-crolord"}
	other := v1.EnvVar{Name: collectorDefaultGroupEnv, Value: "k8s-group-other"}
	referenced := v1.EnvVar{Name: collectorDefaultGroupEnv, ValueFrom: &v1.EnvVarSource{
		ConfigMapKeyRef: &v1.ConfigMapKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "example"}, Key: "group"},
	}}
	cases := []struct {
		name      string
		template  []v1.EnvVar
		readyPods [][]v1.EnvVar
		want      string
	}{
		{"agrees on two nodes", []v1.EnvVar{group}, [][]v1.EnvVar{{group}, {group}}, group.Value},
		{"missing literal", nil, [][]v1.EnvVar{nil}, ""},
		{"missing from one eligible pod", []v1.EnvVar{group}, [][]v1.EnvVar{{group}, nil}, ""},
		{"different live value", []v1.EnvVar{group}, [][]v1.EnvVar{{group}, {other}}, ""},
		{"value from reference", []v1.EnvVar{referenced}, [][]v1.EnvVar{{referenced}}, ""},
		{"duplicate declaration", []v1.EnvVar{group, group}, [][]v1.EnvVar{{group}}, ""},
		{"unmanaged name", []v1.EnvVar{{Name: group.Name, Value: "custom-group"}}, [][]v1.EnvVar{{group}}, ""},
		{"invalid managed name", []v1.EnvVar{{Name: group.Name, Value: "k8s-group-!"}}, [][]v1.EnvVar{{group}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ds, node, pod := storageFixture()
			ds.Spec.Template.Spec.Containers[0].Env = append(ds.Spec.Template.Spec.Containers[0].Env, tc.template...)
			objects := append([]runtime.Object{ds}, collectorGuardFixture(spec.CollectorRef, node.Annotations[VerifiedCachePath])...)
			for i, env := range tc.readyPods {
				liveNode, livePod := node.DeepCopy(), pod.DeepCopy()
				if i > 0 {
					liveNode.Name += "-second"
					livePod.Name += "-second"
				}
				livePod.Spec.NodeName = liveNode.Name
				livePod.Spec.Containers[0].Env = append(livePod.Spec.Containers[0].Env, env...)
				objects = append(objects, liveNode, livePod)
			}
			storage, err := VerifyStorageForTemplate(context.Background(), fake.NewClientset(objects...), spec, storageTemplate(spec))
			if err != nil || len(storage.nodes) != len(tc.readyPods) || storage.daemonSetGroup != tc.want {
				t.Fatalf("got nodes=%v group=%q err=%v; want %d eligible nodes and group %q",
					storage.nodes, storage.daemonSetGroup, err, len(tc.readyPods), tc.want)
			}
		})
	}
}

func TestVerifyStorageRequiresActualPlacementAndGuard(t *testing.T) {
	spec, ds, node, pod := storageFixture()
	kube := fake.NewClientset(ds, node, pod)
	template := storageTemplate(spec)
	if _, err := VerifyStorageForTemplate(context.Background(), kube, spec, template); err == nil ||
		!strings.Contains(err.Error(), "admission guard is unavailable") {
		t.Fatalf("missing guard must block storage verification, got %v", err)
	}
	delete(template.NodeSelector, VerifiedNodeLabel)
	if _, err := VerifyStorageForTemplate(context.Background(), kube, spec, template); err == nil ||
		!strings.Contains(err.Error(), "planned Pod must select storage-attested") {
		t.Fatalf("unconstrained template must block storage verification, got %v", err)
	}
	for _, mutate := range []func(*v1.PodSpec){
		func(template *v1.PodSpec) { delete(template.NodeSelector, NodePoolLabel) },
		func(template *v1.PodSpec) { template.NodeSelector[SharedNodeLabel] = "shared-id" },
	} {
		template = storageTemplate(spec)
		mutate(template)
		if _, err := VerifyStorageForTemplate(context.Background(), kube, spec, template); err == nil ||
			!strings.Contains(err.Error(), "planned Pod must select the dedicated memory-log pool") {
			t.Fatalf("workload without exact dedicated placement must fail, got %v", err)
		}
	}
}

func TestCollectorCachePathAcceptsOnlyUnambiguousAncillaryMounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{name: "managed ACK run mount", path: "/var/run/"},
		{name: "relative", path: "var/run/", want: "not an unambiguous absolute path"},
		{name: "parent traversal", path: "/etc/../run/", want: "not an unambiguous absolute path"},
		{name: "dot segment", path: "/etc/./run/", want: "not an unambiguous absolute path"},
		{name: "repeated interior slash", path: "/var//run/", want: "not an unambiguous absolute path"},
		{name: "repeated trailing slash", path: "/var/run//", want: "not an unambiguous absolute path"},
		{name: "duplicate effective root", path: collectorHostRoot + "/", want: "share the effective path"},
		{name: "duplicate effective cache", path: "/etc/ilogtail/checkpoint/", want: "share the effective path"},
		{name: "nested cache override", path: "/etc/ilogtail/checkpoint/other/", want: "hides part of the cache"},
		{name: "CRI logs override", path: collectorHostRoot + "/var/log/pods/", want: "hides the verified host logs"},
		{name: "CRI parent override", path: collectorHostRoot + "/var/log/", want: "hides the verified host logs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ds, node, _ := storageFixture()
			pod := ds.Spec.Template.Spec.DeepCopy()
			pod.Containers[0].VolumeMounts[2].MountPath = tc.path
			got, err := collectorCachePath(*pod, "loongcollector")
			if tc.want == "" {
				if err != nil || got != node.Annotations[VerifiedCachePath] {
					t.Fatalf("got collector cache %q, err=%v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || got != "" {
				t.Fatalf("want failure containing %q, got path=%q, err=%v", tc.want, got, err)
			}
		})
	}

	for _, tc := range []struct {
		index int
		want  string
	}{
		{index: 0, want: "read-only /logtail_host host root"},
		{index: 1, want: "must use canonical path"},
	} {
		_, ds, _, _ := storageFixture()
		pod := ds.Spec.Template.Spec.DeepCopy()
		mount := &pod.Containers[0].VolumeMounts[tc.index]
		mount.MountPath += "/"
		t.Run(mount.Name+" keeps canonical path", func(t *testing.T) {
			if _, err := collectorCachePath(*pod, "loongcollector"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want failure containing %q, got err=%v", tc.want, err)
			}
		})
	}
}

func storageTemplate(spec PolicySpec) *v1.PodSpec {
	selector := map[string]string{
		VerifiedNodeLabel: "true", v1.LabelOSStable: "linux", v1.LabelTopologyRegion: spec.SLS.Region,
	}
	for key, value := range spec.NodeSelector {
		selector[key] = value
	}
	return &v1.PodSpec{
		NodeSelector: selector,
		Tolerations: []v1.Toleration{{
			Key: MemoryNodeTaint, Operator: v1.TolerationOpEqual, Value: "required", Effect: v1.TaintEffectNoSchedule,
		}},
	}
}

func TestRequiredNodeAffinityMatchesLabelsAndNameWithinTheSameTerm(t *testing.T) {
	_, _, node, _ := storageFixture()
	node.Labels["example.com/memory-tier"] = "4"
	affinity := &v1.Affinity{NodeAffinity: &v1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{
			{},
			{MatchExpressions: []v1.NodeSelectorRequirement{{
				Key: "example.com/memory-tier", Operator: v1.NodeSelectorOpGt, Values: []string{"2"},
			}}, MatchFields: []v1.NodeSelectorRequirement{{
				Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{node.Name},
			}}},
		}},
	}}
	terms, err := requiredNodeTerms(affinity)
	if err != nil || !matchesRequiredNodeTerms(*node, terms) {
		t.Fatalf("expected a match for both required affinity constraints, got %v", err)
	}
	node.Name = "other-node"
	if matchesRequiredNodeTerms(*node, terms) {
		t.Fatal("an empty term cannot match, and both label and name must match within a term")
	}
}

func storageFixture() (PolicySpec, *appsv1.DaemonSet, *v1.Node, *v1.Pod) {
	const cache = "/var/lib/kube-system-logtail-ds/checkpoint"
	const collectorName = "loongcollector"
	const collectorNamespace = "kube-system"
	const nodeName = "ack-node-001"
	propagation := v1.MountPropagationHostToContainer
	container := v1.Container{
		Name: collectorName,
		Env:  []v1.EnvVar{{Name: collectorCacheEnv, Value: "/etc/ilogtail/checkpoint/spool"}},
		VolumeMounts: []v1.VolumeMount{
			{Name: "host", MountPath: collectorHostRoot, ReadOnly: true, MountPropagation: &propagation},
			{Name: "spool", MountPath: "/etc/ilogtail/checkpoint"},
			{Name: "run", MountPath: "/var/run/"},
		},
	}
	podSpec := v1.PodSpec{
		Containers: []v1.Container{container},
		Volumes: []v1.Volume{
			{Name: "host", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/"}}},
			{Name: "spool", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: cache}}},
			{Name: "run", VolumeSource: v1.VolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/var/run/"}}},
		},
	}
	podLabels := map[string]string{"app": "logtail-ds"}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "logtail-ds", Namespace: collectorNamespace, UID: "collector", Generation: 2},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: v1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels}, Spec: podSpec},
		},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 2},
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "logtail-ds-pod", Namespace: collectorNamespace, Labels: podLabels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))},
		},
		Spec: *podSpec.DeepCopy(),
		Status: v1.PodStatus{
			Phase:      v1.PodRunning,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name: collectorName, Ready: true, State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
			}},
		},
	}
	pod.Spec.NodeName = nodeName
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Labels: map[string]string{
				VerifiedNodeLabel: "true", NodePoolLabel: "dedicated", v1.LabelTopologyRegion: "us-west-1", v1.LabelOSStable: "linux",
				"logging.example.com/pool": "memory",
			},
			Annotations: map[string]string{VerifiedBootID: "boot-1", VerifiedCachePath: cache + "/spool"},
		},
		Spec: v1.NodeSpec{
			Taints: []v1.Taint{{Key: MemoryNodeTaint, Value: "required", Effect: v1.TaintEffectNoSchedule}},
		},
		Status: v1.NodeStatus{
			NodeInfo:   v1.NodeSystemInfo{BootID: "boot-1"},
			Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
		},
	}
	return PolicySpec{
		NodeSelector: map[string]string{NodePoolLabel: "dedicated", "logging.example.com/pool": "memory"},
		CollectorRef: CollectorRef{Namespace: collectorNamespace, Name: ds.Name, Container: collectorName},
		SLS:          SLS{Region: "us-west-1"},
	}, ds, node, pod
}
