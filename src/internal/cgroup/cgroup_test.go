package cgroup

import (
	"os"
	"path/filepath"
	"testing"
)

const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func files(t *testing.T, dir string, kv map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for k, v := range kv {
		if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScan(t *testing.T) {
	root := t.TempDir()
	full := map[string]string{
		"memory.current":  "100663296\n",
		"memory.max":      "134217728\n",
		"memory.peak":     "130023424\n",
		"memory.stat":     "anon 60000000\nfile 40000000\nactive_file 10000000\ninactive_file 33554432\n",
		"memory.events":   "low 0\nhigh 0\nmax 12\noom 2\noom_kill 2\noom_group_kill 0\n",
		"memory.pressure": "some avg10=1.50 avg60=0.80 avg300=0.20 total=4200\nfull avg10=0.40 avg60=0.10 avg300=0.00 total=900\n",
	}
	// systemd driver, containerd, every file present
	files(t, filepath.Join(root, "kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod1b2c3d4e_0000_1111_2222_333344445555.slice/cri-containerd-"+id+".scope"), full)
	// cgroupfs driver, no limit, an older kernel: no memory.peak, no PSI
	files(t, filepath.Join(root, "kubepods/pod9b2c3d4e-0000-1111-2222-333344445555/"+id), map[string]string{
		"memory.current": "1048576\n", "memory.max": "max\n", "memory.events": "max 0\noom_kill 0\n",
	})
	// kubelet in its own slice (kind)
	files(t, filepath.Join(root, "kubelet.slice/kubelet-kubepods.slice/kubelet-kubepods-besteffort.slice/kubelet-kubepods-besteffort-pod5b2c3d4e_0000_1111_2222_333344445555.slice/cri-containerd-"+id+".scope"), full)
	// the pod-level cgroup, a cgroup outside kubepods and an unknown controller's files are skipped
	files(t, filepath.Join(root, "kubepods/pod9b2c3d4e-0000-1111-2222-333344445555"), full)
	files(t, filepath.Join(root, "system.slice/docker-"+id+".scope"), full)
	for _, d := range []string{"kubepods.slice", "kubepods/pod9b2c3d4e-0000-1111-2222-333344445555"} {
		files(t, filepath.Join(root, d), map[string]string{"dmem.max": "max\n", "futurectl.stat": "x 1\n"})
	}

	got, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 container cgroups, got %d: %+v", len(got), got)
	}
	byPod := map[string]Stat{}
	for _, s := range got {
		byPod[s.PodUID] = s
	}
	s := byPod["1b2c3d4e-0000-1111-2222-333344445555"]
	want := Stat{PodUID: s.PodUID, ContainerID: id, Usage: 100663296, WorkingSet: 100663296 - 33554432, Limit: 134217728,
		Peak: 130023424, OOMKills: 2, MaxEvents: 12, PressureSomeUsec: 4200, PressureFullUsec: 900}
	if s != want {
		t.Fatalf("systemd cgroup parsed wrong:\n got %+v\nwant %+v", s, want)
	}
	if u := byPod["9b2c3d4e-0000-1111-2222-333344445555"]; u.ContainerID != id || u.Limit != 0 || u.WorkingSet != 1048576 || u.Peak != 0 {
		t.Fatalf("cgroupfs cgroup parsed wrong: %+v", u)
	}
	if k := byPod["5b2c3d4e-0000-1111-2222-333344445555"]; k.OOMKills != 2 {
		t.Fatalf("kubelet.slice cgroup parsed wrong: %+v", k)
	}
}

func TestScanV1(t *testing.T) {
	root := t.TempDir()
	mem := filepath.Join(root, "memory")
	files(t, mem, map[string]string{"memory.usage_in_bytes": "0\n"})
	files(t, filepath.Join(mem, "kubepods/burstable/pod1b2c3d4e-0000-1111-2222-333344445555", id), map[string]string{
		"memory.usage_in_bytes":     "100663296\n",
		"memory.limit_in_bytes":     "134217728\n",
		"memory.max_usage_in_bytes": "130023424\n",
		"memory.stat":               "cache 40000000\nrss 60000000\ninactive_file 1\ntotal_inactive_file 33554432\n",
		"memory.failcnt":            "12\n",
		"memory.oom_control":        "oom_kill_disable 0\nunder_oom 0\noom_kill 2\n",
		"tasks":                     "1\n",
	})
	files(t, filepath.Join(mem, "kubepods/besteffort/pod9b2c3d4e-0000-1111-2222-333344445555", id), map[string]string{
		"memory.usage_in_bytes": "4096\n", "memory.limit_in_bytes": "9223372036854771712\n",
	})
	os.MkdirAll(filepath.Join(root, "cpu,cpuacct/kubepods"), 0o755)

	got, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 container cgroups, got %d: %+v", len(got), got)
	}
	byPod := map[string]Stat{}
	for _, s := range got {
		byPod[s.PodUID] = s
	}
	s := byPod["1b2c3d4e-0000-1111-2222-333344445555"]
	if s.WorkingSet != 100663296-33554432 || s.Limit != 134217728 || s.Peak != 130023424 || s.OOMKills != 2 || s.MaxEvents != 12 {
		t.Fatalf("v1 cgroup parsed wrong: %+v", s)
	}
	if u := byPod["9b2c3d4e-0000-1111-2222-333344445555"]; u.Limit != 0 {
		t.Fatalf("v1 unlimited read as a limit: %+v", u)
	}
}
