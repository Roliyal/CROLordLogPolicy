package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"roliyal.com/crolord/logpolicy/internal/autoattest"
	"roliyal.com/crolord/logpolicy/internal/logpolicy"
)

func main() {
	kubeconfig := flag.String("kubeconfig", "", "Kubeconfig used for local integration tests")
	probe := flag.Bool("node-probe", false, "Inspect local mounts and emit storage proofs")
	attest := flag.Bool("node-attestor", false, "Apply validated dedicated-node storage proofs")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	var err error
	switch {
	case *probe && (*attest || *kubeconfig != ""):
		err = fmt.Errorf("node-probe runs without a Kubernetes client and cannot be combined with node-attestor")
	case *probe:
		err = autoattest.RunProbe(ctx, os.Stdout)
	case *attest:
		err = runAttestor(ctx, *kubeconfig)
	default:
		err = run(ctx, *kubeconfig)
	}
	if err != nil {
		slog.Error("crolord-logpolicy stopped", "error", err)
		os.Exit(1)
	}
}

func runAttestor(ctx context.Context, kubeconfig string) error {
	cfg, err := kubeClientConfig(kubeconfig)
	if err != nil {
		return err
	}
	cfg.Timeout = 10 * time.Second
	cfg.QPS, cfg.Burst = 20, 40
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	return autoattest.RunAttestor(ctx, kube, autoattest.AttestorOptions{
		Namespace: os.Getenv("POD_NAMESPACE"),
		Image:     os.Getenv("PROBE_IMAGE"),
		CachePath: os.Getenv("CACHE_HOST_PATH"),
		Collector: logpolicy.CollectorRef{
			Namespace: os.Getenv("LOGPOLICY_DAEMONSET_NAMESPACE"),
			Name:      os.Getenv("LOGPOLICY_DAEMONSET_NAME"),
			Container: os.Getenv("LOGPOLICY_DAEMONSET_CONTAINER"),
		},
		AdoptExistingProofs: os.Getenv("ADOPT_LEGACY_ATTESTATIONS") == "true",
	})
}

func kubeClientConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		return clientcmd.BuildConfigFromFlags("", kubeconfig)
	}
	return rest.InClusterConfig()
}

func run(ctx context.Context, kubeconfig string) error {
	options := logpolicy.Options{
		CollectorRef: logpolicy.CollectorRef{
			Namespace: os.Getenv("LOGPOLICY_DAEMONSET_NAMESPACE"),
			Name:      os.Getenv("LOGPOLICY_DAEMONSET_NAME"),
			Container: os.Getenv("LOGPOLICY_DAEMONSET_CONTAINER"),
		},
		MachineGroup: os.Getenv("LOGPOLICY_MACHINE_GROUP"),
		AccountID:    os.Getenv("LOGPOLICY_ACCOUNT_ID"),
		SidecarImage: os.Getenv("LOGPOLICY_SIDECAR_IMAGE"),
		DefaultSLS: logpolicy.SLS{
			Region: "us-west-1", Project: os.Getenv("LOGPOLICY_DEFAULT_SLS_PROJECT"),
			Logstore: os.Getenv("LOGPOLICY_DEFAULT_SLS_LOGSTORE"),
		},
	}
	if err := logpolicy.ValidateDefaultSLS(options.DefaultSLS); err != nil {
		return err
	}
	if options.CollectorRef.Namespace == "" || options.CollectorRef.Name == "" ||
		options.CollectorRef.Container == "" {
		return fmt.Errorf("configure the existing LoongCollector DaemonSet")
	}
	if err := logpolicy.ValidateMachineGroup(options.MachineGroup); err != nil {
		return err
	}
	cfg, err := kubeClientConfig(kubeconfig)
	if err != nil {
		return err
	}
	cfg.Timeout = 12 * time.Second
	cfg.QPS, cfg.Burst = 30, 60
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	lock, err := configuredLease(kube, kubeconfig != "")
	if err != nil {
		return err
	}
	address := os.Getenv("HEALTH_BIND_ADDRESS")
	if address == "" {
		address = ":8081"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	var ready atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second}
	httpResult := make(chan error, 1)
	go func() { httpResult <- server.Serve(listener) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()

	workers, cancelWorkers := context.WithCancel(ctx)
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		monitorAPI(workers, dyn, lock, &ready)
	}()
	defer func() {
		cancelWorkers()
		<-healthDone
	}()

	reconciler := &logpolicy.Reconciler{Kube: kube, Dynamic: dyn, Options: options}
	workerResult := make(chan error, 1)
	go func() {
		workerResult <- withLeadership(workers, lock, func(leader context.Context) {
			reconcilePolicies(leader, dyn, reconciler)
		})
	}()
	select {
	case err := <-workerResult:
		return err
	case err := <-httpResult:
		cancelWorkers()
		<-workerResult
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func reconcilePolicies(ctx context.Context, dyn dynamic.Interface, reconciler *logpolicy.Reconciler) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		poll(ctx, dyn, reconciler)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func poll(ctx context.Context, dyn dynamic.Interface, reconciler *logpolicy.Reconciler) {
	options := metav1.ListOptions{Limit: 100}
	for ctx.Err() == nil {
		policies, err := dyn.Resource(logpolicy.PolicyResource).List(ctx, options)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("list workload log policies", "error", err)
			}
			return
		}
		for i := range policies.Items {
			if ctx.Err() != nil {
				return
			}
			policy := &policies.Items[i]
			reconcileCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
			err := reconciler.Reconcile(reconcileCtx, policy)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Error("reconcile workload log policy", "policy", policy.GetNamespace()+"/"+policy.GetName(), "error", err)
			}
		}
		options.Continue = policies.GetContinue()
		if options.Continue == "" {
			return
		}
	}
}
