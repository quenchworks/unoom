package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWriteProm(t *testing.T) {
	var b strings.Builder
	WriteProm(&b, []Point{
		{Name: "x_total", Help: "x.", Sum: true, Value: 3, Attrs: map[string]string{"pod": "p", "container": "c"}},
		{Name: "x_total", Help: "x.", Sum: true, Value: 4, Attrs: map[string]string{"pod": "q", "container": "c"}},
		{Name: "y", Help: "y.", Value: 0.5},
	})
	want := "# HELP x_total x.\n# TYPE x_total counter\nx_total{container=\"c\",pod=\"p\"} 3\nx_total{container=\"c\",pod=\"q\"} 4\n# HELP y y.\n# TYPE y gauge\ny{} 0.5\n"
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestPushes(t *testing.T) {
	got := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got[r.URL.Path] = b
	}))
	defer srv.Close()
	ctx := context.Background()
	if err := OTLP(ctx, srv.URL+"/", "svc", "1.0", time.Now(), []Point{{Name: "a_total", Sum: true, Value: 1}, {Name: "b", Value: 2}}); err != nil {
		t.Fatal(err)
	}
	var m struct {
		ResourceMetrics []struct {
			ScopeMetrics []struct {
				Metrics []map[string]any `json:"metrics"`
			} `json:"scopeMetrics"`
		} `json:"resourceMetrics"`
	}
	if err := json.Unmarshal(got["/v1/metrics"], &m); err != nil {
		t.Fatal(err)
	}
	ms := m.ResourceMetrics[0].ScopeMetrics[0].Metrics
	if len(ms) != 2 || ms[0]["sum"] == nil || ms[1]["gauge"] == nil {
		t.Fatalf("OTLP payload: %s", got["/v1/metrics"])
	}
	if err := Alertmanager(ctx, srv.URL, []Alert{{Labels: map[string]string{"alertname": "A"}}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got["/api/v2/alerts"]), `"alertname":"A"`) {
		t.Fatalf("alert payload: %s", got["/api/v2/alerts"])
	}
}

func TestBuildInfo(t *testing.T) {
	var b strings.Builder
	WriteProm(&b, []Point{BuildInfo("operator", "1.9.0")})
	if want := `unoom_build_info{component="operator",version="1.9.0"} 1`; !strings.Contains(b.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, b.String())
	}
}
