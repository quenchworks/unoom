// Package agent runs on every node (DaemonSet): it joins the cgroup counters of each container with its
// pod from the API server and serves their memory state as Prometheus metrics (/metrics) and JSON (/report).
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"

	v1 "github.com/quenchworks/unoom/src/api/v1alpha1"
	"github.com/quenchworks/unoom/src/internal/cgroup"
	"github.com/quenchworks/unoom/src/internal/report"
	"github.com/quenchworks/unoom/src/internal/telemetry"
)

type Config struct {
	Node       string
	CgroupRoot string
	Listen     string
	Interval   time.Duration
	// OTLPEndpoint, when set, receives every sample over OTLP/HTTP (e.g. http://otel-collector:4318).
	OTLPEndpoint string
	Version      string
}

type agent struct {
	cfg   Config
	pods  corelisters.PodLister // watch cache of this node's pods: no API call per sample
	mu    sync.RWMutex
	last  report.Node
	start time.Time
}

// Run samples every Interval and serves until ctx ends.
func Run(ctx context.Context, cfg Config, kube kubernetes.Interface) error {
	if cfg.Node == "" {
		return fmt.Errorf("agent needs the node name")
	}
	f := informers.NewSharedInformerFactoryWithOptions(kube, 0, informers.WithTweakListOptions(func(o *metav1.ListOptions) {
		o.FieldSelector = "spec.nodeName=" + cfg.Node
	}))
	a := &agent{cfg: cfg, pods: f.Core().V1().Pods().Lister(), start: time.Now()}
	f.Start(ctx.Done())
	for typ, ok := range f.WaitForCacheSync(ctx.Done()) {
		if !ok {
			return fmt.Errorf("sync %v cache on %s", typ, cfg.Node)
		}
	}
	if err := a.sample(ctx); err != nil {
		slog.Warn("first sample failed", "err", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/report", a.serveReport)
	mux.HandleFunc("/metrics", a.serveMetrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	go func() {
		t := time.NewTicker(cfg.Interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := a.sample(ctx); err != nil {
					slog.Warn("sample failed", "err", err)
					continue
				}
				if cfg.OTLPEndpoint != "" {
					a.mu.RLock()
					pts := points(a.last)
					a.mu.RUnlock()
					if err := telemetry.OTLP(ctx, cfg.OTLPEndpoint, "unoom-agent", cfg.Version, a.start, pts); err != nil {
						slog.Warn("otlp push", "err", err)
					}
				}
			}
		}
	}()
	slog.Info("agent serving", "listen", cfg.Listen, "node", cfg.Node, "cgroupRoot", cfg.CgroupRoot)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func (a *agent) sample(ctx context.Context) error {
	pods, err := a.pods.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("pods on %s: %w", a.cfg.Node, err)
	}
	type meta struct {
		pod *corev1.Pod
		c   corev1.Container
		st  corev1.ContainerStatus
	}
	byID := map[string]meta{}
	for _, p := range pods {
		// init containers too: one that is OOM killed during start-up holds the whole pod in Init
		spec := map[string]corev1.Container{}
		for _, c := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
			spec[c.Name] = c
		}
		for _, st := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
			if _, id, ok := strings.Cut(st.ContainerID, "://"); ok {
				byID[id] = meta{p, spec[st.Name], st}
			}
		}
	}
	stats, err := cgroup.Scan(a.cfg.CgroupRoot)
	if err != nil {
		return fmt.Errorf("scan %s: %w", a.cfg.CgroupRoot, err)
	}
	r := report.Node{Node: a.cfg.Node, Time: time.Now().UTC()}
	container := func(id string, m meta) report.Container {
		c := report.Container{
			Namespace: m.pod.Namespace, Pod: m.pod.Name, PodUID: string(m.pod.UID),
			Container: m.c.Name, ContainerID: id,
			RequestBytes: m.c.Resources.Requests.Memory().Value(),
			LimitBytes:   m.c.Resources.Limits.Memory().Value(),
			Restarts:     m.st.RestartCount,
			Threshold:    m.pod.Annotations[v1.ThresholdAnnotation],
		}
		if t := m.st.LastTerminationState.Terminated; t != nil {
			c.LastTerminated = t.Reason
		}
		if t := m.st.State.Terminated; t != nil {
			c.LastTerminated = t.Reason // ended and not restarted yet: the newest ending
		}
		if ref := metav1.GetControllerOf(m.pod); ref != nil {
			c.OwnerKind, c.OwnerName = ref.Kind, ref.Name
		}
		return c
	}
	seen := map[string]bool{}
	for _, s := range stats {
		m, ok := byID[s.ContainerID]
		if !ok {
			continue // a sandbox (pause) container or a pod that just left
		}
		seen[s.ContainerID] = true
		c := container(s.ContainerID, m)
		c.WorkingSet, c.Usage, c.Peak = s.WorkingSet, s.Usage, s.Peak
		c.OOMKills, c.MaxEvents, c.HighEvents = s.OOMKills, s.MaxEvents, s.HighEvents
		c.PressureSomeUsec, c.PressureFullUsec = s.PressureSomeUsec, s.PressureFullUsec
		r.Containers = append(r.Containers, c)
	}
	// A container crash-looping on OOM kills has no cgroup between restarts, so the scan misses it; pod status
	// still carries its restarts and OOMKilled, which is the evidence that matters.
	for id, m := range byID {
		if !seen[id] {
			r.Containers = append(r.Containers, container(id, m))
		}
	}
	sort.Slice(r.Containers, func(i, j int) bool {
		x, y := r.Containers[i], r.Containers[j]
		return x.Namespace+"/"+x.Pod+"/"+x.Container < y.Namespace+"/"+y.Pod+"/"+y.Container
	})
	a.mu.Lock()
	a.last = r
	a.mu.Unlock()
	return nil
}

func (a *agent) serveReport(w http.ResponseWriter, _ *http.Request) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(a.last)
}

func (a *agent) serveMetrics(w http.ResponseWriter, _ *http.Request) {
	a.mu.RLock()
	pts := points(a.last)
	a.mu.RUnlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	telemetry.WriteProm(w, append(pts, telemetry.BuildInfo("agent", a.cfg.Version)))
}

// points is the one metric set behind /metrics and the OTLP push.
func points(r report.Node) []telemetry.Point {
	type metric struct {
		name, help string
		sum        bool
		val        func(report.Container) float64
	}
	ms := []metric{
		{"unoom_memory_working_set_bytes", "Usage less inactive file cache: what the kubelet evicts and the OOM killer ranks on.", false, func(c report.Container) float64 { return float64(c.WorkingSet) }},
		{"unoom_memory_usage_bytes", "Memory charged to the container, page cache included.", false, func(c report.Container) float64 { return float64(c.Usage) }},
		{"unoom_memory_peak_bytes", "High-water mark of usage since the container started; 0 when the kernel does not expose it.", false, func(c report.Container) float64 { return float64(c.Peak) }},
		{"unoom_memory_limit_bytes", "limits.memory from the pod spec; 0 when unset.", false, func(c report.Container) float64 { return float64(c.LimitBytes) }},
		{"unoom_memory_request_bytes", "requests.memory from the pod spec; 0 when unset.", false, func(c report.Container) float64 { return float64(c.RequestBytes) }},
		{"unoom_memory_oom_kills_total", "Processes the OOM killer ended in this container (memory.events oom_kill).", true, func(c report.Container) float64 { return float64(c.OOMKills) }},
		{"unoom_memory_limit_hits_total", "Times usage reached the limit and the kernel had to reclaim (memory.events max).", true, func(c report.Container) float64 { return float64(c.MaxEvents) }},
		{"unoom_memory_pressure_some_seconds_total", "Time at least one task in the container waited on memory (PSI some); 0 with PSI off.", true, func(c report.Container) float64 { return float64(c.PressureSomeUsec) / 1e6 }},
		{"unoom_memory_pressure_full_seconds_total", "Time every task in the container waited on memory (PSI full); 0 with PSI off.", true, func(c report.Container) float64 { return float64(c.PressureFullUsec) / 1e6 }},
		{"unoom_container_restarts", "Restart count from pod status.", false, func(c report.Container) float64 { return float64(c.Restarts) }},
	}
	var pts []telemetry.Point
	for _, m := range ms {
		for _, c := range r.Containers {
			pts = append(pts, telemetry.Point{Name: m.name, Help: m.help, Sum: m.sum, Value: m.val(c),
				Attrs: map[string]string{"node": r.Node, "namespace": c.Namespace, "pod": c.Pod, "container": c.Container}})
		}
	}
	return pts
}
