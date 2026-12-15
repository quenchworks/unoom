// Package v1alpha1 is the unoom.quench-works.com/v1alpha1 API: the MemoryReport the operator keeps per workload
// and the annotations that steer it. charts/unoom/crds holds the CustomResourceDefinition; keep the two in step.
package v1alpha1

// Group is the API group of every unoom resource.
const Group = "unoom.quench-works.com"

// RaiseMemoryLimitAnnotation opts a Deployment, StatefulSet or DaemonSet into having limits.memory raised by the
// operator's raise factor, one step per judgement, while a container is OOM killed or lives at its limit.
// unoom never removes a memory limit: without one, a leak takes the node instead of the container.
const RaiseMemoryLimitAnnotation = Group + "/raise-memory-limit"

// RaisedMemoryLimitsAnnotation is where the operator keeps each container's first limit, as a JSON map of
// container name to quantity, so a restore can put it back.
const RaisedMemoryLimitsAnnotation = Group + "/raised-memory-limits"

// RestoreAnnotation set to "true" on a workload the operator changed puts the first limits back and drops the
// opt-in, so the operator leaves it alone afterwards.
const RestoreAnnotation = Group + "/restore"

// MaxMemoryLimitAnnotation caps the raises, as a quantity such as 2Gi, on the workload or its Namespace.
const MaxMemoryLimitAnnotation = Group + "/max-memory-limit"

// ExcludeContainersAnnotation lists, comma separated, containers the operator reports on but never changes, such
// as an injected service-mesh sidecar. Set on a Namespace it covers every workload there that does not set it.
const ExcludeContainersAnnotation = Group + "/exclude-containers"

// ThresholdAnnotation sets, through a workload's pod template, the share of limits.memory (0 < t <= 1, default
// the operator's --threshold) at which a container counts as living at its limit.
const ThresholdAnnotation = Group + "/threshold"

// KindLabel on a MemoryReport names the kind of workload it covers.
const KindLabel = Group + "/kind"
