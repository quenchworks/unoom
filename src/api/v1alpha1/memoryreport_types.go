package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

// MemoryReportResource is the plural resource the dynamic client addresses.
var MemoryReportResource = GroupVersion.WithResource("memoryreports")

// MemoryReport is memory against limits.memory for one workload over the operator's window. It has no spec: the
// operator writes the status and nothing reads a desired state.
type MemoryReport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Status            MemoryReportStatus `json:"status,omitempty"`
}

// MemoryReportStatus is the measurement and what to do about it.
type MemoryReportStatus struct {
	Workload WorkloadRef `json:"workload"`
	// Window is how much history the numbers cover, e.g. "1h0m0s".
	Window string `json:"window"`
	// Updated is when the operator last wrote this status (RFC 3339).
	Updated string `json:"updated"`
	// OOMKills is every OOM kill of the workload's containers inside the window.
	OOMKills uint64 `json:"oomKills"`
	// Used is the worst container's peak working set as a share of its limit, as a percentage, for kubectl get.
	Used           string            `json:"used"`
	Recommendation string            `json:"recommendation"`
	Containers     []ContainerStatus `json:"containers"`
	// Threshold is the share of limits.memory at which a container counts as living at its limit, and
	// ThresholdSource where it came from: "pod", "namespace" or "flag" (--threshold).
	Threshold       float64 `json:"threshold,omitempty"`
	ThresholdSource string  `json:"thresholdSource,omitempty"`
	// LastAction is the operator's last change to the workload, if it made one.
	LastAction *Action `json:"lastAction,omitempty"`
	// ProposedPatch is the JSON patch the operator would apply if the workload carried raise-memory-limit=true;
	// empty when nothing would change or the workload has opted in.
	ProposedPatch string `json:"proposedPatch,omitempty"`
}

// WorkloadRef names the workload a report covers.
type WorkloadRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ContainerStatus is one container summed across all of the workload's pods.
type ContainerStatus struct {
	Name         string `json:"name"`
	Pods         int    `json:"pods"`
	RequestBytes int64  `json:"requestBytes"`
	LimitBytes   int64  `json:"limitBytes"`
	// PeakBytes is the highest working set any pod reached in the window.
	PeakBytes int64 `json:"peakBytes"`
	// UsedRatio is PeakBytes over LimitBytes; 0 without a limit.
	UsedRatio float64 `json:"usedRatio"`
	// OOMKills counts kills in the window: restarts whose last state is OOMKilled, and kernel oom_kill events
	// that took a child process while the container lived on.
	OOMKills uint64 `json:"oomKills"`
	// LimitHits counts the times usage reached the limit and the kernel reclaimed to stay under it.
	LimitHits uint64 `json:"limitHits"`
	// MemoryPressureSome and MemoryPressureFull are the share of wall time, 0..1, in which at least one task
	// (some) or every task (full) of a pod waited on memory, from PSI. 0 when the node runs with PSI off.
	MemoryPressureSome float64 `json:"memoryPressureSome"`
	MemoryPressureFull float64 `json:"memoryPressureFull"`
	// SuggestedLimit is the limit the operator would raise to, as a quantity; empty when none is needed.
	SuggestedLimit string `json:"suggestedLimit,omitempty"`
	Recommendation string `json:"recommendation"`
}

// Action records a change the operator made.
type Action struct {
	Time    string `json:"time"`
	Message string `json:"message"`
}
