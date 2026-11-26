// Command tidekeeper runs the progressive delivery operator.
package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"go.uber.org/zap/zapcore"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/FrancisWorld/tidekeeper/internal/operator"
)

// version is stamped at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var (
		opts         operator.Options
		allowedHosts string
		showVersion  bool
	)
	flag.StringVar(&opts.MetricsAddr, "metrics-bind-address", ":8080", "Address the Prometheus metrics endpoint binds to; 0 disables it.")
	flag.StringVar(&opts.ProbeAddr, "health-probe-bind-address", ":8081", "Address the /healthz and /readyz endpoints bind to.")
	flag.BoolVar(&opts.LeaderElect, "leader-elect", false, "Elect a leader among replicas; required when running more than one.")
	flag.StringVar(&opts.LeaderElectionID, "leader-election-id", operator.DefaultLeaderElectionID, "Name of the Lease used for leader election.")
	flag.StringVar(&opts.LeaderElectionNamespace, "leader-election-namespace", "", "Namespace of the Lease; defaults to the pod's namespace when running in a cluster.")
	flag.BoolVar(&opts.EnableWebhooks, "enable-webhooks", true, "Serve the validating admission webhooks.")
	flag.IntVar(&opts.WebhookPort, "webhook-port", 9443, "Port of the webhook server.")
	flag.StringVar(&opts.WebhookCertDir, "webhook-cert-dir", "/tmp/k8s-webhook-server/serving-certs", "Directory holding tls.crt and tls.key for the webhook server.")
	flag.IntVar(&opts.MaxConcurrentReconciles, "max-concurrent-reconciles", 4, "Rollouts reconciled in parallel; one rollout is never reconciled twice at once.")
	flag.StringVar(&allowedHosts, "allowed-provider-hosts", "", "Comma-separated glob patterns of the host[:port] values MetricTemplates may query, for example *.monitoring.svc:9090. Empty denies every host; * allows any host.")
	flag.BoolVar(&showVersion, "version", false, "Print the version and exit.")

	zapOpts := zap.Options{TimeEncoder: zapcore.ISO8601TimeEncoder}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	if showVersion {
		fmt.Println(version)
		return
	}
	if allowedHosts != "" {
		for _, h := range strings.Split(allowedHosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				opts.AllowedProviderHosts = append(opts.AllowedProviderHosts, h)
			}
		}
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	setupLog := ctrl.Log.WithName("setup")
	switch {
	case len(opts.AllowedProviderHosts) == 0:
		setupLog.Info("no metric provider host is allowed: every analysis query will fail until --allowed-provider-hosts is set")
	case slices.Contains(opts.AllowedProviderHosts, "*"):
		setupLog.Info("WARNING: --allowed-provider-hosts=* lets any MetricTemplate make the operator query any reachable address")
	}

	mgr, err := operator.NewManager(ctrl.GetConfigOrDie(), opts)
	if err != nil {
		setupLog.Error(err, "unable to create the manager")
		os.Exit(1)
	}

	setupLog.Info("starting manager", "version", version, "leaderElection", opts.LeaderElect, "webhooks", opts.EnableWebhooks)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "manager exited with an error")
		os.Exit(1)
	}
	setupLog.Info("manager stopped")
}
