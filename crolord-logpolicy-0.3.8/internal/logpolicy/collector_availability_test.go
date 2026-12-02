package logpolicy

import (
	"context"
	"strings"
	"testing"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestReadyCollectorNodes(t *testing.T) {
	type state struct {
		ds        *apps.DaemonSet
		pod       *core.Pod
		cachePath string
	}
	cases := []struct {
		name   string
		mutate func(*state)
		ready  bool
		err    string
	}{
		{name: "current DaemonSet and ready running collector", ready: true},
		{name: "template cache disagrees", mutate: func(s *state) {
			s.cachePath = "/var/lib/different-cache"
		}, err: "does not match expected path"},
		{name: "unobserved DaemonSet generation", mutate: func(s *state) {
			s.ds.Status.ObservedGeneration--
		}, err: "reconciling a new template"},
		{name: "terminating DaemonSet", mutate: func(s *state) {
			now := metav1.Now()
			s.ds.DeletionTimestamp = &now
		}, err: "must have a UID and be active"},
		{name: "Pod from a different DaemonSet UID", mutate: func(s *state) {
			s.pod.OwnerReferences[0].UID = "another-daemonset"
		}},
		{name: "Pod owner name does not match DaemonSet", mutate: func(s *state) {
			s.pod.OwnerReferences[0].Name = "another-daemonset"
		}},
		{name: "terminating Pod", mutate: func(s *state) {
			now := metav1.Now()
			s.pod.DeletionTimestamp = &now
		}},
		{name: "Pod not Ready", mutate: func(s *state) {
			s.pod.Status.Conditions[0].Status = core.ConditionFalse
		}},
		{name: "Pod not running", mutate: func(s *state) {
			s.pod.Status.Phase = core.PodPending
		}},
		{name: "collector not Ready", mutate: func(s *state) {
			s.pod.Status.ContainerStatuses[0].Ready = false
		}},
		{name: "collector not running", mutate: func(s *state) {
			s.pod.Status.ContainerStatuses[0].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{}}
		}},
		{name: "actual Pod cache disagrees with template", mutate: func(s *state) {
			s.pod.Spec.Volumes[1].HostPath.Path = "/var/lib/different-cache"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ds, node, pod := storageFixture()
			s := state{ds: ds, pod: pod, cachePath: node.Annotations[VerifiedCachePath]}
			if tc.mutate != nil {
				tc.mutate(&s)
			}
			kube := fake.NewClientset(s.ds, s.pod)
			nodes, err := ReadyCollectorNodes(context.Background(), kube, spec.CollectorRef, s.cachePath)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || len(nodes) != 0 {
					t.Fatalf("expected no nodes and error %q, got %v and %v", tc.err, nodes, err)
				}
				return
			}
			_, ready := nodes[node.Name]
			if err != nil || ready != tc.ready || len(nodes) > 1 {
				t.Fatalf("node readiness = %v, want %t; err %v", nodes, tc.ready, err)
			}
			for _, action := range kube.Actions() {
				if !action.Matches("get", "daemonsets") && !action.Matches("list", "pods") {
					t.Fatalf("unexpected action: %s %s", action.GetVerb(), action.GetResource().Resource)
				}
			}
		})
	}
}

func TestReadyCollectorNodesPropagatesPodListFailure(t *testing.T) {
	spec, ds, node, _ := storageFixture()
	kube := fake.NewClientset(ds)
	kube.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	nodes, err := ReadyCollectorNodes(context.Background(), kube, spec.CollectorRef, node.Annotations[VerifiedCachePath])
	if err == nil || !strings.Contains(err.Error(), "list live LoongCollector Pods") || len(nodes) != 0 {
		t.Fatalf("expected no nodes on pod list failure, got %v and %v", nodes, err)
	}
}
