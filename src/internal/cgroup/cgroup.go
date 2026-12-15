// Package cgroup reads memory counters for Kubernetes containers from a cgroup v2 hierarchy, or from the memory
// controller of a cgroup v1 one (Amazon Linux 2, RHEL 8).
//
// The kubelet lays containers out under kubepods, either systemd-style
// (kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod<uid>.slice/cri-containerd-<id>.scope) or
// cgroupfs-style (kubepods/burstable/pod<uid>/<id>). Both carry the pod UID and the 64-hex container ID in
// the path, which is all this package needs.
package cgroup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Stat is one container's memory state. Counters (OOMKills, MaxEvents, HighEvents, Pressure*) are cumulative
// since the container started; the rest are readings.
type Stat struct {
	PodUID      string
	ContainerID string
	// Bytes in use, and the working set the kubelet evicts and OOM-ranks on: usage less inactive file cache.
	Usage, WorkingSet uint64
	// limits.memory as the kernel enforces it; 0 when unlimited.
	Limit uint64
	// High-water mark of usage (memory.peak, kernel 5.19+, cgroup v1 max_usage_in_bytes); 0 when not exposed.
	Peak uint64
	// From memory.events: oom_kill counts processes the OOM killer took, max the times usage hit the limit,
	// high the times it passed memory.high. v1 has no high; max comes from memory.failcnt.
	OOMKills, MaxEvents, HighEvents uint64
	// Cumulative stall time from memory.pressure (PSI): some = at least one task waited on memory, full = all
	// did. Zero when the kernel runs with PSI off.
	PressureSomeUsec, PressureFullUsec uint64
}

// unlimited is the v1 "no limit" value: the page-rounded max int64, larger than any real machine.
const unlimited = 1 << 62

// Scan returns a Stat for every container cgroup under root. Only kubepods trees are read: kubepods* at the top,
// or one level down when the kubelet runs in its own slice (kind: kubelet.slice/kubelet-kubepods.slice).
// A v1 root (no cgroup.controllers) is read through its memory mount, which has the same kubepods layout.
func Scan(root string) ([]Stat, error) {
	root, v1 := v1Memory(root)
	var out []Stat
	top, err := dirs(root)
	if err != nil {
		return nil, err
	}
	var buf [1024]byte
	for _, n := range top {
		switch {
		case strings.HasPrefix(n, "kubepods"):
			if err := walk(filepath.Join(root, n), "", v1, &out, &buf); err != nil {
				return nil, err
			}
		case strings.Contains(n, "kube"):
			sub, err := dirs(filepath.Join(root, n))
			if err != nil {
				return nil, err
			}
			for _, m := range sub {
				if strings.Contains(m, "kubepods") {
					if err := walk(filepath.Join(root, n, m), "", v1, &out, &buf); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return out, nil
}

// walk descends QoS slices until a pod directory names the pod UID, then reads each container below it,
// relative to the open pod directory so the kernel does not resolve the full path per container.
func walk(dir, uid string, v1 bool, out *[]Stat, buf *[1024]byte) error {
	d, names, err := list(dir)
	if err != nil || d == nil {
		return err
	}
	defer d.Close()
	for _, n := range names {
		if uid == "" {
			if err := walk(dir+"/"+n, podUID(n), v1, out, buf); err != nil {
				return err
			}
			continue
		}
		id := containerID(n)
		if id == "" {
			continue
		}
		s, err := read(int(d.Fd()), n, v1, buf)
		if os.IsNotExist(err) {
			continue // the container left between listing and reading
		}
		if err != nil {
			return err
		}
		s.PodUID, s.ContainerID = uid, id
		*out = append(*out, s)
	}
	return nil
}

func v1Memory(root string) (string, bool) {
	if _, err := os.Stat(filepath.Join(root, "cgroup.controllers")); err == nil {
		return root, false
	}
	if _, err := os.Stat(filepath.Join(root, "memory", "memory.usage_in_bytes")); err == nil {
		return filepath.Join(root, "memory"), true
	}
	return root, false
}

// read fills a Stat from one container directory. The usage file is required (its absence means the container
// left); every other file is optional, so an older kernel that lacks memory.peak still reports.
func read(dirfd int, dir string, v1 bool, buf *[1024]byte) (Stat, error) {
	var s Stat
	usage, limit, peak := "memory.current", "memory.max", "memory.peak"
	if v1 {
		usage, limit, peak = "memory.usage_in_bytes", "memory.limit_in_bytes", "memory.max_usage_in_bytes"
	}
	b, err := readSmall(dirfd, dir, usage, buf)
	if err != nil {
		return s, err
	}
	s.Usage = atou(b)
	if b, err := readSmall(dirfd, dir, limit, buf); err == nil {
		if s.Limit = atou(b); s.Limit >= unlimited { // v2 writes "max", which atou reads as 0
			s.Limit = 0
		}
	}
	if b, err := readSmall(dirfd, dir, peak, buf); err == nil {
		s.Peak = atou(b)
	}
	inactive := []byte("inactive_file ")
	if v1 {
		inactive = []byte("total_inactive_file ")
	}
	if b, err := readSmall(dirfd, dir, "memory.stat", buf); err == nil {
		if v, ok := field(b, inactive); ok && v < s.Usage {
			s.WorkingSet = s.Usage - v
		} else {
			s.WorkingSet = s.Usage
		}
	} else {
		s.WorkingSet = s.Usage
	}
	if v1 {
		if b, err := readSmall(dirfd, dir, "memory.failcnt", buf); err == nil {
			s.MaxEvents = atou(b)
		}
		if b, err := readSmall(dirfd, dir, "memory.oom_control", buf); err == nil {
			s.OOMKills, _ = field(b, []byte("oom_kill "))
		}
		return s, nil
	}
	if b, err := readSmall(dirfd, dir, "memory.events", buf); err == nil {
		s.OOMKills, _ = field(b, []byte("oom_kill "))
		s.MaxEvents, _ = field(b, []byte("max "))
		s.HighEvents, _ = field(b, []byte("high "))
	}
	readPressure(dirfd, dir, buf, &s)
	return s, nil
}

// field returns the number after key at the start of a line in a flat-keyed cgroup file such as memory.stat.
func field(b, key []byte) (uint64, bool) {
	for len(b) > 0 {
		var line []byte
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			line, b = b, nil
		}
		if bytes.HasPrefix(line, key) {
			return atou(line[len(key):]), true
		}
	}
	return 0, false
}

var totalKey = []byte("total=") // package level: a literal here allocates per line

// readPressure takes the total= field of the some and full lines of a memory.pressure file. Any error leaves the
// totals at zero: PSI is a kernel option (psi=0, CONFIG_PSI off) and its absence must not hide OOM kills.
func readPressure(dirfd int, dir string, buf *[1024]byte, s *Stat) {
	fd, err := openRel(dirfd, dir, "memory.pressure", buf)
	if err != nil {
		return
	}
	n, err := unix.Read(fd, buf[:])
	unix.Close(fd)
	if err != nil {
		return
	}
	for b := buf[:n]; len(b) > 0; {
		var line []byte
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, b = b[:i], b[i+1:]
		} else {
			line, b = b, nil
		}
		kind, rest, _ := bytes.Cut(line, []byte{' '})
		_, total, ok := bytes.Cut(rest, totalKey)
		if !ok {
			continue
		}
		switch string(kind) {
		case "some":
			s.PressureSomeUsec = atou(total)
		case "full":
			s.PressureFullUsec = atou(total)
		}
	}
}

func dirs(dir string) ([]string, error) {
	d, names, err := list(dir)
	if d != nil {
		d.Close()
	}
	return names, err
}

// list opens dir and returns it with its child cgroups. Readdirnames skips the per-entry stat; cgroup interface
// files are told apart by their controller prefix (cpu.stat, memory.max, ...). A vanished directory returns nil,
// and so does a file the prefix list missed (a newer kernel's controller): one unknown name must not end the scan.
func list(dir string) (*os.File, []string, error) {
	d, err := os.Open(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		d.Close()
		if errors.Is(err, syscall.ENOTDIR) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	out := names[:0]
	for _, n := range names {
		if !isInterfaceFile(n) {
			out = append(out, n)
		}
	}
	return d, out, nil
}

func isInterfaceFile(n string) bool {
	ctrl, _, ok := strings.Cut(n, ".")
	if !ok {
		return false
	}
	switch ctrl {
	case "cgroup", "cpu", "cpuacct", "cpuset", "io", "memory", "pids", "hugetlb", "rdma", "misc", "dmem":
		return true
	}
	return false
}

// podUID finds pod<uid> in a cgroup name, with - (cgroupfs) or _ (systemd) separators, and returns it dashed.
func podUID(name string) string {
	for i := strings.Index(name, "pod"); i >= 0; {
		if u := name[i+3:]; len(u) >= 36 && isUID(u[:36]) {
			return strings.ReplaceAll(u[:36], "_", "-")
		}
		j := strings.Index(name[i+3:], "pod")
		if j < 0 {
			break
		}
		i += 3 + j
	}
	return ""
}

func isUID(u string) bool {
	for i := 0; i < 36; i++ {
		c := u[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' && c != '_' {
				return false
			}
		} else if !isHex(c) {
			return false
		}
	}
	return true
}

// containerID takes the 64-hex ID from cri-containerd-<id>.scope, crio-<id>.scope or a bare <id>.
func containerID(name string) string {
	name = strings.TrimSuffix(name, ".scope")
	if len(name) < 64 {
		return ""
	}
	id := name[len(name)-64:]
	if len(name) > 64 && name[len(name)-65] != '-' {
		return ""
	}
	for i := 0; i < 64; i++ {
		if !isHex(id[i]) {
			return ""
		}
	}
	return id
}

func isHex(c byte) bool { return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' }

func atou(b []byte) uint64 {
	var n uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + uint64(c-'0')
	}
	return n
}

// readSmall reads a cgroup file (well under 1 KiB) into buf with raw syscalls: no *os.File per read.
func readSmall(dirfd int, dir, file string, buf *[1024]byte) ([]byte, error) {
	fd, err := openRel(dirfd, dir, file, buf)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir + "/" + file, Err: err}
	}
	n, err := unix.Read(fd, buf[:])
	unix.Close(fd)
	if err != nil {
		return nil, &os.PathError{Op: "read", Path: dir + "/" + file, Err: err}
	}
	return buf[:n], nil
}

// openRel opens dir/file below dirfd. The NUL-terminated path is built in buf, which the caller reuses for the
// file's contents once the kernel has the path: unix.Openat would allocate a copy of the path per call, and a
// scan opens two files per container.
func openRel(dirfd int, dir, file string, buf *[1024]byte) (int, error) {
	if len(dir)+len(file)+2 > len(buf) {
		return -1, unix.ENAMETOOLONG
	}
	n := copy(buf[:], dir)
	buf[n] = '/'
	n += 1 + copy(buf[n+1:], file)
	buf[n] = 0
	for {
		fd, _, e := unix.Syscall6(unix.SYS_OPENAT, uintptr(dirfd), uintptr(unsafe.Pointer(&buf[0])), uintptr(unix.O_RDONLY|unix.O_CLOEXEC), 0, 0, 0)
		if e == unix.EINTR {
			continue
		}
		if e != 0 {
			return -1, e
		}
		return int(fd), nil
	}
}
