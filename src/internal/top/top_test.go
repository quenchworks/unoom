package top

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRank(t *testing.T) {
	ws := map[key]float64{}
	Parse([]byte(`# HELP container_memory_working_set_bytes x
container_memory_working_set_bytes{container="app",id="/a",namespace="shop",pod="api"} 241172480 1700000000000
container_memory_working_set_bytes{container="db",id="/b",namespace="shop",pod="pg"} 52428800 1700000000000
container_memory_working_set_bytes{container="POD",id="/c",namespace="shop",pod="api"} 1000 1700000000000
container_memory_working_set_bytes{container="",id="/kubepods",namespace="",pod=""} 9e9 1700000000000
`), ws)
	if len(ws) != 2 || ws[key{"shop", "api", "app"}] != 241172480 {
		t.Fatalf("parse: %v", ws)
	}
	now := time.Now()
	pod := func(name, c, limit string, oomAt time.Time) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}}
		ctr := corev1.Container{Name: c}
		if limit != "" {
			ctr.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
		}
		p.Spec.Containers = []corev1.Container{ctr}
		st := corev1.ContainerStatus{Name: c, RestartCount: 3}
		if !oomAt.IsZero() {
			st.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "OOMKilled", FinishedAt: metav1.NewTime(oomAt)}
		}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{st}
		return p
	}
	rows := Rank([]corev1.Pod{
		pod("api", "app", "256Mi", time.Time{}),          // 90% full
		pod("pg", "db", "", now.Add(-time.Hour)),         // OOM killed, no limit: still listed
		pod("old", "job", "1Gi", now.Add(-48*time.Hour)), // OOM outside the window
		pod("nolimit", "web", "", time.Time{}),           // nothing to report
	}, ws, now.Add(-24*time.Hour))
	if len(rows) != 3 || rows[0].Pod != "pg" || !rows[0].OOMKilled || rows[1].Pod != "api" || rows[2].OOMKilled {
		t.Fatalf("rank: %+v", rows)
	}
	if u := rows[1].Used(); u < 0.89 || u > 0.91 {
		t.Fatalf("used %.3f", u)
	}
}
