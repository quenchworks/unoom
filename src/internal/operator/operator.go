// Package operator collects every agent's report, turns it into OOM kills and peak memory over a sliding window
// per workload, keeps one MemoryReport per workload, and raises limits.memory on workloads that opt in with the
// raise-memory-limit annotation. It never removes a memory limit.
package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	v1 "github.com/quenchworks/unoom/src/api/v1alpha1"
	"github.com/quenchworks/unoom/src/internal/report"
	"github.com/quenchworks/unoom/src/internal/telemetry"
)

var namespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

var workloadGVR = map[string]schema.GroupVersionResource{
	"Deployment":  {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet": {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"DaemonSet":   {Group: "apps", Version: "v1", Resource: "daemonsets"},
	"Job":         {Group: "batch", Version: "v1", Resource: "jobs"},
	"Pod":         {Group: "", Version: "v1", Resource: "pods"},
}

var vpaGVR = schema.GroupVersionResource{Group: "autoscaling.k8s.io", Version: "v1", Resource: "verticalpodautoscalers"}

type Config struct {
	AgentNamespace string
	AgentSelector  string
	AgentPort      int
	Listen         string
	Interval       time.Duration
	Window         time.Duration
	// Threshold is the share of limits.memory, 0..1, at or above which a container's peak working set counts
	// as living at its limit.
	Threshold float64
	// RaiseFactor multiplies limits.memory on opted-in workloads, once per judgement that finds them hurting.
	// The new limit also covers the peak working set with Headroom to spare, whichever is larger.
	RaiseFactor float64
	Headroom    float64
	// OTLPEndpoint, when set, receives the per-workload metrics over OTLP/HTTP (http://otel-collector:4318).
	OTLPEndpoint string
	// AlertmanagerURL, when set, receives an alert per hurting container (http://alertmanager:9093).
	AlertmanagerURL string
	// Namespaces limits the operator to these namespaces; empty means all. ExcludeNamespaces wins over it.
	Namespaces        []string
	ExcludeNamespaces []string
	// NamespaceSelector, a label selector, further limits the operator to namespaces whose labels match it.
	NamespaceSelector string
	Version           string
	// LeaderElect makes replicas share one Lease (LeaseNamespace/LeaseName); only the holder reconciles. Identity
	// names this replica in the Lease, normally the pod name.
	LeaderElect    bool
	LeaseNamespace string
	LeaseName      string
	Identity       string
}

type workloadKey struct{ Namespace, Kind, Name string }

// sample is one container's change since the agent's previous report: kills and reclaim events counted, and the
// working set and PSI read at that moment.
type sample struct {
	at             time.Time
	limit          int64 // the pod's own limit, which during a rollout is not every pod's
	kills, hits    uint64
	workingSet     uint64
	someUs, fullUs uint64
	seconds        float64
}

type series struct {
	request, limit int64
	pods           map[string]bool
	samples        []sample
}

type operator struct {
	cfg  Config
	kube kubernetes.Interface
	dyn  dynamic.Interface
	http *http.Client

	prev    map[string]report.Container // podUID/container -> last sample
	prevAt  map[string]time.Time
	windows map[workloadKey]map[string]*series // container name -> series
	rsOwner map[string]string                  // namespace/replicaset -> deployment ("" for a bare ReplicaSet)

	start time.Time
	hurt  map[workloadKey]bool // last judgement, so Events fire on change and not every interval

	mu      sync.RWMutex
	metrics []telemetry.Point

	selected     map[string]bool
	nsOptIn      map[string]map[string]string
	podThreshold map[workloadKey]string
	// raisedWk holds the workloads whose limits the operator raised, the only ones restore has to check.
	raisedWk map[workloadKey]bool
}

// Run serves /metrics and /healthz and reconciles every Interval until ctx ends. With LeaderElect it reconciles
// only while it holds the Lease; a replica that loses it returns an error so the pod restarts with an empty
// window instead of acting on numbers another replica has moved past.
func Run(ctx context.Context, cfg Config, kube kubernetes.Interface, dyn dynamic.Interface) error {
	if cfg.NamespaceSelector != "" {
		if _, err := labels.Parse(cfg.NamespaceSelector); err != nil {
			return fmt.Errorf("--namespace-selector: %w", err)
		}
	}
	o := &operator{
		cfg: cfg, kube: kube, dyn: dyn, http: &http.Client{Timeout: 5 * time.Second},
		prev: map[string]report.Container{}, prevAt: map[string]time.Time{},
		windows: map[workloadKey]map[string]*series{}, rsOwner: map[string]string{}, start: time.Now(), hurt: map[workloadKey]bool{}, raisedWk: map[workloadKey]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", o.serveMetrics)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	srv := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("metrics server", "err", err)
		}
	}()
	defer srv.Close()
	slog.Info("operator running", "agents", cfg.AgentNamespace+"/"+cfg.AgentSelector, "window", cfg.Window, "threshold", cfg.Threshold, "leaderElect", cfg.LeaderElect)
	if !cfg.LeaderElect {
		o.loop(ctx)
		return nil
	}
	var lost bool
	le, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: cfg.LeaseNamespace, Name: cfg.LeaseName},
			Client:     kube.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: cfg.Identity},
		},
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				slog.Info("leading", "lease", cfg.LeaseNamespace+"/"+cfg.LeaseName, "identity", cfg.Identity)
				o.loop(ctx)
			},
			OnStoppedLeading: func() { lost = ctx.Err() == nil },
		},
	})
	if err != nil {
		return fmt.Errorf("leader election: %w", err)
	}
	le.Run(ctx)
	if lost {
		return errors.New("lost the leader lease")
	}
	return nil
}
func (o *operator) loop(ctx context.Context) {
	if err := o.seed(ctx); err != nil {
		slog.Warn("seed window from MemoryReports", "err", err)
	}
	t := time.NewTicker(o.cfg.Interval)
	defer t.Stop()
	for {
		if err := o.reconcile(ctx); err != nil {
			slog.Warn("reconcile", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// seed starts each workload's window from its MemoryReport, so a restart or a new leader judges on the history
// the last one saw instead of waiting a whole window. Reports older than the window are skipped, and so are
// reports whose last action is inside it: their numbers predate the change.
func (o *operator) seed(ctx context.Context) error {
	if err := o.selectNamespaces(ctx); err != nil {
		return err
	}
	list, err := o.dyn.Resource(v1.MemoryReportResource).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	now := time.Now()
	var seeded int
	for _, item := range list.Items {
		var st v1.MemoryReportStatus
		raw, _, _ := unstructured.NestedMap(item.Object, "status")
		b, _ := json.Marshal(raw)
		if json.Unmarshal(b, &st) != nil || !o.watched(item.GetNamespace()) {
			continue
		}
		at, err := time.Parse(time.RFC3339, st.Updated)
		if err != nil || now.Sub(at) >= o.cfg.Window {
			continue
		}
		if st.LastAction != nil {
			if acted, err := time.Parse(time.RFC3339, st.LastAction.Time); err == nil && now.Sub(acted) < o.cfg.Window {
				continue
			}
		}
		wk := workloadKey{item.GetNamespace(), st.Workload.Kind, st.Workload.Name}
		if o.windows[wk] != nil {
			continue
		}
		for _, c := range st.Containers {
			// ponytail: one sample per container ages out whole at updated+window, not sample by sample.
			secs := o.cfg.Window.Seconds() * float64(max(c.Pods, 1))
			o.add(wk, report.Container{Container: c.Name, RequestBytes: c.RequestBytes, LimitBytes: c.LimitBytes}, sample{
				at: at, kills: c.OOMKills, hits: c.LimitHits, workingSet: uint64(c.PeakBytes),
				someUs: uint64(c.MemoryPressureSome * secs * 1e6), fullUs: uint64(c.MemoryPressureFull * secs * 1e6), seconds: secs,
			})
		}
		seeded++
	}
	slog.Info("seeded window", "workloads", seeded, "reports", len(list.Items))
	return nil
}

func (o *operator) reconcile(ctx context.Context) error {
	agents, err := o.kube.CoreV1().Pods(o.cfg.AgentNamespace).List(ctx, metav1.ListOptions{LabelSelector: o.cfg.AgentSelector})
	if err != nil {
		return fmt.Errorf("list agents: %w", err)
	}
	if err := o.selectNamespaces(ctx); err != nil {
		return err
	}
	o.nsOptIn = map[string]map[string]string{}
	o.podThreshold = map[workloadKey]string{}
	now := time.Now()
	seen := map[string]bool{}
	for _, r := range o.fetchAll(ctx, agents.Items) {
		for _, c := range r.Containers {
			if !o.watched(c.Namespace) {
				continue
			}
			// keyed by container name, not ID: an OOM kill replaces the container, and the restart is the evidence
			key := c.PodUID + "/" + c.Container
			seen[key] = true
			wk, err := o.workload(ctx, c)
			if err != nil {
				slog.Warn("resolve workload", "pod", c.Namespace+"/"+c.Pod, "err", err)
				continue
			}
			if c.Threshold != "" {
				o.podThreshold[wk] = c.Threshold // ponytail: last pod wins while a rollout changes the value
			}
			s := sample{at: now, workingSet: max(c.WorkingSet, c.Peak)}
			if pc, ok := o.prev[key]; ok {
				s.kills, s.hits = killsSince(pc, c), sub(c.MaxEvents, pc.MaxEvents)
				if c.ContainerID != pc.ContainerID {
					s.hits = c.MaxEvents
				}
				s.someUs, s.fullUs = sub(c.PressureSomeUsec, pc.PressureSomeUsec), sub(c.PressureFullUsec, pc.PressureFullUsec)
				s.seconds = r.Time.Sub(o.prevAt[key]).Seconds()
			} else if c.LastTerminated == "OOMKilled" {
				s.kills = 1 // first sight of a pod already OOM killed: count the kill its status remembers
			}
			o.add(wk, c, s)
			o.prev[key], o.prevAt[key] = c, r.Time
		}
	}
	for k := range o.prev {
		if !seen[k] {
			delete(o.prev, k)
			delete(o.prevAt, k)
		}
	}
	var pts []telemetry.Point
	var alerts []telemetry.Alert
	vpas := map[string][]unstructured.Unstructured{}
	for wk, ctrs := range o.windows {
		var keep bool
		for _, s := range ctrs {
			s.samples = trim(s.samples, now.Add(-o.cfg.Window))
			keep = keep || len(s.samples) > 0
		}
		if !keep {
			delete(o.windows, wk)
			delete(o.hurt, wk)
			continue
		}
		thr, src := o.threshold(ctx, wk)
		st := o.summarize(wk, ctrs, thr)
		st.Threshold, st.ThresholdSource = thr, src
		var hurt []string
		for _, c := range st.Containers {
			if o.hurting(c, thr) {
				hurt = append(hurt, c.Name)
			}
		}
		if len(hurt) > 0 != o.hurt[wk] {
			o.hurt[wk] = len(hurt) > 0
			if len(hurt) > 0 {
				reason := "MemoryAtLimit"
				if st.OOMKills > 0 {
					reason = "OOMKilled"
				}
				o.event(ctx, wk, corev1.EventTypeWarning, reason, fmt.Sprintf("%s: %s", strings.Join(hurt, ", "), st.Recommendation))
			}
		}
		if o.raisedWk[wk] {
			if msg, err := o.restore(ctx, wk); err != nil {
				slog.Warn("restore", "workload", wk, "err", err)
			} else if msg != "" {
				st.LastAction = &v1.Action{Time: now.UTC().Format(time.RFC3339), Message: msg}
				slog.Info("restored", "workload", wk, "action", msg)
				o.event(ctx, wk, corev1.EventTypeNormal, "MemoryLimitRestored", msg)
				hurt = nil
			}
		}
		var vpa string
		if len(hurt) > 0 {
			vpa = o.vpaFor(ctx, wk, vpas)
		}
		if vpa != "" {
			st.Recommendation += "; VerticalPodAutoscaler " + vpa + " controls its memory, limits.memory left alone"
		} else {
			msg, proposed, err := o.remediate(ctx, wk, st)
			st.ProposedPatch = proposed
			if apierrors.IsNotFound(err) {
				delete(o.windows, wk)
				delete(o.hurt, wk)
				continue
			} else if err != nil {
				slog.Warn("remediate", "workload", wk, "err", err)
			} else if msg != "" {
				st.LastAction = &v1.Action{Time: now.UTC().Format(time.RFC3339), Message: msg}
				slog.Info("remediated", "workload", wk, "action", msg)
				o.event(ctx, wk, corev1.EventTypeNormal, "MemoryLimitRaised", msg)
			}
		}
		if err := o.writeReport(ctx, wk, st); err != nil {
			slog.Warn("write report", "workload", wk, "err", err)
		}
		for _, c := range st.Containers {
			h := o.hurting(c, thr)
			pts = append(pts, containerPoints(wk, c, thr, h)...)
			if !h {
				continue
			}
			name, what := "MemoryLimitNear", fmt.Sprintf("peaked at %.0f%% of its %s memory limit", c.UsedRatio*100, bytes(c.LimitBytes))
			if c.OOMKills > 0 {
				name, what = "MemoryLimitOOMKilled", fmt.Sprintf("was OOM killed %d times at its %s memory limit", c.OOMKills, bytes(c.LimitBytes))
			}
			alerts = append(alerts, telemetry.Alert{
				Labels: map[string]string{"alertname": name, "severity": "warning", "namespace": wk.Namespace,
					"workload_kind": wk.Kind, "workload": wk.Name, "container": c.Name},
				Annotations: map[string]string{
					"summary": fmt.Sprintf("%s/%s container %s %s", wk.Kind, wk.Name, c.Name, what),
					"description": fmt.Sprintf("Over %s: peak working set %s, limit %s, %d OOM kills. Raise limits.memory to %s, or annotate the workload %s=true to let unoom do it.",
						o.cfg.Window, bytes(c.PeakBytes), bytes(c.LimitBytes), c.OOMKills, c.SuggestedLimit, v1.RaiseMemoryLimitAnnotation),
				},
				StartsAt: now, EndsAt: now.Add(3 * o.cfg.Interval),
			})
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Name < pts[j].Name })
	o.mu.Lock()
	o.metrics = pts
	o.mu.Unlock()
	if o.cfg.OTLPEndpoint != "" {
		if err := telemetry.OTLP(ctx, o.cfg.OTLPEndpoint, "unoom-operator", o.cfg.Version, o.start, pts); err != nil {
			slog.Warn("otlp push", "err", err)
		}
	}
	if o.cfg.AlertmanagerURL != "" {
		if err := telemetry.Alertmanager(ctx, o.cfg.AlertmanagerURL, alerts); err != nil {
			slog.Warn("alertmanager push", "err", err)
		}
	}
	return nil
}

// killsSince counts OOM kills between two reports of one container slot. A restart whose last state is
// OOMKilled is one kill, the kernel's oom_kill counter covers kills of a child process the container survived,
// and a new container ID means the counter started over.
func killsSince(prev, cur report.Container) uint64 {
	var n uint64
	if cur.Restarts > prev.Restarts && cur.LastTerminated == "OOMKilled" {
		n = uint64(cur.Restarts - prev.Restarts)
	}
	if cur.ContainerID == prev.ContainerID {
		n += sub(cur.OOMKills, prev.OOMKills)
	}
	return n
}

func (o *operator) add(wk workloadKey, c report.Container, s sample) {
	ctrs := o.windows[wk]
	if ctrs == nil {
		ctrs = map[string]*series{}
		o.windows[wk] = ctrs
	}
	se := ctrs[c.Container]
	if se == nil {
		se = &series{pods: map[string]bool{}}
		ctrs[c.Container] = se
	}
	se.request, se.limit = c.RequestBytes, c.LimitBytes
	if c.Pod != "" {
		se.pods[c.Pod] = true
	}
	s.limit = c.LimitBytes
	se.samples = append(se.samples, s)
}

func (o *operator) summarize(wk workloadKey, ctrs map[string]*series, thr float64) v1.MemoryReportStatus {
	st := v1.MemoryReportStatus{Workload: v1.WorkloadRef{Kind: wk.Kind, Name: wk.Name}, Window: o.cfg.Window.String(), Updated: time.Now().UTC().Format(time.RFC3339)}
	names := make([]string, 0, len(ctrs))
	for n := range ctrs {
		names = append(names, n)
	}
	sort.Strings(names)
	var worst float64
	var hurt []string
	for _, n := range names {
		s := ctrs[n]
		cs := v1.ContainerStatus{Name: n, Pods: len(s.pods), RequestBytes: s.request, LimitBytes: s.limit}
		var secs float64
		var some, full uint64
		for _, d := range s.samples {
			cs.OOMKills += d.kills
			cs.LimitHits += d.hits
			cs.PeakBytes = max(cs.PeakBytes, int64(d.workingSet))
			some += d.someUs
			full += d.fullUs
			secs += d.seconds
		}
		if cs.LimitBytes > 0 {
			cs.UsedRatio = float64(cs.PeakBytes) / float64(cs.LimitBytes)
		}
		if secs > 0 {
			cs.MemoryPressureSome = float64(some) / 1e6 / secs
			cs.MemoryPressureFull = float64(full) / 1e6 / secs
		}
		if o.hurting(cs, thr) {
			if next := raisedBytes(cs.LimitBytes, cs.PeakBytes, o.cfg.RaiseFactor, o.cfg.Headroom, 0); next > 0 {
				cs.SuggestedLimit = bytes(next)
			}
			hurt = append(hurt, n)
		}
		cs.Recommendation = o.recommend(cs, thr)
		st.OOMKills += cs.OOMKills
		worst = max(worst, cs.UsedRatio)
		st.Containers = append(st.Containers, cs)
	}
	st.Used = fmt.Sprintf("%.0f%%", worst*100)
	switch {
	case len(hurt) > 0:
		st.Recommendation = "raise limits.memory: " + strings.Join(hurt, ", ")
	case anyLimit(st.Containers):
		st.Recommendation = "memory limit set, room to spare over the window"
	default:
		st.Recommendation = "no memory limit"
	}
	return st
}

// hurting: a container with a memory limit that was OOM killed in the window, or whose peak working set reached
// the threshold share of its limit.
func (o *operator) hurting(c v1.ContainerStatus, thr float64) bool {
	return c.LimitBytes > 0 && (c.OOMKills > 0 || c.UsedRatio >= thr)
}

func (o *operator) recommend(c v1.ContainerStatus, thr float64) string {
	switch {
	case c.LimitBytes == 0:
		if c.OOMKills > 0 {
			return "OOM killed without a memory limit: the node ran out of memory; set requests.memory to what it needs"
		}
		return "no memory limit"
	case c.OOMKills > 0:
		return fmt.Sprintf("OOM killed %d times at its %s limit: raise limits.memory to %s", c.OOMKills, bytes(c.LimitBytes), c.SuggestedLimit)
	case c.UsedRatio >= thr:
		return fmt.Sprintf("peaked at %.0f%% of its %s limit: raise limits.memory to %s", c.UsedRatio*100, bytes(c.LimitBytes), c.SuggestedLimit)
	default:
		return "below threshold"
	}
}

func anyLimit(cs []v1.ContainerStatus) bool {
	for _, c := range cs {
		if c.LimitBytes > 0 {
			return true
		}
	}
	return false
}

// containerPoints are the operator's gauges for one container: the measurement, the threshold it was judged at,
// and the judgement itself, so an alert rule on unoom_workload_at_limit agrees with the operator.
func containerPoints(wk workloadKey, c v1.ContainerStatus, thr float64, hurting bool) []telemetry.Point {
	attrs := map[string]string{"namespace": wk.Namespace, "kind": wk.Kind, "name": wk.Name, "container": c.Name}
	judged := 0.0
	if hurting {
		judged = 1
	}
	return []telemetry.Point{
		{Name: "unoom_workload_threshold_ratio", Help: "Share of limits.memory the container was judged at: its pods' or Namespace's threshold, else --threshold.", Value: thr, Attrs: attrs},
		{Name: "unoom_workload_at_limit", Help: "1 when the operator judges the container short of memory: OOM killed in the window, or a peak at or over its threshold.", Value: judged, Attrs: attrs},
		{Name: "unoom_workload_oom_kills", Help: "OOM kills of the container over the window, all pods.", Value: float64(c.OOMKills), Attrs: attrs},
		{Name: "unoom_workload_memory_peak_bytes", Help: "Highest working set of any pod over the window.", Value: float64(c.PeakBytes), Attrs: attrs},
		{Name: "unoom_workload_memory_limit_bytes", Help: "limits.memory of the container; 0 when unset.", Value: float64(c.LimitBytes), Attrs: attrs},
		{Name: "unoom_workload_memory_used_ratio", Help: "Peak working set over limits.memory for the window.", Value: c.UsedRatio, Attrs: attrs},
		{Name: "unoom_workload_memory_limit_hits", Help: "Times usage reached the limit and the kernel reclaimed, over the window, all pods.", Value: float64(c.LimitHits), Attrs: attrs},
		{Name: "unoom_workload_memory_pressure_some_ratio", Help: "Share of time a task of one pod waited on memory over the window (PSI some); 0 with PSI off.", Value: c.MemoryPressureSome, Attrs: attrs},
	}
}

// raisedBytes is the next memory limit: limit times factor, or the peak plus headroom when that is more, rounded
// up to a whole MiB and capped at max when max > 0. It returns 0 when the limit is already at the cap.
func raisedBytes(limit, peak int64, factor, headroom float64, max int64) int64 {
	n := int64(math.Ceil(math.Max(float64(limit)*factor, float64(peak)*(1+headroom))/(1<<20))) << 20
	if max > 0 {
		n = min(n, max)
	}
	if n <= limit {
		return 0
	}
	return n
}

// bytes renders a byte count the way a pod spec would hold it: Gi or Mi when exact, else Ki.
func bytes(n int64) string {
	switch {
	case n == 0:
		return "0"
	case n%(1<<30) == 0:
		return fmt.Sprintf("%dGi", n>>30)
	case n%(1<<20) == 0:
		return fmt.Sprintf("%dMi", n>>20)
	default:
		return fmt.Sprintf("%dKi", (n+1023)>>10)
	}
}

type patchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// remediate raises limits.memory on hurting containers of a workload opted in with raise-memory-limit=true, in
// steps of RaiseFactor (or to the peak plus headroom), capped by max-memory-limit. A container whose request
// equals its limit has the request raised with it, so a Guaranteed pod stays Guaranteed. A workload that has
// not opted in is left alone, and the patch it would get comes back as proposed.
func (o *operator) remediate(ctx context.Context, wk workloadKey, st v1.MemoryReportStatus) (msg, proposed string, err error) {
	if _, ok := workloadGVR[wk.Kind]; !ok {
		return "", "", nil
	}
	thr, _ := o.threshold(ctx, wk)
	byName := map[string]v1.ContainerStatus{}
	for _, c := range st.Containers {
		if o.hurting(c, thr) {
			byName[c.Name] = c
		}
	}
	if len(byName) == 0 {
		return "", "", nil
	}
	rc := o.dyn.Resource(workloadGVR[wk.Kind]).Namespace(wk.Namespace)
	obj, err := rc.Get(ctx, wk.Name, metav1.GetOptions{})
	if err != nil {
		return "", "", err
	}
	ann := o.optIn(ctx, wk.Namespace, obj.GetAnnotations())
	optedIn := ann[v1.RaiseMemoryLimitAnnotation] == "true"
	var cap int64
	if v := ann[v1.MaxMemoryLimitAnnotation]; v != "" {
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", v1.MaxMemoryLimitAnnotation, err)
		}
		cap = q.Value()
	}
	excluded := excludedContainers(ann)
	kept := map[string]any{}
	_ = json.Unmarshal([]byte(ann[v1.RaisedMemoryLimitsAnnotation]), &kept)
	next := func(name string, limit any) (string, bool) {
		c, ok := byName[name]
		if !ok || contains(excluded, name) {
			return "", false
		}
		q, err := resource.ParseQuantity(fmt.Sprint(limit))
		if err != nil {
			return "", false
		}
		if c = o.atLimit(wk, name, q.Value(), thr); !o.hurting(c, thr) {
			return "", false
		}
		n := raisedBytes(q.Value(), c.PeakBytes, o.cfg.RaiseFactor, o.cfg.Headroom, cap)
		if n == 0 {
			return "", false
		}
		if _, seen := kept[name]; !seen {
			kept[name] = limit // the original, which restore puts back after any number of raises
		}
		return bytes(n), true
	}
	if wk.Kind == "Pod" || wk.Kind == "Job" {
		if !optedIn {
			return "", "", nil
		}
		done, err := o.resizeRunning(ctx, wk, func(name string, limit any) string { n, _ := next(name, limit); return n })
		if err != nil || len(done) == 0 {
			return "", "", err
		}
		k, _ := json.Marshal(kept)
		b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{v1.RaisedMemoryLimitsAnnotation: string(k)}}})
		if _, err := rc.Patch(ctx, wk.Name, types.MergePatchType, b, metav1.PatchOptions{}); err != nil {
			return "", "", fmt.Errorf("patch %s/%s: %w", wk.Kind, wk.Name, err)
		}
		o.raisedWk[wk] = true
		delete(o.windows, wk)
		return "raised limits.memory on running pods: " + strings.Join(done, ", "), "", nil
	}
	var ops []patchOp
	var done []string
	for _, list := range containerLists {
		ctrs, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", list)
		for i, raw := range ctrs {
			c, _ := raw.(map[string]any)
			name, _ := c["name"].(string)
			limit, ok, _ := unstructured.NestedFieldNoCopy(c, "resources", "limits", "memory")
			if !ok {
				continue
			}
			n, ok := next(name, limit)
			if !ok {
				continue
			}
			base := fmt.Sprintf("/spec/template/spec/%s/%d/resources", list, i)
			ops = append(ops, patchOp{"test", base + "/limits/memory", limit}, patchOp{"replace", base + "/limits/memory", n})
			if req, ok, _ := unstructured.NestedFieldNoCopy(c, "resources", "requests", "memory"); ok && equalQuantity(req, limit) {
				ops = append(ops, patchOp{"replace", base + "/requests/memory", n})
			}
			done = append(done, fmt.Sprintf("%s (%v to %s)", name, limit, n))
		}
	}
	if len(ops) == 0 {
		return "", "", nil
	}
	b, _ := json.Marshal(kept)
	if obj.GetAnnotations() == nil {
		// opted in by its namespace, so the workload may carry no annotations at all
		ops = append(ops, patchOp{"add", "/metadata/annotations", map[string]any{}})
	}
	ops = append(ops, patchOp{"add", annotationPath(v1.RaisedMemoryLimitsAnnotation), string(b)})
	b, _ = json.Marshal(ops)
	if !optedIn {
		return "", string(b), nil
	}
	if _, err := rc.Patch(ctx, wk.Name, types.JSONPatchType, b, metav1.PatchOptions{}); err != nil {
		return "", "", fmt.Errorf("patch %s/%s: %w", wk.Kind, wk.Name, err)
	}
	o.raisedWk[wk] = true
	delete(o.windows, wk)
	return "raised limits.memory on " + strings.Join(done, ", "), "", nil
}

// atLimit judges a container only on pods whose own limit was at least limit. A rollout keeps old pods running
// after a raise, and their OOM kills say nothing about the new limit.
func (o *operator) atLimit(wk workloadKey, name string, limit int64, thr float64) v1.ContainerStatus {
	se := *o.windows[wk][name]
	se.limit, se.samples = limit, nil
	for _, s := range o.windows[wk][name].samples {
		if s.limit >= limit {
			se.samples = append(se.samples, s)
		}
	}
	return o.summarize(wk, map[string]*series{name: &se}, thr).Containers[0]
}

// containerLists are the pod spec fields remediate and restore patch. Names are unique across both, so a
// container is found by name whichever list it is in. Running pods are resized for containers only: an init
// container has finished by the time a resize could reach it.
var containerLists = []string{"initContainers", "containers"}

func equalQuantity(a, b any) bool {
	x, err1 := resource.ParseQuantity(fmt.Sprint(a))
	y, err2 := resource.ParseQuantity(fmt.Sprint(b))
	return err1 == nil && err2 == nil && x.Cmp(y) == 0
}

// restore puts back the limits remediate raised once the workload carries restore=true, and drops the opt-in and
// bookkeeping annotations with it. A request raised alongside its limit goes back with it.
func (o *operator) restore(ctx context.Context, wk workloadKey) (string, error) {
	rc := o.dyn.Resource(workloadGVR[wk.Kind]).Namespace(wk.Namespace)
	obj, err := rc.Get(ctx, wk.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		delete(o.raisedWk, wk)
		return "", nil
	} else if err != nil {
		return "", err
	}
	ann := obj.GetAnnotations()
	if ann[v1.RestoreAnnotation] != "true" {
		return "", nil
	}
	var kept map[string]any
	_ = json.Unmarshal([]byte(ann[v1.RaisedMemoryLimitsAnnotation]), &kept)
	var ops []patchOp
	var done []string
	if wk.Kind == "Pod" || wk.Kind == "Job" {
		// ponytail: a memory limit decrease by resize needs Kubernetes 1.34+; older clusters refuse it and log.
		done, err = o.resizeRunning(ctx, wk, func(name string, _ any) string { s, _ := kept[name].(string); return s })
		if err != nil {
			return "", err
		}
	} else {
		for _, list := range containerLists {
			ctrs, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", list)
			for i, raw := range ctrs {
				c, _ := raw.(map[string]any)
				name, _ := c["name"].(string)
				limit, ok := kept[name]
				cur, has, _ := unstructured.NestedFieldNoCopy(c, "resources", "limits", "memory")
				if !ok || !has {
					continue
				}
				base := fmt.Sprintf("/spec/template/spec/%s/%d/resources", list, i)
				ops = append(ops, patchOp{"replace", base + "/limits/memory", limit})
				if req, ok, _ := unstructured.NestedFieldNoCopy(c, "resources", "requests", "memory"); ok && equalQuantity(req, cur) {
					ops = append(ops, patchOp{"replace", base + "/requests/memory", limit})
				}
				done = append(done, fmt.Sprintf("%s (%v)", name, limit))
			}
		}
	}
	nsAnn := o.namespaceOptIn(ctx, wk.Namespace)
	for _, k := range []string{v1.RestoreAnnotation, v1.RaisedMemoryLimitsAnnotation, v1.RaiseMemoryLimitAnnotation} {
		if nsAnn[k] == "true" {
			// dropping the key would hand the workload back to its namespace's opt-in
			ops = append(ops, patchOp{"add", annotationPath(k), "false"})
		} else if _, ok := ann[k]; ok {
			ops = append(ops, patchOp{"remove", annotationPath(k), nil})
		}
	}
	b, _ := json.Marshal(ops)
	if _, err := rc.Patch(ctx, wk.Name, types.JSONPatchType, b, metav1.PatchOptions{}); err != nil {
		return "", fmt.Errorf("patch %s/%s: %w", wk.Kind, wk.Name, err)
	}
	delete(o.raisedWk, wk)
	if len(done) == 0 {
		return "restore: no recorded limit to put back, opt-in removed", nil
	}
	return "restored limits.memory on " + strings.Join(done, ", "), nil
}

// resizeRunning sets limits.memory on the running pods of a bare Pod or a Job through the resize subresource
// (Kubernetes 1.33+): neither can take a template change. to(container, current limit) names the new limit, or
// "" to leave that container alone. A request equal to the old limit moves with it.
func (o *operator) resizeRunning(ctx context.Context, wk workloadKey, to func(string, any) string) ([]string, error) {
	pc := o.dyn.Resource(workloadGVR["Pod"]).Namespace(wk.Namespace)
	var pods []unstructured.Unstructured
	if wk.Kind == "Pod" {
		p, err := pc.Get(ctx, wk.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		pods = []unstructured.Unstructured{*p}
	} else {
		l, err := pc.List(ctx, metav1.ListOptions{LabelSelector: "batch.kubernetes.io/job-name=" + wk.Name})
		if err != nil {
			return nil, err
		}
		pods = l.Items
	}
	seen := map[string]bool{}
	var done []string
	for _, p := range pods {
		if phase, _, _ := unstructured.NestedString(p.Object, "status", "phase"); phase != "Running" {
			continue
		}
		ctrs, _, _ := unstructured.NestedSlice(p.Object, "spec", "containers")
		var ops []patchOp
		for i, raw := range ctrs {
			c, _ := raw.(map[string]any)
			name, _ := c["name"].(string)
			limit, ok, _ := unstructured.NestedFieldNoCopy(c, "resources", "limits", "memory")
			if !ok {
				continue
			}
			next := to(name, limit)
			if next == "" || equalQuantity(next, limit) {
				continue
			}
			base := fmt.Sprintf("/spec/containers/%d/resources", i)
			ops = append(ops, patchOp{"replace", base + "/limits/memory", next})
			if req, ok, _ := unstructured.NestedFieldNoCopy(c, "resources", "requests", "memory"); ok && equalQuantity(req, limit) {
				ops = append(ops, patchOp{"replace", base + "/requests/memory", next})
			}
			if !seen[name] {
				seen[name] = true
				done = append(done, fmt.Sprintf("%s (%v to %s)", name, limit, next))
			}
		}
		if len(ops) == 0 {
			continue
		}
		b, _ := json.Marshal(ops)
		if _, err := pc.Patch(ctx, p.GetName(), types.JSONPatchType, b, metav1.PatchOptions{}, "resize"); err != nil {
			return done, fmt.Errorf("resize pod %s: %w", p.GetName(), err)
		}
	}
	return done, nil
}

func (o *operator) writeReport(ctx context.Context, wk workloadKey, st v1.MemoryReportStatus) error {
	rc := o.dyn.Resource(v1.MemoryReportResource).Namespace(wk.Namespace)
	name := reportName(wk)
	cur, err := rc.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": v1.GroupVersion.String(),
			"kind":       "MemoryReport",
			"metadata": map[string]any{
				"name": name, "namespace": wk.Namespace,
				"labels": map[string]any{v1.KindLabel: wk.Kind},
			},
		}}
		w, err := o.dyn.Resource(workloadGVR[wk.Kind]).Namespace(wk.Namespace).Get(ctx, wk.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil // an ownerless report for a deleted workload would never be cleaned up
		}
		if err == nil {
			// owned by the workload, so the report goes when the workload does
			obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: w.GetAPIVersion(), Kind: w.GetKind(), Name: w.GetName(), UID: w.GetUID()}})
		}
		if cur, err = rc.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if st.LastAction == nil {
		if prev, ok, _ := unstructured.NestedMap(cur.Object, "status", "lastAction"); ok {
			st.LastAction = &v1.Action{Time: fmt.Sprint(prev["time"]), Message: fmt.Sprint(prev["message"])}
		}
	}
	if st.LastAction != nil && strings.HasPrefix(st.LastAction.Message, "raised limits.memory") {
		o.raisedWk[wk] = true // after a restart the report is the only record of what was raised
	}
	b, _ := json.Marshal(st)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	cur.Object["status"] = m
	_, err = rc.UpdateStatus(ctx, cur, metav1.UpdateOptions{})
	return err
}

// fetchAll pulls every running agent's report concurrently, at most 16 in flight, so one cycle takes about one
// round trip however many nodes there are. Failed agents are logged and left out.
func (o *operator) fetchAll(ctx context.Context, pods []corev1.Pod) []report.Node {
	out := make([]*report.Node, len(pods))
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase != corev1.PodRunning || p.Status.PodIP == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := o.fetch(ctx, p.Status.PodIP)
			if err != nil {
				slog.Warn("agent report", "pod", p.Name, "err", err)
				return
			}
			out[i] = &r
		}()
	}
	wg.Wait()
	var rs []report.Node
	for _, r := range out {
		if r != nil {
			rs = append(rs, *r)
		}
	}
	return rs
}
func (o *operator) fetch(ctx context.Context, ip string) (report.Node, error) {
	var r report.Node
	u := "http://" + net.JoinHostPort(ip, strconv.Itoa(o.cfg.AgentPort)) + "/report"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return r, err
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return r, fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	return r, json.NewDecoder(resp.Body).Decode(&r)
}

// workload maps a container to the object that owns its pod: a ReplicaSet's Deployment, a StatefulSet,
// DaemonSet or Job, or the pod itself.
func (o *operator) workload(ctx context.Context, c report.Container) (workloadKey, error) {
	switch c.OwnerKind {
	case "":
		return workloadKey{c.Namespace, "Pod", c.Pod}, nil
	case "ReplicaSet":
		k := c.Namespace + "/" + c.OwnerName
		dep, ok := o.rsOwner[k]
		if !ok {
			rs, err := o.kube.AppsV1().ReplicaSets(c.Namespace).Get(ctx, c.OwnerName, metav1.GetOptions{})
			if err != nil {
				return workloadKey{}, err
			}
			if ref := metav1.GetControllerOf(rs); ref != nil && ref.Kind == "Deployment" {
				dep = ref.Name
			}
			o.rsOwner[k] = dep // ponytail: never evicted; one short string per ReplicaSet ever seen
		}
		if dep == "" {
			return workloadKey{c.Namespace, "ReplicaSet", c.OwnerName}, nil
		}
		return workloadKey{c.Namespace, "Deployment", dep}, nil
	default:
		return workloadKey{c.Namespace, c.OwnerKind, c.OwnerName}, nil
	}
}

// sub is a-b for counters that can reset (a new cgroup after a restart, PSI toggled); a reset counts as no change.
func sub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}
func trim(ds []sample, cutoff time.Time) []sample {
	i := 0
	for i < len(ds) && ds[i].at.Before(cutoff) {
		i++
	}
	return ds[i:]
}
func ratio(v string) (float64, bool) {
	t, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	return t, err == nil && t > 0 && t <= 1
}

// optIn returns the workload's annotations with its namespace's raise-memory-limit,
// exclude-containers and max-memory-limit filled in where the workload does not set that key itself, so "false" on a workload opts it out of a namespace opt-in.
func (o *operator) optIn(ctx context.Context, ns string, ann map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range ann {
		out[k] = v
	}
	for k, v := range o.namespaceOptIn(ctx, ns) {
		if _, set := out[k]; !set {
			out[k] = v
		}
	}
	return out
}
func (o *operator) namespaceOptIn(ctx context.Context, ns string) map[string]string {
	if m, ok := o.nsOptIn[ns]; ok {
		return m
	}
	m := map[string]string{}
	if obj, err := o.dyn.Resource(namespaceGVR).Get(ctx, ns, metav1.GetOptions{}); err == nil {
		for _, k := range []string{v1.RaiseMemoryLimitAnnotation, v1.ExcludeContainersAnnotation, v1.MaxMemoryLimitAnnotation, v1.ThresholdAnnotation} {
			if v, ok := obj.GetAnnotations()[k]; ok {
				m[k] = v
			}
		}
	} else if !apierrors.IsNotFound(err) {
		slog.Warn("read namespace opt-in", "namespace", ns, "err", err)
	}
	if o.nsOptIn == nil {
		o.nsOptIn = map[string]map[string]string{}
	}
	o.nsOptIn[ns] = m
	return m
}
func excludedContainers(ann map[string]string) []string {
	return strings.FieldsFunc(ann[v1.ExcludeContainersAnnotation], func(r rune) bool { return r == ',' || r == ' ' })
}

// annotationPath is the JSON pointer to an annotation; "/" in the key is escaped as "~1".
func annotationPath(key string) string {
	return "/metadata/annotations/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key)
}

// vpaFor names the VerticalPodAutoscaler that updates wk's pods (and so their memory limits), or "" when none does. A VPA in Off or Initial
// mode only recommends, so it does not count. Without the VPA CRD, or without RBAC to list it, there is none.
// ponytail: a containerPolicy that excludes one container still counts for the whole workload.
func (o *operator) vpaFor(ctx context.Context, wk workloadKey, cache map[string][]unstructured.Unstructured) string {
	items, ok := cache[wk.Namespace]
	if !ok {
		if l, err := o.dyn.Resource(vpaGVR).Namespace(wk.Namespace).List(ctx, metav1.ListOptions{}); err == nil {
			items = l.Items
		} else if !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err) {
			slog.Debug("list VerticalPodAutoscalers", "namespace", wk.Namespace, "err", err)
		}
		cache[wk.Namespace] = items
	}
	for _, v := range items {
		kind, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "kind")
		name, _, _ := unstructured.NestedString(v.Object, "spec", "targetRef", "name")
		mode, _, _ := unstructured.NestedString(v.Object, "spec", "updatePolicy", "updateMode")
		if kind == wk.Kind && name == wk.Name && mode != "Off" && mode != "Initial" {
			return v.GetName()
		}
	}
	return ""
}
func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
func reportName(wk workloadKey) string {
	n := strings.ToLower(wk.Kind) + "-" + wk.Name
	if len(n) > 253 {
		n = n[:253]
	}
	return n
}
func (o *operator) serveMetrics(w http.ResponseWriter, _ *http.Request) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	telemetry.WriteProm(w, append(o.metrics[:len(o.metrics):len(o.metrics)], telemetry.BuildInfo("operator", o.cfg.Version)))
}
func (o *operator) watched(ns string) bool {
	if contains(o.cfg.ExcludeNamespaces, ns) {
		return false
	}
	if o.cfg.NamespaceSelector != "" && !o.selected[ns] {
		return false
	}
	return len(o.cfg.Namespaces) == 0 || contains(o.cfg.Namespaces, ns)
}

// selectNamespaces lists the namespaces NamespaceSelector matches, once per reconcile, so a namespace labelled
// or unlabelled while the operator runs is picked up or dropped on the next tick.
func (o *operator) selectNamespaces(ctx context.Context) error {
	if o.cfg.NamespaceSelector == "" {
		return nil
	}
	l, err := o.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{LabelSelector: o.cfg.NamespaceSelector})
	if err != nil {
		return fmt.Errorf("list namespaces %q: %w", o.cfg.NamespaceSelector, err)
	}
	o.selected = make(map[string]bool, len(l.Items))
	for _, n := range l.Items {
		o.selected[n.Name] = true
	}
	return nil
}

// event records a Kubernetes Event on the workload, so kubectl describe and event exporters see it.
func (o *operator) event(ctx context.Context, wk workloadKey, typ, reason, msg string) {
	now := metav1.Now()
	api := "apps/v1"
	if wk.Kind == "Job" || wk.Kind == "CronJob" {
		api = "batch/v1"
	} else if wk.Kind == "Pod" {
		api = "v1"
	}
	_, err := o.kube.CoreV1().Events(wk.Namespace).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: strings.ToLower(wk.Name) + "-", Namespace: wk.Namespace},
		InvolvedObject: corev1.ObjectReference{APIVersion: api, Kind: wk.Kind, Name: wk.Name, Namespace: wk.Namespace},
		Type:           typ, Reason: reason, Message: msg,
		Source:         corev1.EventSource{Component: "unoom"},
		FirstTimestamp: now, LastTimestamp: now, Count: 1,
	}, metav1.CreateOptions{})
	if err != nil {
		slog.Warn("event", "workload", wk, "reason", reason, "err", err)
	}
}

// threshold is the share of limits.memory a workload is judged at, and where it came from: the ThresholdAnnotation on its
// pods (set through the pod template), else on its Namespace, else --threshold. A value that is not a ratio in
// (0, 1] is skipped.
func (o *operator) threshold(ctx context.Context, wk workloadKey) (float64, string) {
	if v := o.podThreshold[wk]; v != "" {
		if t, ok := ratio(v); ok {
			return t, "pod"
		}
		slog.Warn("ignoring workload threshold, want a ratio in (0, 1]", "workload", wk, "value", v)
	}
	if v, ok := o.namespaceOptIn(ctx, wk.Namespace)[v1.ThresholdAnnotation]; ok {
		if t, ok := ratio(v); ok {
			return t, "namespace"
		}
		slog.Warn("ignoring namespace threshold, want a ratio in (0, 1]", "namespace", wk.Namespace, "value", v)
	}
	return o.cfg.Threshold, "flag"
}
