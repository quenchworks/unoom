// Package top ranks containers by how hard their memory limit bites: OOM kills recorded in pod status, then
// working set (read from the kubelet's cAdvisor through the API server) against limits.memory. It needs no
// unoom install, only list on pods and nodes and get on nodes/proxy.
package top

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type key struct{ ns, pod, container string }

// Row is one container. WorkingSet is 0 when cAdvisor had no sample for it; Limit is 0 without limits.memory.
type Row struct {
	Namespace, Pod, Container string
	OOMKilled                 bool // its last termination was an OOM kill inside the window
	Restarts                  int32
	WorkingSet, Limit         int64
}

// Used is the working set as a share of the limit, 0 without a limit.
func (r Row) Used() float64 {
	if r.Limit <= 0 {
		return 0
	}
	return float64(r.WorkingSet) / float64(r.Limit)
}

// Run lists pods and samples every node once, then writes the n rows that matter most to w.
func Run(ctx context.Context, kube kubernetes.Interface, namespace string, since time.Duration, n int, w io.Writer) error {
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}
	nodes := map[string]bool{}
	for _, p := range pods.Items {
		if p.Spec.NodeName != "" {
			nodes[p.Spec.NodeName] = true
		}
	}
	ws, err := sample(ctx, kube, nodes)
	if err != nil {
		return err
	}
	rows := Rank(pods.Items, ws, time.Now().Add(-since))
	if len(rows) > n {
		rows = rows[:n]
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAMESPACE\tPOD\tCONTAINER\tOOM\tRESTARTS\tWORKING SET\tLIMIT\tUSED")
	for _, r := range rows {
		oom, limit, used := "", "none", ""
		if r.OOMKilled {
			oom = "killed"
		}
		if r.Limit > 0 {
			limit, used = mib(r.Limit), fmt.Sprintf("%.0f%%", r.Used()*100)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", r.Namespace, r.Pod, r.Container, oom, r.Restarts, mib(r.WorkingSet), limit, used)
	}
	return tw.Flush()
}

func mib(b int64) string { return strconv.FormatInt(b>>20, 10) + "Mi" }

// Rank joins pod status with working-set samples. A container is listed when it has a memory limit or was
// OOM killed after cutoff; OOM kills come first, then the fullest containers.
func Rank(pods []corev1.Pod, ws map[key]float64, cutoff time.Time) []Row {
	var rows []Row
	for _, p := range pods {
		limits := map[string]int64{}
		for _, c := range p.Spec.Containers {
			if q, ok := c.Resources.Limits[corev1.ResourceMemory]; ok {
				limits[c.Name] = q.Value()
			}
		}
		for _, st := range p.Status.ContainerStatuses {
			r := Row{Namespace: p.Namespace, Pod: p.Name, Container: st.Name, Restarts: st.RestartCount, Limit: limits[st.Name]}
			if t := st.LastTerminationState.Terminated; t != nil && t.Reason == "OOMKilled" && t.FinishedAt.Time.After(cutoff) {
				r.OOMKilled = true
			}
			r.WorkingSet = int64(ws[key{p.Namespace, p.Name, st.Name}])
			if r.Limit > 0 || r.OOMKilled {
				rows = append(rows, r)
			}
		}
	}
	slices.SortFunc(rows, func(a, b Row) int {
		if a.OOMKilled != b.OOMKilled {
			if a.OOMKilled {
				return -1
			}
			return 1
		}
		if a.Used() != b.Used() {
			if a.Used() > b.Used() {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Namespace+"/"+a.Pod+"/"+a.Container, b.Namespace+"/"+b.Pod+"/"+b.Container)
	})
	return rows
}

// sample reads cAdvisor from every node, 16 at a time. A node that fails is skipped, so one NotReady node does
// not hide the rest; only all of them failing is an error.
func sample(ctx context.Context, kube kubernetes.Interface, nodes map[string]bool) (map[key]float64, error) {
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		out      = map[key]float64{}
		failures int
		lastErr  error
		sem      = make(chan struct{}, 16)
	)
	for nd := range nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			b, err := kube.CoreV1().RESTClient().Get().AbsPath("/api/v1/nodes", nd, "proxy/metrics/cadvisor").DoRaw(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failures++
				lastErr = fmt.Errorf("node %s: %w", nd, err)
				return
			}
			Parse(b, out)
		}()
	}
	wg.Wait()
	if len(nodes) > 0 && failures == len(nodes) {
		return nil, lastErr
	}
	return out, nil
}

// Parse adds container_memory_working_set_bytes for every named container in a Prometheus text exposition.
func Parse(b []byte, out map[key]float64) {
	const family = "container_memory_working_set_bytes{"
	for len(b) > 0 {
		var line []byte
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			line, b = b, nil
		}
		if !bytes.HasPrefix(line, []byte(family)) {
			continue
		}
		closing := bytes.LastIndexByte(line, '}')
		if closing < 0 {
			continue
		}
		set := line[len(family):closing]
		k := key{label(set, "namespace"), label(set, "pod"), label(set, "container")}
		if k.container == "" || k.container == "POD" || k.pod == "" {
			continue
		}
		fields := bytes.Fields(line[closing+1:])
		if len(fields) == 0 {
			continue
		}
		if v, err := strconv.ParseFloat(string(fields[0]), 64); err == nil {
			out[k] = v
		}
	}
}

// label returns the value of name in a label set such as a="x",b="y". cAdvisor values carry no escaped quotes.
func label(set []byte, name string) string {
	for len(set) > 0 {
		eq := bytes.IndexByte(set, '=')
		if eq < 0 || eq+1 >= len(set) || set[eq+1] != '"' {
			return ""
		}
		end := bytes.IndexByte(set[eq+2:], '"')
		if end < 0 {
			return ""
		}
		if string(bytes.TrimSpace(set[:eq])) == name {
			return string(set[eq+2 : eq+2+end])
		}
		set = bytes.TrimLeft(set[eq+2+end+1:], ",")
	}
	return ""
}
