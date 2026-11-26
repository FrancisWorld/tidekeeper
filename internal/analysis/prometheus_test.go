package analysis

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var anyHost = []string{"*"}

func promServer(t *testing.T, status int, body string, check func(*http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPrometheusQuery(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		want    float64
		wantErr string
		noData  bool
	}{
		{name: "vector with one sample", status: 200,
			body: `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.0125"]}]}}`,
			want: 0.0125},
		{name: "scalar", status: 200,
			body: `{"status":"success","data":{"resultType":"scalar","result":[1700000000,"42"]}}`, want: 42},
		{name: "empty vector is no data", status: 200,
			body:   `{"status":"success","data":{"resultType":"vector","result":[]}}`,
			noData: true},
		{name: "NaN is no data", status: 200,
			body:   `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"NaN"]}]}}`,
			noData: true},
		{name: "several series are rejected", status: 200,
			body:    `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]},{"metric":{},"value":[1,"2"]}]}}`,
			wantErr: "2 series"},
		{name: "matrix is unsupported", status: 200,
			body:    `{"status":"success","data":{"resultType":"matrix","result":[]}}`,
			wantErr: "unsupported result type"},
		{name: "prometheus error", status: 400,
			body:    `{"status":"error","errorType":"bad_data","error":"parse error"}`,
			wantErr: "bad_data error: parse error"},
		{name: "not JSON", status: 502, body: `<html>bad gateway</html>`, wantErr: "HTTP 502"},
		{name: "garbage sample value", status: 200,
			body:    `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"abc"]}]}}`,
			wantErr: "parse sample value"},
		{name: "numeric (non string) sample value", status: 200,
			body:    `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,5]}]}}`,
			wantErr: "not a string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := promServer(t, tc.status, tc.body, nil)
			got, err := (&Prometheus{Client: srv.Client(), AllowedHosts: anyHost}).Query(context.Background(), srv.URL, "up")
			switch {
			case tc.noData:
				if !errors.Is(err, ErrNoData) {
					t.Fatalf("err = %v, want ErrNoData", err)
				}
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
			default:
				if err != nil || got != tc.want {
					t.Fatalf("got %v, %v; want %v", got, err, tc.want)
				}
			}
		})
	}
}

func TestPrometheusSendsTheQueryToTheRightPath(t *testing.T) {
	var gotPath, gotQuery string
	srv := promServer(t, 200, `{"status":"success","data":{"resultType":"scalar","result":[1,"1"]}}`, func(r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.Query().Get("query")
	})
	const q = `sum(rate(http_requests_total{service="a b",code=~"5.."}[1m]))`
	if _, err := (&Prometheus{AllowedHosts: anyHost}).Query(context.Background(), srv.URL+"/prefix/", q); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/prefix/api/v1/query" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != q {
		t.Errorf("query = %q, want %q (must survive URL encoding)", gotQuery, q)
	}
}

func TestPrometheusAddressValidation(t *testing.T) {
	srv := promServer(t, 200, `{"status":"success","data":{"resultType":"scalar","result":[1,"1"]}}`, nil)
	u, _ := url.Parse(srv.URL)

	tests := []struct {
		name    string
		p       *Prometheus
		addr    string
		wantErr string
	}{
		{"file scheme", &Prometheus{AllowedHosts: anyHost}, "file:///etc/passwd", "http(s) URL"},
		{"missing host", &Prometheus{AllowedHosts: anyHost}, "http://", "http(s) URL"},
		{"not a URL", &Prometheus{AllowedHosts: anyHost}, "://x", "invalid prometheus address"},
		{"empty allow-list denies everything", &Prometheus{}, srv.URL, "not allowed"},
		{"nil allow-list denies the metadata endpoint", &Prometheus{}, "http://169.254.169.254/latest", "not allowed"},
		{"host outside the allow-list", &Prometheus{AllowedHosts: []string{"prometheus.monitoring.svc:9090"}}, srv.URL, "not allowed"},
		{"exact host:port", &Prometheus{AllowedHosts: []string{u.Host}}, srv.URL, ""},
		{"bare host entry matches any port", &Prometheus{AllowedHosts: []string{u.Hostname()}}, srv.URL, ""},
		{"wildcard opt-in", &Prometheus{AllowedHosts: anyHost}, srv.URL, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.p.Query(context.Background(), tc.addr, "up")
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestHostPatterns(t *testing.T) {
	p := &Prometheus{AllowedHosts: []string{
		"*.monitoring.svc", "*.monitoring.svc:9090", "prometheus.example.test:*", " Mixed.Case.test ",
	}}
	tests := []struct {
		addr string
		want bool
	}{
		{"http://prometheus-operated.monitoring.svc:9090", true},
		{"http://prometheus-operated.monitoring.svc", true},
		{"http://prometheus-operated.monitoring.svc:9091", true}, // bare-host pattern matches any port
		{"http://prometheus-operated.other.svc:9090", false},
		{"http://evil.com/.monitoring.svc", false},
		{"http://monitoring.svc.evil.com", false},
		{"https://prometheus.example.test:8443", true},
		{"https://prometheus.example.test", false}, // the pattern requires a port
		{"http://mixed.case.test", true},
		{"http://169.254.169.254", false},
		{"http://user@prometheus.monitoring.svc@evil.com", false},
	}
	for _, tc := range tests {
		u, err := url.Parse(tc.addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.hostAllowed(u); got != tc.want {
			t.Errorf("hostAllowed(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestPrometheusRejectsOversizedResponses(t *testing.T) {
	srv := promServer(t, 200, strings.Repeat("x", maxResponseBytes+10), nil)
	_, err := (&Prometheus{AllowedHosts: anyHost}).Query(context.Background(), srv.URL, "up")
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("err = %v", err)
	}
}

func TestPrometheusHonoursContextCancellation(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := (&Prometheus{AllowedHosts: anyHost}).Query(ctx, srv.URL, "up")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("query did not stop at the deadline")
	}
}

func TestHTTPClientDoesNotFollowRedirects(t *testing.T) {
	target := promServer(t, 200, `{"status":"success","data":{"resultType":"scalar","result":[1,"1"]}}`, nil)
	redirector := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	t.Cleanup(redirector.Close)

	_, err := (&Prometheus{Client: NewHTTPClient(), AllowedHosts: anyHost}).Query(context.Background(), redirector.URL, "up")
	if err == nil {
		t.Fatal("expected the redirect to be refused")
	}
}
