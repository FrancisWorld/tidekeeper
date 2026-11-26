// Package analysis turns MetricTemplates into pass/fail measurements.
package analysis

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"text/template"
)

// ErrNoData is returned by a Provider when the query matched nothing, for
// example because the canary has not received traffic yet.
var ErrNoData = errors.New("query returned no data")

// Provider evaluates one instant query against a metrics backend and returns
// a single number. It is the seam that lets tests and alternative backends
// replace Prometheus.
type Provider interface {
	Query(ctx context.Context, address, query string) (float64, error)
}

// Vars are the values a query template can reference.
type Vars struct {
	Namespace string
	Rollout   string
	Stable    string
	Canary    string
	Revision  string
}

func parseQuery(text string) (*template.Template, error) {
	return template.New("query").Option("missingkey=error").Parse(text)
}

// RenderQuery expands the query template. Only the fields of Vars exist;
// anything else is an error, so a typo cannot silently produce an empty
// selector that matches every series.
func RenderQuery(text string, v Vars) (string, error) {
	t, err := parseQuery(text)
	if err != nil {
		return "", fmt.Errorf("parse query template: %w", err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, v); err != nil {
		return "", fmt.Errorf("render query template: %w", err)
	}
	return buf.String(), nil
}

// ValidateQuery checks that the template parses and only references known
// variables, without needing real values.
func ValidateQuery(text string) error {
	_, err := RenderQuery(text, Vars{
		Namespace: "ns", Rollout: "rollout", Stable: "stable", Canary: "canary", Revision: "rev",
	})
	return err
}
