// Command stackyard-manager runs the stackyard controller.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

// RBAC the manager needs for secure metrics and leader election. Reconciler
// permissions are added with the reconciler in M2.
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func main() {
	if err := run(); err != nil {
		slog.Error("stackyard-manager failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		metricsAddr   = flag.String("metrics-bind-address", ":8443", "address the (TLS, authenticated) metrics endpoint binds to")
		healthAddr    = flag.String("health-probe-bind-address", ":8081", "address the health probe endpoint binds to")
		leaderElect   = flag.Bool("leader-elect", false, "enable leader election")
		maxConcurrent = flag.Int("max-concurrent-reconciles", 4, "concurrent Environment reconciles")
		maxEnvs       = flag.Int("max-environments", 400, "global cap on Environments")
	)
	flag.Parse()
	if *maxConcurrent < 1 || *maxEnvs < 1 {
		return fmt.Errorf("max-concurrent-reconciles (%d) and max-environments (%d) must be >= 1", *maxConcurrent, *maxEnvs)
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add client-go scheme: %w", err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add stackyard scheme: %w", err)
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("get kubeconfig: %w", err)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:    *metricsAddr,
			SecureServing:  true,
			FilterProvider: filters.WithAuthenticationAndAuthorization,
		},
		HealthProbeBindAddress:        *healthAddr,
		LeaderElection:                *leaderElect,
		LeaderElectionReleaseOnCancel: true,
		LeaderElectionID:              "stackyard.stackyard.dev",
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add healthz: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add readyz: %w", err)
	}

	// M2: register the EnvironmentReconciler here, passing *maxConcurrent and *maxEnvs.
	log.Info("starting manager", "maxConcurrentReconciles", *maxConcurrent, "maxEnvironments", *maxEnvs)

	return mgr.Start(ctrl.SetupSignalHandler())
}
