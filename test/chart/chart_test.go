// Package chart renders the Helm chart and checks the result against the
// sources of truth it must agree with: generated RBAC, CRDs and webhook
// manifests. It needs the helm binary and is skipped without it.
package chart

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

const chartDir = "../../charts/tidekeeper"

func helmBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("HELM"); p != "" {
		return p
	}
	if p, err := filepath.Abs("../../bin/helm"); err == nil {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("helm"); err == nil {
		return p
	}
	t.Skip("helm binary not found (run `make tools`)")
	return ""
}

type object struct {
	Kind string
	Raw  []byte
}

func render(t *testing.T, set ...string) []object {
	t.Helper()
	args := []string{"template", "tidekeeper", chartDir, "--namespace", "delivery", "--kube-version", "1.34.0"}
	for _, s := range set {
		args = append(args, "--set", s)
	}
	cmd := exec.Command(helmBinary(t), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	var objs []object
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var raw map[string]any
		if err := dec.Decode(&raw); err != nil {
			break
		}
		if raw == nil {
			continue
		}
		b, _ := json.Marshal(raw)
		objs = append(objs, object{Kind: raw["kind"].(string), Raw: b})
	}
	return objs
}

func find(t *testing.T, objs []object, kind string, into any) {
	t.Helper()
	for _, o := range objs {
		if o.Kind == kind {
			if err := json.Unmarshal(o.Raw, into); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("rendered chart has no %s", kind)
}

func has(objs []object, kind string) bool {
	for _, o := range objs {
		if o.Kind == kind {
			return true
		}
	}
	return false
}

func TestClusterRoleMatchesGeneratedRBAC(t *testing.T) {
	var got rbacv1.ClusterRole
	find(t, render(t), "ClusterRole", &got)

	raw, err := os.ReadFile("../../config/rbac/role.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var want rbacv1.ClusterRole
	if err := sigsyaml.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(got.Rules, want.Rules) {
		t.Fatalf("chart ClusterRole rules drifted from config/rbac/role.yaml (run `make generate` and update the chart)\nchart: %+v\ngenerated: %+v", got.Rules, want.Rules)
	}
	for _, r := range got.Rules {
		if slices.Contains(r.Verbs, "*") || slices.Contains(r.Resources, "*") || slices.Contains(r.Verbs, "delete") {
			t.Errorf("rule is broader than least privilege: %+v", r)
		}
	}
}

func TestChartCRDsMatchGeneratedCRDs(t *testing.T) {
	entries, err := os.ReadDir("../../config/crd/bases")
	if err != nil || len(entries) == 0 {
		t.Fatalf("no generated CRDs: %v", err)
	}
	for _, e := range entries {
		want, _ := os.ReadFile(filepath.Join("../../config/crd/bases", e.Name()))
		got, err := os.ReadFile(filepath.Join(chartDir, "crds", e.Name()))
		if err != nil {
			t.Fatalf("chart is missing %s: %v", e.Name(), err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("charts/tidekeeper/crds/%s differs from config/crd/bases (run `make generate`)", e.Name())
		}
	}
}

func TestWebhookConfigurationAndCertificate(t *testing.T) {
	objs := render(t)

	var secret corev1.Secret
	find(t, objs, "Secret", &secret)
	var vwc admissionv1.ValidatingWebhookConfiguration
	find(t, objs, "ValidatingWebhookConfiguration", &vwc)

	// Paths must match what the controller-gen markers generated.
	raw, err := os.ReadFile("../../config/webhook/manifests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var generated admissionv1.ValidatingWebhookConfiguration
	if err := sigsyaml.Unmarshal(raw, &generated); err != nil {
		t.Fatal(err)
	}
	wantPaths := map[string]string{}
	for _, w := range generated.Webhooks {
		wantPaths[w.Name] = *w.ClientConfig.Service.Path
	}
	if len(vwc.Webhooks) != len(wantPaths) {
		t.Fatalf("chart has %d webhooks, generated manifests %d", len(vwc.Webhooks), len(wantPaths))
	}
	for _, w := range vwc.Webhooks {
		if got := *w.ClientConfig.Service.Path; got != wantPaths[w.Name] {
			t.Errorf("webhook %s path = %q, want %q", w.Name, got, wantPaths[w.Name])
		}
		if string(w.ClientConfig.CABundle) != string(secret.Data["ca.crt"]) {
			t.Errorf("webhook %s caBundle does not match the CA in the serving Secret", w.Name)
		}
		if w.ClientConfig.Service.Namespace != "delivery" {
			t.Errorf("webhook %s points at namespace %q", w.Name, w.ClientConfig.Service.Namespace)
		}
	}

	// The serving certificate must validate for the service DNS name.
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(secret.Data["ca.crt"]) {
		t.Fatal("ca.crt is not PEM")
	}
	block, _ := pem.Decode(secret.Data["tls.crt"])
	if block == nil {
		t.Fatal("tls.crt is not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	dns := vwc.Webhooks[0].ClientConfig.Service.Name + ".delivery.svc"
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: dns}); err != nil {
		t.Fatalf("serving certificate does not verify for %s: %v", dns, err)
	}
}

func TestCertManagerMode(t *testing.T) {
	objs := render(t, "webhook.certManager.enabled=true")
	if has(objs, "Secret") {
		t.Error("cert-manager mode must not render a Secret with generated keys")
	}
	if !has(objs, "Certificate") || !has(objs, "Issuer") {
		t.Error("cert-manager mode must render an Issuer and a Certificate")
	}
	var vwc admissionv1.ValidatingWebhookConfiguration
	find(t, objs, "ValidatingWebhookConfiguration", &vwc)
	if !strings.Contains(vwc.Annotations["cert-manager.io/inject-ca-from"], "delivery/") {
		t.Errorf("annotations = %v", vwc.Annotations)
	}
	for _, w := range vwc.Webhooks {
		if len(w.ClientConfig.CABundle) != 0 {
			t.Error("caBundle must be left to cert-manager")
		}
	}

	objs = render(t, "webhook.certManager.enabled=true", "webhook.certManager.issuerRef.name=corp-ca", "webhook.certManager.issuerRef.kind=ClusterIssuer")
	if has(objs, "Issuer") {
		t.Error("an explicit issuerRef must suppress the self-signed Issuer")
	}
}

func TestWebhookCanBeDisabled(t *testing.T) {
	objs := render(t, "webhook.enabled=false")
	for _, kind := range []string{"ValidatingWebhookConfiguration", "Secret", "Certificate"} {
		if has(objs, kind) {
			t.Errorf("%s rendered with the webhook disabled", kind)
		}
	}
	var d appsv1.Deployment
	find(t, objs, "Deployment", &d)
	if len(d.Spec.Template.Spec.Volumes) != 0 {
		t.Error("webhook volume still mounted")
	}
	if !slices.Contains(d.Spec.Template.Spec.Containers[0].Args, "--enable-webhooks=false") {
		t.Errorf("args = %v", d.Spec.Template.Spec.Containers[0].Args)
	}
}

func TestDeploymentIsHardened(t *testing.T) {
	var d appsv1.Deployment
	find(t, render(t, "manager.allowedProviderHosts={prometheus.monitoring:9090,prom.example.test}"), "Deployment", &d)
	pod := d.Spec.Template.Spec
	c := pod.Containers[0]

	if pod.SecurityContext == nil || !*pod.SecurityContext.RunAsNonRoot {
		t.Error("pod must run as non-root")
	}
	sc := c.SecurityContext
	if sc == nil || *sc.AllowPrivilegeEscalation || !*sc.ReadOnlyRootFilesystem ||
		len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("container security context = %+v", sc)
	}
	for _, want := range []string{"--leader-elect=true", "--allowed-provider-hosts=prometheus.monitoring:9090,prom.example.test", "--webhook-cert-dir=/etc/tidekeeper/webhook-certs"} {
		if !slices.Contains(c.Args, want) {
			t.Errorf("args %v missing %s", c.Args, want)
		}
	}
	if c.LivenessProbe == nil || c.ReadinessProbe == nil {
		t.Error("probes missing")
	}
}

func TestProviderHostsDefaultToInClusterPrometheusNotAnyHost(t *testing.T) {
	var d appsv1.Deployment
	find(t, render(t), "Deployment", &d)
	args := d.Spec.Template.Spec.Containers[0].Args
	if !slices.Contains(args, "--allowed-provider-hosts=*.monitoring.svc,*.monitoring.svc.cluster.local") {
		t.Errorf("default args = %v", args)
	}
	for _, a := range args {
		if a == "--allowed-provider-hosts=*" {
			t.Error("the chart must not default to allowing every host")
		}
	}

	// An empty list is rendered as no flag, which the binary treats as deny-all.
	find(t, render(t, "manager.allowedProviderHosts=null"), "Deployment", &d)
	for _, a := range d.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(a, "--allowed-provider-hosts") {
			t.Errorf("unexpected flag %q for an empty list", a)
		}
	}
}

func TestNetworkPolicyIsOptInAndRestrictsEgress(t *testing.T) {
	if has(render(t), "NetworkPolicy") {
		t.Fatal("NetworkPolicy must be opt-in")
	}
	var np networkingv1.NetworkPolicy
	find(t, render(t, "networkPolicy.enabled=true"), "NetworkPolicy", &np)

	if len(np.Spec.PolicyTypes) != 2 {
		t.Fatalf("policyTypes = %v", np.Spec.PolicyTypes)
	}
	var ports []int32
	for _, rule := range np.Spec.Egress {
		for _, p := range rule.Ports {
			ports = append(ports, p.Port.IntVal)
		}
	}
	for _, want := range []int32{53, 443, 6443, 9090} {
		if !slices.Contains(ports, want) {
			t.Errorf("egress ports %v missing %d", ports, want)
		}
	}
	for _, rule := range np.Spec.Egress {
		if len(rule.To) == 0 && !slices.ContainsFunc(rule.Ports, func(p networkingv1.NetworkPolicyPort) bool {
			return p.Port.IntVal == 443 || p.Port.IntVal == 6443
		}) {
			t.Errorf("an egress rule without peers is only acceptable for the API server: %+v", rule)
		}
	}

	var withoutWebhook networkingv1.NetworkPolicy
	find(t, render(t, "networkPolicy.enabled=true", "webhook.enabled=false"), "NetworkPolicy", &withoutWebhook)
	if len(withoutWebhook.Spec.Ingress) >= len(np.Spec.Ingress) {
		t.Error("the webhook ingress rule must disappear with the webhook")
	}
}

func TestOptionalObjects(t *testing.T) {
	base := render(t)
	if has(base, "ServiceMonitor") || has(base, "ConfigMap") {
		t.Error("ServiceMonitor and dashboard must be opt-in")
	}
	objs := render(t, "metrics.serviceMonitor.enabled=true", "dashboards.enabled=true")
	if !has(objs, "ServiceMonitor") {
		t.Error("ServiceMonitor not rendered")
	}
	var cm corev1.ConfigMap
	find(t, objs, "ConfigMap", &cm)
	var dash map[string]any
	if err := json.Unmarshal([]byte(cm.Data["tidekeeper-overview.json"]), &dash); err != nil {
		t.Fatalf("dashboard ConfigMap does not hold valid JSON: %v", err)
	}
	if cm.Labels["grafana_dashboard"] != "1" {
		t.Errorf("labels = %v", cm.Labels)
	}
}
