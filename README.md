# unoom

**English** · [العربية](README.ar.md) · [Español](README.es.md)

<p align="center">
  <a href="https://github.com/quenchworks/unoom/actions/workflows/ci.yml"><img src="https://github.com/quenchworks/unoom/actions/workflows/ci.yml/badge.svg" alt="ci"></a>
  <a href="https://quench-works.com/images/unoom"><img src="https://img.shields.io/badge/image-ghcr.io%2Fquenchworks-black" alt="image"></a>
  <a href="https://quench-works.com/charts/unoom"><img src="https://img.shields.io/badge/helm-chart-black" alt="Helm chart"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-black" alt="MIT"></a>
</p>

unoom finds Kubernetes containers that their memory limit is killing, or is about to kill, tells you which workloads they belong to, and, where you opt in, raises the limit.

When a container's memory reaches `limits.memory`, the kernel reclaims what it can and then the OOM killer ends a process. The pod restarts with `OOMKilled` in its last state, the restart count goes up, and the next spike does it again. The kernel counts every kill and every time usage hit the limit; unoom reads those counters with the working set and its peak, joins them with the pods that own them, and turns them into a per-workload answer: killed or close to it, how close, and the limit that would fit.

It is the memory half of [unthrottle](https://github.com/quenchworks/unthrottle), which does the same for CPU limits, and part of the [QuenchWorks](https://quench-works.com) tools.

## How it works

<p align="center"><img src=".github/assets/architecture.svg" alt="Architecture: an agent DaemonSet reads memory.current, memory.stat, memory.max, memory.peak, memory.events and memory.pressure from cgroup v2 (or v1) on every node; the operator judges each workload over a one hour window, writes MemoryReports and Events, raises opted-in limits, and feeds Prometheus, Grafana, Alertmanager and OTLP." width="860"></p>

<p align="center"><img src=".github/assets/flow.svg" alt="Flow: measure, judge, report, opt in, raise, keep." width="860"></p>

- **agent**, one per node: reads each container cgroup's usage, working set (usage less inactive file cache, what the kubelet evicts on), limit, peak, `oom_kill` and `max` events and memory PSI, read-only and unprivileged, and joins them with the pod's limits, restart count and last termination reason. Serves Prometheus `/metrics` and a JSON `/report`.
- **operator**, one replica by default (`operator.replicas: 2` or more elects a leader through a Lease): collects every agent's report, rolls containers up to their Deployment, StatefulSet, DaemonSet or Job, and judges each container over a sliding window (1 hour by default). A new leader seeds its window from the MemoryReports.

A container with a memory limit counts as **short of memory** when it was OOM killed inside the window, or its peak working set reached 90% of the limit. An OOM kill is a restart whose last state is `OOMKilled`, or a kernel `oom_kill` that took a child process while the container lived on. Each report gives the peak, the share of the limit it used, the kills, how often usage hit the limit, PSI, and a **suggested limit**: 1.5 times the current one, or the peak plus 25%, whichever is more.

unoom never removes a memory limit. A container without one is reported (and an OOM kill without one means the node ran out), but there is nothing to raise.

## Install

```bash
helm install unoom oci://ghcr.io/quenchworks/charts/unoom -n unoom-system --create-namespace
kubectl get memoryreports -A
```

```
NAMESPACE   NAME              KIND         WORKLOAD   OOMKILLS   USED   RECOMMENDATION                  UPDATED
shop        deployment-api    Deployment   api        3          100%   raise limits.memory: app        20s
shop        deployment-web    Deployment   web        0          94%    raise limits.memory: app        20s
shop        deployment-cart   Deployment   cart       0          41%    memory limit set, room to spare 20s
```

Nothing changes until a workload opts in:

```bash
kubectl annotate deploy/api unoom.quench-works.com/raise-memory-limit=true
kubectl annotate deploy/api unoom.quench-works.com/max-memory-limit=2Gi   # optional cap
# later, to put the first limit back and leave the workload alone:
kubectl annotate deploy/api unoom.quench-works.com/restore=true
```

The operator raises `limits.memory` one step per judgement while the container stays short, and keeps the first limit in `unoom.quench-works.com/raised-memory-limits` for `restore`. A request equal to the limit moves with it, so a Guaranteed pod stays Guaranteed; a lower request stays where it is. A bare Pod or a Job, which cannot take a template change, is raised through the resize subresource (Kubernetes 1.33+). Annotating a Namespace opts in every workload there that does not set the key itself. `unoom.quench-works.com/exclude-containers: istio-proxy` keeps a sidecar out, and `unoom.quench-works.com/threshold: "0.8"` on a Namespace or a pod template changes the 90%. A workload a VerticalPodAutoscaler manages (Auto or Recreate) is left to the VPA.

Without the opt-in, each report carries `proposedPatch`: the JSON patch the operator would apply.

`unoom top` gives the same picture with nothing installed, from pod status and each kubelet's cAdvisor metrics:

```bash
go install github.com/quenchworks/unoom/src/cmd/unoom@latest
unoom top -n shop
# NAMESPACE  POD                     CONTAINER  OOM     RESTARTS  WORKING SET  LIMIT  USED
# shop       leaky-688b7c545-9w59v   app        killed  1         1Mi          64Mi   3%
# shop       steady-98847f57c-6wjm6  app                0         2Mi          128Mi  2%
```

### Keep a raised limit up

<p align="center"><img src=".github/assets/policy.svg" alt="Policy: unoom policy lists the raised workloads and prints the same CEL check as a ValidatingAdmissionPolicy, a Kyverno ValidatingPolicy or a Gatekeeper ConstraintTemplate; the next deploy that sets the limit below the raised value is denied, warned or audited." width="860"></p>

```bash
unoom policy --action Deny | kubectl apply -f -
# ... denied request: unoom raised limits.memory on app in Deployment/shop/api because the lower limit was OOM killed; keep it at or above 100663296 bytes
```

`--format kyverno` prints a `policies.kyverno.io/v1` ValidatingPolicy (Kyverno 1.20+); `--format gatekeeper` prints a ConstraintTemplate on the CEL engine and its Constraint (Gatekeeper 3.16+, `--action Audit` becomes `dryrun`). A higher limit, other containers and other workloads pass. `operator.admissionWarning: true` in the chart adds a warning (never a denial) for any apply that sets a limit below the peak a MemoryReport measured.

## Telemetry

| Where | What |
|---|---|
| Prometheus | `unoom_memory_*` per container from each agent, `unoom_workload_*` gauges from the operator, and `unoom_build_info` from both. `serviceMonitor.enabled=true` scrapes both. |
| Grafana | `grafanaDashboard.enabled=true` ships a dashboard ConfigMap: containers short of memory beside their threshold, the most OOM killed, peak against the limit, and memory PSI. |
| PrometheusRule | `prometheusRule.enabled=true` adds `MemoryLimitOOMKilled` and `MemoryLimitNear` on the operator's own judgement (`unoom_workload_at_limit`), plus `UnoomAgentMissing` and `UnoomOperatorDown`. |
| Alertmanager | `operator.alertmanagerURL` makes the operator post the same two alerts itself. |
| OpenTelemetry | `otlpEndpoint` pushes the same metrics over OTLP/HTTP. |
| Kubernetes Events | `OOMKilled` or `MemoryAtLimit` when a workload becomes short of memory, `MemoryLimitRaised` and `MemoryLimitRestored` when the operator acts. |

## Configuration

| Value | Default | Meaning |
|---|---|---|
| `operator.window` | `1h` | History a judgement uses; OOM kills and peaks inside it count |
| `operator.threshold` | `0.9` | Share of `limits.memory` a peak must reach to count as living at the limit |
| `operator.raiseFactor` | `1.5` | Multiplier per raise |
| `operator.headroom` | `0.25` | A raise also covers the peak plus this share |
| `operator.remediate` | `true` | Grant patch rights for opt-in raises |
| `operator.namespaces` / `excludeNamespaces` | `[]` | Namespace filter |
| `operator.namespaceSelector` | `""` | Only namespaces whose labels match |
| `agent.cgroupRoot` | `/sys/fs/cgroup` | cgroup mount on the node (v2, or the v1 hierarchy root) |

The full list is in [charts/unoom/values.yaml](charts/unoom/values.yaml). The agent listens on 9820 and the operator on 9821, so unoom and unthrottle can share a node.

## Requirements

Kubernetes 1.25 or newer (1.33+ to raise bare Pods and Jobs in place, 1.30+ for the admission policies). Nodes on cgroup v2 or v1, amd64 or arm64, containerd or CRI-O. On v1 the agent reads the memory controller (`failcnt` for limit hits, `oom_control` for kills) and the PSI fields stay empty; `memory.peak` needs kernel 5.19+ on v2, and without it the peak is the highest working set the agent sampled.

## Develop

```bash
make help        # every target
make check       # gofmt, vet, tests, CVE scan, chart lint
make e2e         # kind cluster, install, OOM kill sample pods, wait for reports, raises, restore and the policy
make kind-down
```

```
go.mod                   module github.com/quenchworks/unoom
src/cmd/unoom            entrypoint
src/api/v1alpha1         MemoryReport types and annotations
src/internal/agent       per-node sampler and HTTP server
src/internal/cgroup      cgroup v2 and v1 walker, memory file parsers
src/internal/operator    window, judgement, reports, raises and restore
src/internal/policy      unoom policy: ValidatingAdmissionPolicy, Kyverno and Gatekeeper export
src/internal/telemetry   Prometheus text, OTLP/HTTP, Alertmanager
src/internal/top         unoom top: cAdvisor sampling through the node proxy
charts/unoom             Helm chart, CRD in crds/
examples/                a Deployment that is OOM killed on every start
hack/                    e2e assertions, release version counter
```

## Roadmap

See [ROADMAP.md](ROADMAP.md) for what comes next and [CHANGELOG.md](CHANGELOG.md) for what each release changed.

## License

[MIT](LICENSE)
