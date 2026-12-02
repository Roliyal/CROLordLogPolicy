package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"roliyal.com/crolord/logpolicy/internal/logpolicy"
)

const controllerLeaseName = "crolord-logpolicy"

func configuredLease(kube kubernetes.Interface, localKubeconfig bool) (*resourcelock.LeaseLock, error) {
	namespace := os.Getenv("LOGPOLICY_LEASE_NAMESPACE")
	name := os.Getenv("LOGPOLICY_POD_NAME")
	uid := os.Getenv("LOGPOLICY_POD_UID")
	if localKubeconfig && namespace == "" && name == "" && uid == "" {
		// Preserve the standalone, single-process integration harness.
		return nil, nil
	}
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 || uid == "" {
		return nil, fmt.Errorf("configure the controller Lease namespace, Pod name, and Pod UID")
	}
	return &resourcelock.LeaseLock{
		LeaseMeta: metav1.ObjectMeta{Name: controllerLeaseName, Namespace: namespace},
		Client:    kube.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{
			Identity: name + "/" + uid,
		},
	}, nil
}

func withLeadership(ctx context.Context, lock *resourcelock.LeaseLock, reconcile func(context.Context)) error {
	if lock == nil {
		reconcile(ctx)
		return nil
	}
	started, drained := make(chan struct{}), make(chan struct{})
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: 30 * time.Second,
		RenewDeadline: 15 * time.Second,
		RetryPeriod:   3 * time.Second,
		// A successor waits for expiry even if shutdown is interrupted. The
		// former leader cancels all outstanding API calls before it exits.
		ReleaseOnCancel: false,
		Name:            controllerLeaseName,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leader context.Context) {
				close(started)
				defer close(drained)
				if leader.Err() != nil {
					return
				}
				slog.Info("controller acquired leadership", "identity", lock.Identity())
				reconcile(leader)
			},
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return err
	}
	elector.Run(ctx)
	select {
	case <-started:
		<-drained
	default:
		// A delayed callback receives a cancelled context and skips reconciliation.
	}
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("controller stopped after losing its Kubernetes Lease")
}

func monitorAPI(ctx context.Context, dyn dynamic.Interface, lock *resourcelock.LeaseLock, ready *atomic.Bool) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	defer ready.Store(false)
	for ctx.Err() == nil {
		check, cancel := context.WithTimeout(ctx, 4*time.Second)
		_, err := dyn.Resource(logpolicy.PolicyResource).List(check, metav1.ListOptions{Limit: 1})
		if err == nil && lock != nil {
			// Read through the client. The lock's Get method mutates its
			// in-memory state and belongs to the election goroutine only.
			_, err = lock.Client.Leases(lock.LeaseMeta.Namespace).Get(check, lock.LeaseMeta.Name, metav1.GetOptions{})
		}
		cancel()
		ready.Store(err == nil)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
