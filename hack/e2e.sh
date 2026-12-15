#!/usr/bin/env bash
# Waits for the operator to report the sample Deployment as OOM killed and raise its memory limit, then for the
# raise to be restored, for a Deployment in a namespace annotated raise-memory-limit to be raised without an
# annotation of its own, and for a bare pod to be resized in place. A report-only Deployment keeps its limit,
# carries the proposed patch and draws the admission warning. Last, a restarted operator has to seed its window
# from that report.
set -euo pipefail
deadline=$((SECONDS + ${E2E_TIMEOUT:-600}))
ns=unoom-system
diag() {
  set +e
  kubectl get pods -A -o wide
  for c in agent operator; do echo "=== $c logs"; kubectl -n $ns logs -l app.kubernetes.io/component=$c --tail=80; done
  kubectl get memoryreports -A -o yaml | head -200
}
fail() { echo "$1"; diag; exit 1; }
limit() { kubectl ${2:+-n $2} get deploy "$1" -o jsonpath='{.spec.template.spec.containers[0].resources.limits.memory}'; }
request() { kubectl get deploy "$1" -o jsonpath='{.spec.template.spec.containers[0].resources.requests.memory}'; }
sed -e 's/name: leak$/name: leak-watch/' -e 's/app: leak }/app: leak-watch }/g' -e '/raise-memory-limit: "true"/d' \
  examples/oom-deployment.yaml | kubectl apply -f -
# a bare pod cannot take a template change: raising resizes it in place. RestartContainer on memory lets the
# restore shrink the limit again.
kubectl apply -f - <<'POD'
apiVersion: v1
kind: Pod
metadata:
  name: leak-pod
  annotations: { unoom.quench-works.com/raise-memory-limit: "true" }
spec:
  containers:
    - name: leak
      image: ghcr.io/quenchworks/images/busybox@sha256:5c357f5a8445ac363c19e994059a1bc2b5a3c060ca3a37eda53a95ffd9eb295b
      command: ["sh", "-c", "dd if=/dev/zero of=/dev/null bs=70M count=1 && exec sleep 3600"]
      resizePolicy: [{ resourceName: memory, restartPolicy: RestartContainer }]
      resources: { requests: { memory: 32Mi }, limits: { memory: 64Mi } }
POD
# an init container OOM killed during start-up holds the pod in Init until its own limit is raised
kubectl apply -f - <<'INIT'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: leak-init
  annotations: { unoom.quench-works.com/raise-memory-limit: "true" }
spec:
  selector: { matchLabels: { app: leak-init } }
  template:
    metadata: { labels: { app: leak-init } }
    spec:
      initContainers:
        - name: migrate
          image: ghcr.io/quenchworks/images/busybox@sha256:5c357f5a8445ac363c19e994059a1bc2b5a3c060ca3a37eda53a95ffd9eb295b
          command: ["sh", "-c", "dd if=/dev/zero of=/dev/null bs=70M count=1"]
          resources: { limits: { memory: 64Mi } }
      containers:
        - name: app
          image: ghcr.io/quenchworks/images/busybox@sha256:5c357f5a8445ac363c19e994059a1bc2b5a3c060ca3a37eda53a95ffd9eb295b
          command: ["sleep", "3600"]
          resources: { limits: { memory: 64Mi } }
INIT
kubectl create namespace optin --dry-run=client -o yaml | kubectl apply -f -
kubectl annotate --overwrite namespace optin unoom.quench-works.com/raise-memory-limit=true
sed -e '/raise-memory-limit: "true"/d' examples/oom-deployment.yaml | kubectl -n optin apply -f -

# 64Mi steps to 96Mi, where dd fits; a kill seen before the rollout finished can take one more step
until [[ " 96Mi 144Mi " == *" $(limit leak) "* ]]; do
  ((SECONDS < deadline)) || { kubectl get deploy leak -o yaml; fail "limit not raised"; }
  sleep 10
done
raised=$(limit leak)
[[ "$(request leak)" == 32Mi ]] || fail "a request below the limit moved: $(request leak)"
for reason in OOMKilled MemoryLimitRaised; do
  [[ -n "$(kubectl get events --field-selector reason=$reason,involvedObject.name=leak -o name)" ]] || fail "no $reason event"
done
kubectl rollout status deploy/leak --timeout=180s
kubectl annotate deploy leak unoom.quench-works.com/restore=true
until [[ "$(limit leak)" == 64Mi ]]; do
  ((SECONDS < deadline)) || { kubectl get deploy leak -o yaml; fail "restore did not put 64Mi back"; }
  sleep 10
done
[[ -z "$(kubectl get deploy leak -o jsonpath='{.metadata.annotations.unoom\.quench-works\.com/raised-memory-limits}')" ]] || fail "restore left its bookkeeping"
kubectl delete deploy leak --wait=false

initlimit() { kubectl get deploy leak-init -o jsonpath='{.spec.template.spec.initContainers[0].resources.limits.memory}'; }
until [[ " 96Mi 144Mi " == *" $(initlimit) "* ]]; do
  ((SECONDS < deadline)) || { kubectl get deploy leak-init -o yaml; fail "init container limit not raised"; }
  sleep 10
done
[[ "$(limit leak-init)" == 64Mi ]] || fail "the app container beside the init container was raised: $(limit leak-init)"
kubectl rollout status deploy/leak-init --timeout=180s
kubectl delete deploy leak-init --wait=false

until [[ " 96Mi 144Mi " == *" $(limit leak optin) "* ]]; do
  ((SECONDS < deadline)) || { kubectl -n optin get deploy leak -o yaml; fail "namespace opt-in did not raise the limit"; }
  sleep 10
done
# unoom policy keeps the raised limit up: lower is denied, the raised value passes
bin/unoom policy --action Deny | kubectl apply -f -
lower() { kubectl -n optin set resources deploy leak --limits=memory="$1" --dry-run=server 2>&1; }
until grep -q 'unoom raised limits.memory on leak in Deployment/optin/leak' <<<"$(lower 64Mi)"; do
  ((SECONDS < deadline)) || { lower 64Mi; fail "policy did not deny lowering the raised limit"; }
  sleep 3
done
! grep -q 'unoom raised' <<<"$(lower 1Gi)" || fail "policy denied a higher limit: $(lower 1Gi)"
kubectl delete validatingadmissionpolicybinding,validatingadmissionpolicy unoom-keep-memory-limits-up
kubectl delete namespace optin --wait=false

podlimit() { kubectl get pod leak-pod -o jsonpath="{.$1.containers[0].resources.limits.memory}{.$1.containerStatuses[0].resources.limits.memory}"; }
until [[ " 96Mi 144Mi " == *" $(podlimit spec) "* ]]; do
  ((SECONDS < deadline)) || { kubectl get pod leak-pod -o yaml; fail "running pod not resized"; }
  sleep 10
done
until [[ "$(podlimit status)" == "$(podlimit spec)" ]]; do
  ((SECONDS < deadline)) || { kubectl get pod leak-pod -o yaml; fail "kubelet did not apply the resize"; }
  sleep 5
done
kubectl delete pod leak-pod --wait=false

# report only: the limit stays, the report carries the kills and the patch it would apply
report() { kubectl get memoryreport deployment-leak-watch -o jsonpath="$1" 2>/dev/null; }
until [[ "$(report '{.status.oomKills}')" =~ ^[1-9] && -n "$(report '{.status.proposedPatch}')" ]]; do
  ((SECONDS < deadline)) || { kubectl get memoryreport deployment-leak-watch -o yaml; fail "report-only workload has no kills or proposal"; }
  sleep 10
done
[[ "$(limit leak-watch)" == 64Mi ]] || fail "report-only workload was changed: $(limit leak-watch)"
kubectl get memoryreports
# an apply below the OOM-killed limit draws the warning (the same value is a no-op kubectl never sends), one that raises it does not
warn() { kubectl set resources deploy leak-watch --limits=memory="$1" --dry-run=server 2>&1 >/dev/null; }
until grep -q 'unoom: leak.* set limits.memory below the peak' <<<"$(warn 60Mi)"; do
  ((SECONDS < deadline)) || { warn 60Mi; fail "no admission warning for the OOM-killed limit"; }
  sleep 5
done
[[ -z "$(warn 1Gi)" ]] || fail "admission warning for a raised limit: $(warn 1Gi)"

kubectl -n $ns rollout restart deploy -l app.kubernetes.io/component=operator
kubectl -n $ns rollout status deploy -l app.kubernetes.io/component=operator --timeout=120s
oplogs() { kubectl -n $ns logs -l app.kubernetes.io/component=operator --tail=-1; }
until grep -q '"msg":"seeded window","workloads":[1-9]' <<<"$(oplogs)"; do
  ((SECONDS < deadline)) || fail "restarted operator did not seed its window from MemoryReports"
  sleep 5
done
echo "e2e ok: OOM kill reported, limits.memory raised 64Mi to $raised (request kept 32Mi) and restored, an OOM-killed init container raised, namespace opt-in raised a limit, the policy denied lowering it, a running pod resized, report-only kept its limit with a proposed patch, admission warned on the OOM-killed limit, window seeded after a restart"
