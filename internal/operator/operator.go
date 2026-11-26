// Package operator wires the controller, webhooks, metrics and leader
// election into a controller-runtime manager. The binary and the envtest
// suites build their managers through it, so tests exercise the same wiring
// that ships.
package operator

import (
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/FrancisWorld/tidekeeper/api/v1alpha1"
	"github.com/FrancisWorld/tidekeeper/internal/analysis"
	"github.com/FrancisWorld/tidekeeper/internal/controller"
	"github.com/FrancisWorld/tidekeeper/internal/metrics"
	"github.com/FrancisWorld/tidekeeper/internal/webhook"
)

// DefaultLeaderElectionID names the Lease the replicas compete for.
const DefaultLeaderElectionID = "tidekeeper.delivery.tidekeeper.dev"

// Options configures the manager.
type Options struct {
	MetricsAddr string
	ProbeAddr   string

	LeaderElect             bool
	LeaderElectionID        string
	LeaderElectionNamespace string

	EnableWebhooks bool
	WebhookHost    string
	WebhookPort    int
	WebhookCertDir string

	MaxConcurrentReconciles int

	// Provider answers metric queries. Defaults to a Prometheus client
	// restricted to AllowedProviderHosts.
	Provider             analysis.Provider
	AllowedProviderHosts []string

	// Clock defaults to the real clock.
	Clock clock.PassiveClock
	// Registry receives the operator metrics. Defaults to the
	// controller-runtime registry served on MetricsAddr.
	Registry prometheus.Registerer
	// SkipControllerNameValidation lets several managers live in one process
	// (tests only).
	SkipControllerNameValidation bool
}

// NewScheme returns a scheme with every type the operator touches.
func NewScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme, gwv1.Install} {
		if err := add(s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// NewManager builds a manager with the controller and, if enabled, the webhooks registered.
func NewManager(cfg *rest.Config, o Options) (ctrl.Manager, error) {
	scheme, err := NewScheme()
	if err != nil {
		return nil, fmt.Errorf("build scheme: %w", err)
	}
	if o.LeaderElectionID == "" {
		o.LeaderElectionID = DefaultLeaderElectionID
	}
	if o.MaxConcurrentReconciles < 1 {
		o.MaxConcurrentReconciles = 1
	}

	mgrOpts := ctrl.Options{
		Scheme:                        scheme,
		Metrics:                       metricsserver.Options{BindAddress: o.MetricsAddr},
		HealthProbeBindAddress:        o.ProbeAddr,
		LeaderElection:                o.LeaderElect,
		LeaderElectionID:              o.LeaderElectionID,
		LeaderElectionNamespace:       o.LeaderElectionNamespace,
		LeaderElectionReleaseOnCancel: true,
	}
	if o.SkipControllerNameValidation {
		mgrOpts.Controller = config.Controller{SkipNameValidation: ptr.To(true)}
	}
	if o.EnableWebhooks {
		mgrOpts.WebhookServer = ctrlwebhook.NewServer(ctrlwebhook.Options{
			Host: o.WebhookHost, Port: o.WebhookPort, CertDir: o.WebhookCertDir,
		})
	}
	mgr, err := ctrl.NewManager(cfg, mgrOpts)
	if err != nil {
		return nil, fmt.Errorf("create manager: %w", err)
	}

	reg := o.Registry
	if reg == nil {
		reg = ctrlmetrics.Registry
	}
	m := metrics.New(reg)

	provider := o.Provider
	if provider == nil {
		provider = &analysis.Prometheus{Client: analysis.NewHTTPClient(), AllowedHosts: o.AllowedProviderHosts}
	}
	clk := o.Clock
	if clk == nil {
		clk = clock.RealClock{}
	}

	r := &controller.ProgressiveRolloutReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("tidekeeper"),
		Clock:     clk,
		Evaluator: &analysis.Runner{Provider: provider, Observe: func(res v1alpha1.MetricResultStatus, d time.Duration) { m.ObserveQuery(string(res), d) }},
		Metrics:   m,
	}
	if err := r.SetupWithManager(mgr, o.MaxConcurrentReconciles); err != nil {
		return nil, fmt.Errorf("set up controller: %w", err)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return nil, err
	}
	readyz := healthz.Ping
	if o.EnableWebhooks {
		if err := webhook.SetupWithManager(mgr); err != nil {
			return nil, fmt.Errorf("set up webhooks: %w", err)
		}
		readyz = mgr.GetWebhookServer().StartedChecker()
	}
	if err := mgr.AddReadyzCheck("readyz", readyz); err != nil {
		return nil, err
	}
	return mgr, nil
}
