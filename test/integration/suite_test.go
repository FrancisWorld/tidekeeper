// Package integration runs the operator against a real kube-apiserver and
// etcd started by envtest. The suites are skipped when KUBEBUILDER_ASSETS is
// not set (see `make test`).
package integration

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/FrancisWorld/tidekeeper/internal/operator"
)

var (
	cfg      *rest.Config
	k8s      client.Client
	env      *envtest.Environment
	provider = &fakeProvider{}
	registry = prometheus.NewRegistry()
)

// fakeProvider answers metric queries from a table keyed by a substring of
// the rendered query, so every test controls only its own canary Service.
type fakeProvider struct {
	mu     sync.Mutex
	values map[string]float64
}

func (p *fakeProvider) set(querySubstring string, v float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.values == nil {
		p.values = map[string]float64{}
	}
	p.values[querySubstring] = v
}

func (p *fakeProvider) Query(_ context.Context, _, query string) (float64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for sub, v := range p.values {
		if strings.Contains(query, sub) {
			return v, nil
		}
	}
	return 0, nil
}

func gatewayCRD() (string, error) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").Output()
	if err != nil {
		return "", fmt.Errorf("locate gateway-api module: %w", err)
	}
	return filepath.Join(strings.TrimSpace(string(out)), "config", "crd", "standard", "gateway.networking.k8s.io_httproutes.yaml"), nil
}

func TestMain(m *testing.M) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Println("integration: KUBEBUILDER_ASSETS is not set, skipping (run `make test`)")
		os.Exit(0)
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	httpRoute, err := gatewayCRD()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	env = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases"), httpRoute},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{filepath.Join("..", "..", "config", "webhook")}},
	}
	cfg, err = env.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start envtest:", err)
		return 1
	}
	defer func() { _ = env.Stop() }()

	scheme, err := operator.NewScheme()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	k8s, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	if err := exemptLabelledNamespacesFromAdmission(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	wh := env.WebhookInstallOptions
	mgr, err := operator.NewManager(cfg, operator.Options{
		MetricsAddr: "0", ProbeAddr: "0",
		EnableWebhooks: true, WebhookHost: wh.LocalServingHost, WebhookPort: wh.LocalServingPort, WebhookCertDir: wh.LocalServingCertDir,
		MaxConcurrentReconciles: 4, Provider: provider, Registry: registry,
		SkipControllerNameValidation: true,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "build manager:", err)
		return 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()

	addr := net.JoinHostPort(wh.LocalServingHost, strconv.Itoa(wh.LocalServingPort))
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // local readiness probe
		if err != nil {
			return false, nil
		}
		_ = conn.Close()
		return true, nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "webhook server did not come up:", err)
		cancel()
		return 1
	}

	code := m.Run()
	cancel()
	if err := <-done; err != nil {
		fmt.Fprintln(os.Stderr, "manager stopped with error:", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func isNotFound(err error) bool { return apierrors.IsNotFound(err) }

// skipWebhookLabel marks namespaces whose objects bypass admission. Tests use
// it to simulate the cases the controller must survive on its own: the webhook
// disabled, or failurePolicy Ignore during an outage.
const skipWebhookLabel = "tidekeeper.test/skip-webhook"

func exemptLabelledNamespacesFromAdmission() error {
	ctx := context.Background()
	var list admissionv1.ValidatingWebhookConfigurationList
	if err := k8s.List(ctx, &list); err != nil {
		return err
	}
	for i := range list.Items {
		vwc := &list.Items[i]
		for j := range vwc.Webhooks {
			vwc.Webhooks[j].NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: skipWebhookLabel, Operator: metav1.LabelSelectorOpDoesNotExist},
			}}
		}
		if err := k8s.Update(ctx, vwc); err != nil {
			return err
		}
	}
	return nil
}
