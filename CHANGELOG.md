# Changelog

What changed in each release, newest first. Versions are MAJOR.MINOR.YYYYMMDDNN; a minor can ship more
than once in a day, and each line names the issue that tracked it. What comes next is in [ROADMAP.md](ROADMAP.md).

## 1.1 (2026-12-23)

- **One raise per real shortage.** A pod still running with the old limit during a rollout no longer triggers
  another raise when it is OOM killed. A raise is judged only on pods that had at least the current limit
  (#8).
- **Chart.** The operator polls only unoom's own agents, also when another tool shares the Helm release.

## 1.1 (2026-12-16)

- **Init containers.** An init container OOM killed during start-up is measured, reported and, when the workload
  opts in, raised in its template; restore puts it back. The policy export and the chart's admission warning
  cover init containers too. A running pod's init containers have finished, so they are not resized (#3).

## 1.0 (2026-12-16)

- **`unoom top`.** OOM kills from pod status and working set against `limits.memory` from each kubelet's
  cAdvisor, ranked, with nothing installed (#1).
- **Agent.** A DaemonSet reads every container's memory from cgroup v2 or v1 (working set, limit, peak,
  `oom_kill`, limit hits, PSI) and joins it with the pod's limits, restarts and last termination reason (#1).
- **Operator.** A MemoryReport per workload over a one hour window, Events, metrics, OTLP and Alertmanager
  alerts. A container is short of memory when it was OOM killed in the window or peaked at 90% of its limit (#1).
- **Opt-in raises.** `raise-memory-limit=true` raises `limits.memory` by 1.5 or to the peak plus 25%, capped
  by `max-memory-limit`; a request equal to the limit moves with it; bare Pods and Jobs are resized in place;
  `restore=true` puts the first limit back. unoom never removes a memory limit and leaves VPA-managed workloads
  alone (#1).
- **Policy export.** `unoom policy --format vap|kyverno|gatekeeper` keeps a raised limit from going back down;
  the chart's `operator.admissionWarning` warns on applies below a measured peak (#1).
- **Chart.** CRD, RBAC, agent and operator, `helm test`, ServiceMonitor, PrometheusRule, Grafana dashboard and a
  values schema (#1).
