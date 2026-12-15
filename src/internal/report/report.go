// Package report is the JSON the agent serves on /report and the operator reads.
package report

import "time"

// Node is one agent's view of its node at one moment.
type Node struct {
	Node       string      `json:"node"`
	Time       time.Time   `json:"time"`
	Containers []Container `json:"containers"`
}

// Container carries readings and cumulative counters; the operator turns two samples into a change.
type Container struct {
	Namespace   string `json:"namespace"`
	Pod         string `json:"pod"`
	PodUID      string `json:"podUID"`
	Container   string `json:"container"`
	ContainerID string `json:"containerID"`
	// OwnerKind and OwnerName are the pod's controller (ReplicaSet, StatefulSet, ...); empty for a bare pod.
	OwnerKind string `json:"ownerKind,omitempty"`
	OwnerName string `json:"ownerName,omitempty"`
	// Threshold is the pod's threshold annotation as written, set through the workload's pod template; the
	// operator validates it.
	Threshold string `json:"threshold,omitempty"`
	// From the pod spec, in bytes; 0 when unset.
	RequestBytes int64 `json:"requestBytes"`
	LimitBytes   int64 `json:"limitBytes"`
	// Restarts and the last termination reason come from pod status: a container the OOM killer ended is
	// replaced by a new cgroup, so its oom_kill counter starts over, and only the pod status remembers.
	Restarts       int32  `json:"restarts"`
	LastTerminated string `json:"lastTerminated,omitempty"`

	WorkingSet uint64 `json:"workingSet"`
	Usage      uint64 `json:"usage"`
	Peak       uint64 `json:"peak,omitempty"`
	OOMKills   uint64 `json:"oomKills"`
	MaxEvents  uint64 `json:"maxEvents"`
	HighEvents uint64 `json:"highEvents,omitempty"`
	// From memory.pressure; 0 when the node runs with PSI off.
	PressureSomeUsec uint64 `json:"pressureSomeUsec,omitempty"`
	PressureFullUsec uint64 `json:"pressureFullUsec,omitempty"`
}
