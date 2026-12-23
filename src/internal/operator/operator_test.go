package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	v1 "github.com/quenchworks/unoom/src/api/v1alpha1"
	"github.com/quenchworks/unoom/src/internal/report"
)

const mi = 1 << 20

func TestRaisedBytes(t *testing.T) {
	for _, c := range []struct {
		limit, peak, max, want int64
	}{
		{64 * mi, 64 * mi, 0, 96 * mi},       // OOM killed at the limit: factor 1.5 wins
		{64 * mi, 90 * mi, 0, 113 * mi},      // a peak over the limit (seeded): peak plus 25% wins, rounded up to a MiB
		{64 * mi, 64 * mi, 80 * mi, 80 * mi}, // capped
		{80 * mi, 64 * mi, 80 * mi, 0},       // already at the cap
	} {
		if got := raisedBytes(c.limit, c.peak, 1.5, 0.25, c.max); got != c.want {
			t.Errorf("raisedBytes(%d, %d, max %d) = %d Mi, want %d Mi", c.limit/mi, c.peak/mi, c.max/mi, got/mi, c.want/mi)
		}
	}
	if bytes(96*mi) != "96Mi" || bytes(2<<30) != "2Gi" || bytes(1500) != "2Ki" {
		t.Fatal("bytes renders quantities wrong")
	}
}

// A restart into OOMKilled is a kill, the kernel counter adds child-process kills in a living container, and a
// new container ID does not turn the reset counter into a negative.
func TestKillsSince(t *testing.T) {
	prev := report.Container{ContainerID: "a", Restarts: 1, OOMKills: 3}
	if n := killsSince(prev, report.Container{ContainerID: "b", Restarts: 2, LastTerminated: "OOMKilled"}); n != 1 {
		t.Fatalf("restart into OOMKilled: %d", n)
	}
	if n := killsSince(prev, report.Container{ContainerID: "a", Restarts: 1, OOMKills: 5}); n != 2 {
		t.Fatalf("child kills: %d", n)
	}
	if n := killsSince(prev, report.Container{ContainerID: "b", Restarts: 2, LastTerminated: "Error"}); n != 0 {
		t.Fatalf("a crash is not an OOM kill: %d", n)
	}
}

func TestHurting(t *testing.T) {
	o := &operator{}
	for _, c := range []struct {
		c    v1.ContainerStatus
		want bool
	}{
		{v1.ContainerStatus{LimitBytes: 64 * mi, OOMKills: 1}, true},
		{v1.ContainerStatus{LimitBytes: 64 * mi, UsedRatio: 0.95}, true},
		{v1.ContainerStatus{LimitBytes: 64 * mi, UsedRatio: 0.5}, false},
		{v1.ContainerStatus{OOMKills: 2}, false}, // no limit: nothing to raise
	} {
		if got := o.hurting(c.c, 0.9); got != c.want {
			t.Errorf("hurting(%+v) = %v", c.c, got)
		}
	}
}

func deployment(ann map[string]string, request string) *unstructured.Unstructured {
	res := map[string]any{"limits": map[string]any{"memory": "64Mi"}}
	if request != "" {
		res["requests"] = map[string]any{"memory": request}
	}
	d := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "namespace": "ns"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "app", "resources": res},
		}}}},
	}}
	if ann != nil {
		d.SetAnnotations(ann)
	}
	return d
}

func resources(t *testing.T, o *operator) (limit, request string, ann map[string]string) {
	t.Helper()
	got, err := o.dyn.Resource(workloadGVR["Deployment"]).Namespace("ns").Get(context.Background(), "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctrs, _, _ := unstructured.NestedSlice(got.Object, "spec", "template", "spec", "containers")
	c := ctrs[0].(map[string]any)
	limit, _, _ = unstructured.NestedString(c, "resources", "limits", "memory")
	request, _, _ = unstructured.NestedString(c, "resources", "requests", "memory")
	return limit, request, got.GetAnnotations()
}

// observe records one pod's sample at limit and returns the judgement reconcile would hand to remediate.
func observe(o *operator, wk workloadKey, name string, limit, peak int64, kills uint64) v1.MemoryReportStatus {
	if o.windows == nil {
		o.windows = map[workloadKey]map[string]*series{}
	}
	o.add(wk, report.Container{Container: name, LimitBytes: limit}, sample{at: time.Now(), kills: kills, workingSet: uint64(peak)})
	return o.summarize(wk, o.windows[wk], o.cfg.Threshold)
}

// A pod of the old template that is OOM killed after the raise, while the rollout is under way, says nothing
// about the new limit; a kill at the new limit does.
func TestRemediateIgnoresOldPods(t *testing.T) {
	wk := workloadKey{Namespace: "ns", Kind: "Deployment", Name: "web"}
	ctx := context.Background()
	o := &operator{cfg: Config{Threshold: 0.9, RaiseFactor: 1.5, Headroom: 0.25}, dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), deployment(map[string]string{v1.RaiseMemoryLimitAnnotation: "true"}, "")), raisedWk: map[workloadKey]bool{}}
	if _, _, err := o.remediate(ctx, wk, observe(o, wk, "app", 64*mi, 64*mi, 1)); err != nil {
		t.Fatal(err)
	}
	observe(o, wk, "app", 64*mi, 64*mi, 1)
	for _, st := range []v1.MemoryReportStatus{observe(o, wk, "app", 64*mi, 64*mi, 1), observe(o, wk, "app", 96*mi, 73*mi, 0)} {
		if msg, _, err := o.remediate(ctx, wk, st); err != nil || msg != "" {
			t.Fatalf("raised on an old pod's kill: msg=%q err=%v", msg, err)
		}
	}
	if msg, _, err := o.remediate(ctx, wk, observe(o, wk, "app", 96*mi, 96*mi, 1)); err != nil || msg != "raised limits.memory on app (96Mi to 144Mi)" {
		t.Fatalf("kill at the new limit: msg=%q err=%v", msg, err)
	}
}

// Without the opt-in the patch comes back as a proposal and nothing changes. With it the limit goes up, a request
// equal to the limit goes with it (Guaranteed stays Guaranteed), a lower request stays, and restore=true puts
// the first limit and request back and drops the bookkeeping.
func TestRemediateAndRestore(t *testing.T) {
	wk := workloadKey{Namespace: "ns", Kind: "Deployment", Name: "web"}
	cfg := Config{Threshold: 0.9, RaiseFactor: 1.5, Headroom: 0.25}
	ctx := context.Background()

	o := &operator{cfg: cfg, dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), deployment(nil, "")), raisedWk: map[workloadKey]bool{}}
	msg, proposed, err := o.remediate(ctx, wk, observe(o, wk, "app", 64*mi, 64*mi, 2))
	if err != nil || msg != "" || !strings.Contains(proposed, `"op":"replace","path":"/spec/template/spec/containers/0/resources/limits/memory","value":"96Mi"`) {
		t.Fatalf("dry run: msg=%q err=%v proposed=%s", msg, err, proposed)
	}
	if l, _, _ := resources(t, o); l != "64Mi" {
		t.Fatalf("dry run changed the limit to %s", l)
	}

	for _, req := range []string{"64Mi", "32Mi"} {
		o := &operator{cfg: cfg, dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), deployment(map[string]string{v1.RaiseMemoryLimitAnnotation: "true"}, req)), raisedWk: map[workloadKey]bool{}, windows: map[workloadKey]map[string]*series{}}
		msg, proposed, err := o.remediate(ctx, wk, observe(o, wk, "app", 64*mi, 64*mi, 2))
		if err != nil || proposed != "" || msg != "raised limits.memory on app (64Mi to 96Mi)" {
			t.Fatalf("opted in: msg=%q proposed=%q err=%v", msg, proposed, err)
		}
		l, r, ann := resources(t, o)
		wantReq := map[string]string{"64Mi": "96Mi", "32Mi": "32Mi"}[req]
		if l != "96Mi" || r != wantReq || ann[v1.RaisedMemoryLimitsAnnotation] != `{"app":"64Mi"}` {
			t.Fatalf("request %s: limit=%s request=%s ann=%v", req, l, r, ann)
		}
		if !o.raisedWk[wk] {
			t.Fatal("raised workload not tracked for restore")
		}

		// a second raise keeps the first limit on record
		msg, _, _ = o.remediate(ctx, wk, observe(o, wk, "app", 96*mi, 96*mi, 1))
		if l, _, ann := resources(t, o); l != "144Mi" || ann[v1.RaisedMemoryLimitsAnnotation] != `{"app":"64Mi"}` || msg == "" {
			t.Fatalf("second raise: limit=%s ann=%v msg=%q", l, ann, msg)
		}

		rc := o.dyn.Resource(workloadGVR["Deployment"]).Namespace("ns")
		got, _ := rc.Get(ctx, "web", metav1.GetOptions{})
		a := got.GetAnnotations()
		a[v1.RestoreAnnotation] = "true"
		got.SetAnnotations(a)
		if _, err := rc.Update(ctx, got, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		msg, err = o.restore(ctx, wk)
		l, r, ann = resources(t, o)
		if err != nil || msg != "restored limits.memory on app (64Mi)" || l != "64Mi" || r != req || len(ann) != 0 {
			t.Fatalf("restore (request %s): msg=%q err=%v limit=%s request=%s ann=%v", req, msg, err, l, r, ann)
		}
	}
}

// The cap holds, and an excluded container is never raised.
func TestRemediateCapAndExclude(t *testing.T) {
	wk := workloadKey{Namespace: "ns", Kind: "Deployment", Name: "web"}
	cfg := Config{Threshold: 0.9, RaiseFactor: 1.5, Headroom: 0.25}
	ctx := context.Background()
	o := &operator{cfg: cfg, dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), deployment(map[string]string{v1.RaiseMemoryLimitAnnotation: "true", v1.MaxMemoryLimitAnnotation: "80Mi"}, "")), raisedWk: map[workloadKey]bool{}, windows: map[workloadKey]map[string]*series{}}
	if _, _, err := o.remediate(ctx, wk, observe(o, wk, "app", 64*mi, 64*mi, 1)); err != nil {
		t.Fatal(err)
	}
	if l, _, _ := resources(t, o); l != "80Mi" {
		t.Fatalf("cap: limit=%s", l)
	}
	o = &operator{cfg: cfg, dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), deployment(map[string]string{v1.RaiseMemoryLimitAnnotation: "true", v1.ExcludeContainersAnnotation: "app"}, "")), raisedWk: map[workloadKey]bool{}}
	if msg, _, _ := o.remediate(ctx, wk, observe(o, wk, "app", 64*mi, 64*mi, 2)); msg != "" {
		t.Fatalf("excluded container raised: %q", msg)
	}
}

// An init container OOM killed during start-up is raised in initContainers, and restore puts it back; the app
// container beside it, which was not short of memory, keeps its limit.
func TestRemediateInitContainer(t *testing.T) {
	wk := workloadKey{Namespace: "ns", Kind: "Deployment", Name: "web"}
	ctx := context.Background()
	d := deployment(map[string]string{v1.RaiseMemoryLimitAnnotation: "true"}, "")
	_ = unstructured.SetNestedSlice(d.Object, []any{
		map[string]any{"name": "migrate", "resources": map[string]any{"limits": map[string]any{"memory": "64Mi"}}},
	}, "spec", "template", "spec", "initContainers")
	o := &operator{cfg: Config{Threshold: 0.9, RaiseFactor: 1.5, Headroom: 0.25}, dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), d), raisedWk: map[workloadKey]bool{}, windows: map[workloadKey]map[string]*series{}}
	initLimit := func() string {
		got, _ := o.dyn.Resource(workloadGVR["Deployment"]).Namespace("ns").Get(ctx, "web", metav1.GetOptions{})
		ctrs, _, _ := unstructured.NestedSlice(got.Object, "spec", "template", "spec", "initContainers")
		l, _, _ := unstructured.NestedString(ctrs[0].(map[string]any), "resources", "limits", "memory")
		return l
	}
	observe(o, wk, "app", 64*mi, 10*mi, 0)
	msg, _, err := o.remediate(ctx, wk, observe(o, wk, "migrate", 64*mi, 64*mi, 1))
	if l, _, ann := resources(t, o); err != nil || msg != "raised limits.memory on migrate (64Mi to 96Mi)" || initLimit() != "96Mi" || l != "64Mi" || ann[v1.RaisedMemoryLimitsAnnotation] != `{"migrate":"64Mi"}` {
		t.Fatalf("raise: msg=%q err=%v init=%s app=%s ann=%v", msg, err, initLimit(), l, ann)
	}
	rc := o.dyn.Resource(workloadGVR["Deployment"]).Namespace("ns")
	got, _ := rc.Get(ctx, "web", metav1.GetOptions{})
	a := got.GetAnnotations()
	a[v1.RestoreAnnotation] = "true"
	got.SetAnnotations(a)
	if _, err := rc.Update(ctx, got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if msg, err := o.restore(ctx, wk); err != nil || msg != "restored limits.memory on migrate (64Mi)" || initLimit() != "64Mi" {
		t.Fatalf("restore: msg=%q err=%v init=%s", msg, err, initLimit())
	}
}
