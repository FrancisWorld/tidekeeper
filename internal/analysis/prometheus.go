package analysis

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// maxResponseBytes bounds what a metrics endpoint can make the operator read.
const maxResponseBytes = 1 << 20

// Prometheus is a Provider for the Prometheus HTTP API (instant queries).
type Prometheus struct {
	// Client performs the requests. Its timeout is not relied upon; callers
	// bound each query through the context.
	Client *http.Client
	// AllowedHosts lists the host[:port] values a MetricTemplate may point at,
	// as glob patterns (path.Match syntax, for example
	// "*.monitoring.svc:9090"). The default is deny: an empty list allows no
	// host, because anyone who can create a MetricTemplate could otherwise make
	// the operator send GET requests to any address reachable from its pod.
	// The single entry "*" is the explicit opt-in to allow every host.
	AllowedHosts []string
}

type promResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

type promSample struct {
	Value [2]json.RawMessage `json:"value"`
}

// Query implements Provider.
func (p *Prometheus) Query(ctx context.Context, address, query string) (float64, error) {
	endpoint, err := p.endpoint(address)
	if err != nil {
		return 0, err
	}
	form := url.Values{"query": {query}}
	endpoint.RawQuery = form.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), http.NoBody)
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	client := p.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("query prometheus: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, fmt.Errorf("read response: %w", err)
	}
	if len(body) > maxResponseBytes {
		return 0, fmt.Errorf("response larger than %d bytes", maxResponseBytes)
	}

	var parsed promResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, fmt.Errorf("prometheus answered HTTP %d with a body that is not JSON: %w", resp.StatusCode, err)
	}
	if parsed.Status != "success" {
		return 0, fmt.Errorf("prometheus %s error: %s (HTTP %d)", parsed.ErrorType, parsed.Error, resp.StatusCode)
	}
	return singleValue(parsed)
}

func (p *Prometheus) endpoint(address string) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, fmt.Errorf("invalid prometheus address: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("prometheus address %q must be an http(s) URL with a host", address)
	}
	if !p.hostAllowed(u) {
		return nil, fmt.Errorf("prometheus host %q is not allowed: set the operator's --allowed-provider-hosts "+
			"to a pattern that matches it (or \"*\" to allow any host)", u.Host)
	}
	joined, err := url.JoinPath(address, "api/v1/query")
	if err != nil {
		return nil, fmt.Errorf("invalid prometheus address: %w", err)
	}
	return url.Parse(joined)
}

// hostAllowed matches the URL's host:port, or its bare host, against the
// allow-list patterns. Matching is case-insensitive.
func (p *Prometheus) hostAllowed(u *url.URL) bool {
	candidates := []string{strings.ToLower(u.Host), strings.ToLower(u.Hostname())}
	for _, pattern := range p.AllowedHosts {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		for _, c := range candidates {
			if ok, err := path.Match(pattern, c); err == nil && ok {
				return true
			}
		}
	}
	return false
}

func singleValue(r promResponse) (float64, error) {
	switch r.Data.ResultType {
	case "vector":
		var samples []promSample
		if err := json.Unmarshal(r.Data.Result, &samples); err != nil {
			return 0, fmt.Errorf("decode vector: %w", err)
		}
		switch len(samples) {
		case 0:
			return 0, ErrNoData
		case 1:
			return parseSampleValue(samples[0].Value[1])
		default:
			return 0, fmt.Errorf("query returned %d series, expected one: aggregate it with sum() or avg()", len(samples))
		}
	case "scalar":
		var pair [2]json.RawMessage
		if err := json.Unmarshal(r.Data.Result, &pair); err != nil {
			return 0, fmt.Errorf("decode scalar: %w", err)
		}
		return parseSampleValue(pair[1])
	default:
		return 0, fmt.Errorf("unsupported result type %q", r.Data.ResultType)
	}
}

func parseSampleValue(raw json.RawMessage) (float64, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, fmt.Errorf("sample value is not a string: %w", err)
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, fmt.Errorf("parse sample value %q: %w", s, err)
	}
	if math.IsNaN(v) {
		// 0/0 in PromQL: the ratio is undefined because nothing was counted.
		return 0, ErrNoData
	}
	return v, nil
}

// NewHTTPClient returns a client suitable for metric queries: bounded idle
// connections and no redirects, so a compromised endpoint cannot bounce the
// operator to another host.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			MaxIdleConns:        10,
			IdleConnTimeout:     60 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var _ Provider = (*Prometheus)(nil)
