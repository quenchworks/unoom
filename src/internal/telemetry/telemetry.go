// Package telemetry pushes metrics to an OpenTelemetry collector (OTLP/HTTP, JSON encoding) and alerts to
// Alertmanager (API v2). Both are plain HTTP POSTs, so neither needs an SDK.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Point is one metric sample. Sum points are cumulative monotonic counters; the rest are gauges.
type Point struct {
	Name  string
	Help  string
	Sum   bool
	Value float64
	Attrs map[string]string
}

var client = &http.Client{Timeout: 10 * time.Second}

// OTLP posts points to <endpoint>/v1/metrics, e.g. http://otel-collector:4318.
func OTLP(ctx context.Context, endpoint, service, version string, start time.Time, pts []Point) error {
	type kv struct {
		Key   string         `json:"key"`
		Value map[string]any `json:"value"`
	}
	attrs := func(m map[string]string) []kv {
		out := make([]kv, 0, len(m))
		for k, v := range m {
			out = append(out, kv{k, map[string]any{"stringValue": v}})
		}
		return out
	}
	now := strconv.FormatInt(time.Now().UnixNano(), 10)
	st := strconv.FormatInt(start.UnixNano(), 10)
	byName := map[string]map[string]any{}
	var order []string
	for _, p := range pts {
		m, ok := byName[p.Name]
		if !ok {
			m = map[string]any{"name": p.Name, "description": p.Help}
			if p.Sum {
				m["sum"] = map[string]any{"aggregationTemporality": 2, "isMonotonic": true, "dataPoints": []any{}}
			} else {
				m["gauge"] = map[string]any{"dataPoints": []any{}}
			}
			byName[p.Name] = m
			order = append(order, p.Name)
		}
		dp := map[string]any{"attributes": attrs(p.Attrs), "timeUnixNano": now, "asDouble": p.Value}
		kind := "gauge"
		if p.Sum {
			kind = "sum"
			dp["startTimeUnixNano"] = st
		}
		body := m[kind].(map[string]any)
		body["dataPoints"] = append(body["dataPoints"].([]any), dp)
	}
	metrics := make([]any, 0, len(order))
	for _, n := range order {
		metrics = append(metrics, byName[n])
	}
	payload := map[string]any{"resourceMetrics": []any{map[string]any{
		"resource": map[string]any{"attributes": attrs(map[string]string{"service.name": service, "service.version": version})},
		"scopeMetrics": []any{map[string]any{
			"scope":   map[string]any{"name": "github.com/quenchworks/unoom", "version": version},
			"metrics": metrics,
		}},
	}}}
	return post(ctx, strings.TrimRight(endpoint, "/")+"/v1/metrics", payload)
}

type Alert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations,omitempty"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
}

// Alertmanager posts alerts to <url>/api/v2/alerts. An alert that stops being sent resolves at its EndsAt.
func Alertmanager(ctx context.Context, url string, alerts []Alert) error {
	if len(alerts) == 0 {
		return nil
	}
	return post(ctx, strings.TrimRight(url, "/")+"/api/v2/alerts", alerts)
}

func post(ctx context.Context, url string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("POST %s: HTTP %d", url, resp.StatusCode)
	}
	return nil
}

// WriteProm renders points in the Prometheus text format, one HELP/TYPE block per metric name.
// BuildInfo is a constant 1 that tells a scrape the server is up even when it has nothing else to report.
func BuildInfo(component, version string) Point {
	return Point{Name: "unoom_build_info", Help: "Always 1; labels carry the component and version.", Value: 1,
		Attrs: map[string]string{"component": component, "version": version}}
}

func WriteProm(w io.Writer, pts []Point) {
	seen := map[string]bool{}
	for i, p := range pts {
		if seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		typ := "gauge"
		if p.Sum {
			typ = "counter"
		}
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", p.Name, p.Help, p.Name, typ)
		for _, q := range pts[i:] {
			if q.Name != p.Name {
				continue
			}
			keys := make([]string, 0, len(q.Attrs))
			for k := range q.Attrs {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			lbl := make([]string, len(keys))
			for j, k := range keys {
				lbl[j] = fmt.Sprintf("%s=%q", k, q.Attrs[k])
			}
			fmt.Fprintf(w, "%s{%s} %g\n", q.Name, strings.Join(lbl, ","), q.Value)
		}
	}
}
