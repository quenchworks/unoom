# unoom

[English](README.md) · **العربية** · [Español](README.es.md)

<p align="center">
  <a href="https://github.com/quenchworks/unoom/actions/workflows/ci.yml"><img src="https://github.com/quenchworks/unoom/actions/workflows/ci.yml/badge.svg" alt="ci"></a>
  <a href="https://quench-works.com/images/unoom"><img src="https://img.shields.io/badge/image-ghcr.io%2Fquenchworks-black" alt="الصورة"></a>
  <a href="https://quench-works.com/charts/unoom"><img src="https://img.shields.io/badge/helm-chart-black" alt="مخطط Helm"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-black" alt="MIT"></a>
</p>

يجد unoom حاويات Kubernetes التي يقتلها حد الذاكرة الخاص بها، أو يوشك على قتلها، ويخبرك بأحمال العمل التي تنتمي إليها، ويرفع الحد حيث توافق أنت على ذلك.

عندما تبلغ ذاكرة الحاوية `limits.memory` يستعيد النواة ما يمكنها استعادته، ثم ينهي OOM killer إحدى العمليات. يُعاد تشغيل الـ pod وحالته الأخيرة `OOMKilled`، ويرتفع عداد إعادة التشغيل، وتتكرر القصة مع الذروة التالية. تحصي النواة كل عملية قتل وكل مرة بلغ فيها الاستخدام الحد؛ يقرأ unoom هذه العدادات مع مجموعة العمل (working set) وذروتها، ويربطها بالـ pods التي تملكها، ويحولها إلى إجابة لكل حمل عمل: قُتل أو اقترب من ذلك، وكم اقترب، وما الحد الذي يتسع له.

إنه نصف الذاكرة من [unthrottle](https://github.com/quenchworks/unthrottle) الذي يفعل الشيء نفسه مع حدود المعالج، وجزء من أدوات [QuenchWorks](https://quench-works.com).

## كيف يعمل

<p align="center"><img src=".github/assets/architecture.svg" alt="البنية: وكيل DaemonSet يقرأ memory.current وmemory.stat وmemory.max وmemory.peak وmemory.events وmemory.pressure من cgroup v2 (أو v1) على كل عقدة؛ يحكم المشغّل على كل حمل عمل عبر نافذة مدتها ساعة، ويكتب MemoryReports والأحداث، ويرفع الحدود الموافق عليها، ويغذي Prometheus وGrafana وAlertmanager وOTLP." width="860"></p>

<p align="center"><img src=".github/assets/flow.svg" alt="التدفق: القياس، الحكم، التقرير، الموافقة، الرفع، الإبقاء." width="860"></p>

- **agent**، واحد لكل عقدة: يقرأ من كل cgroup حاوية الاستخدامَ ومجموعة العمل (الاستخدام ناقص ذاكرة الملفات غير النشطة، وهو ما يُخلي عليه الـ kubelet) والحدَّ والذروة وأحداث `oom_kill` و`max` وPSI الذاكرة، للقراءة فقط ودون صلاحيات، ويربطها بحدود الـ pod وعداد إعادة تشغيله وسبب انتهائه الأخير. يقدم `/metrics` لـ Prometheus و`/report` بصيغة JSON.
- **operator**، نسخة واحدة افتراضيا (`operator.replicas: 2` أو أكثر ينتخب قائدا عبر Lease): يجمع تقرير كل وكيل، ويضم الحاويات إلى الـ Deployment أو StatefulSet أو DaemonSet أو Job الخاص بها، ويحكم على كل حاوية عبر نافذة منزلقة (ساعة واحدة افتراضيا). يبذر القائد الجديد نافذته من الـ MemoryReports.

تُعد الحاوية ذات حد الذاكرة **ناقصة الذاكرة** عندما يقتلها OOM killer داخل النافذة، أو تبلغ ذروة مجموعة عملها 90% من الحد. القتل بسبب OOM هو إعادة تشغيل حالتها الأخيرة `OOMKilled`، أو `oom_kill` من النواة أنهى عملية فرعية بينما بقيت الحاوية حية. يعطي كل تقرير الذروة، ونسبة ما استُخدم من الحد، وعمليات القتل، وعدد مرات بلوغ الحد، وPSI، و**حدا مقترحا**: 1.5 ضعف الحالي، أو الذروة مضافا إليها 25%، أيهما أكبر.

لا يزيل unoom حد الذاكرة أبدا. الحاوية التي بلا حد تظهر في التقرير (والقتل بسبب OOM دون حد يعني أن العقدة نفدت ذاكرتها)، لكن لا شيء هناك ليُرفع.

## التثبيت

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

لا يتغير شيء حتى يوافق حمل العمل:

```bash
kubectl annotate deploy/api unoom.quench-works.com/raise-memory-limit=true
kubectl annotate deploy/api unoom.quench-works.com/max-memory-limit=2Gi   # سقف اختياري
# لاحقا، لإعادة الحد الأول وترك حمل العمل وشأنه:
kubectl annotate deploy/api unoom.quench-works.com/restore=true
```

يرفع المشغّل `limits.memory` خطوة واحدة في كل حكم ما دامت الحاوية ناقصة الذاكرة، ويحفظ الحد الأول في `unoom.quench-works.com/raised-memory-limits` من أجل `restore`. الطلب المساوي للحد يتحرك معه، فيبقى الـ pod من فئة Guaranteed كذلك؛ أما الطلب الأقل فيبقى مكانه. الـ Pod المنفرد أو الـ Job، اللذان لا يقبلان تغيير القالب، يُرفعان عبر المورد الفرعي resize (Kubernetes 1.33+). وضع التعليق على Namespace يوافق عن كل حمل عمل فيه لا يضبط المفتاح بنفسه. `unoom.quench-works.com/exclude-containers: istio-proxy` يستثني حاوية جانبية، و`unoom.quench-works.com/threshold: "0.8"` على Namespace أو قالب pod يغير نسبة 90%. حمل العمل الذي يديره VerticalPodAutoscaler (Auto أو Recreate) يُترك للـ VPA.

دون الموافقة، يحمل كل تقرير `proposedPatch`: رقعة JSON التي كان المشغّل سيطبقها.

يعطي `unoom top` الصورة نفسها دون تثبيت أي شيء، من حالة الـ pods ومقاييس cAdvisor في كل kubelet:

```bash
go install github.com/quenchworks/unoom/src/cmd/unoom@latest
unoom top -n shop
# NAMESPACE  POD                     CONTAINER  OOM     RESTARTS  WORKING SET  LIMIT  USED
# shop       leaky-688b7c545-9w59v   app        killed  1         1Mi          64Mi   3%
# shop       steady-98847f57c-6wjm6  app                0         2Mi          128Mi  2%
```

### إبقاء الحد المرفوع مرتفعا

<p align="center"><img src=".github/assets/policy.svg" alt="السياسة: يسرد unoom policy أحمال العمل المرفوعة ويطبع فحص CEL نفسه بصيغة ValidatingAdmissionPolicy أو ValidatingPolicy من Kyverno أو ConstraintTemplate من Gatekeeper؛ النشر التالي الذي يضع الحد دون القيمة المرفوعة يُرفض أو يُنبَّه عليه أو يُدقَّق." width="860"></p>

```bash
unoom policy --action Deny | kubectl apply -f -
# ... denied request: unoom raised limits.memory on app in Deployment/shop/api because the lower limit was OOM killed; keep it at or above 100663296 bytes
```

يطبع `--format kyverno` سياسة ValidatingPolicy من `policies.kyverno.io/v1` (Kyverno 1.20+)؛ ويطبع `--format gatekeeper` قالب ConstraintTemplate على محرك CEL مع الـ Constraint الخاص به (Gatekeeper 3.16+، ويصبح `--action Audit` هو `dryrun`). الحد الأعلى والحاويات الأخرى وأحمال العمل الأخرى تمر. `operator.admissionWarning: true` في المخطط يضيف تنبيها (لا رفضا أبدا) لأي تطبيق يضع حدا دون الذروة التي قاسها MemoryReport.

## القياس عن بعد

| أين | ماذا |
|---|---|
| Prometheus | `unoom_memory_*` لكل حاوية من كل وكيل، ومقاييس `unoom_workload_*` من المشغّل، و`unoom_build_info` من كليهما. `serviceMonitor.enabled=true` يجمع من الاثنين. |
| Grafana | `grafanaDashboard.enabled=true` يثبت ConfigMap للوحة: الحاويات ناقصة الذاكرة بجانب عتبتها، والأكثر قتلا بسبب OOM، والذروة مقابل الحد، وPSI الذاكرة. |
| PrometheusRule | `prometheusRule.enabled=true` يضيف `MemoryLimitOOMKilled` و`MemoryLimitNear` بناء على حكم المشغّل نفسه (`unoom_workload_at_limit`)، إضافة إلى `UnoomAgentMissing` و`UnoomOperatorDown`. |
| Alertmanager | `operator.alertmanagerURL` يجعل المشغّل يرسل التنبيهين أنفسهما بنفسه. |
| OpenTelemetry | `otlpEndpoint` يدفع المقاييس نفسها عبر OTLP/HTTP. |
| أحداث Kubernetes | `OOMKilled` أو `MemoryAtLimit` عندما يصبح حمل العمل ناقص الذاكرة، و`MemoryLimitRaised` و`MemoryLimitRestored` عندما يتصرف المشغّل. |

## الإعدادات

| القيمة | الافتراضي | المعنى |
|---|---|---|
| `operator.window` | `1h` | السجل الذي يستخدمه الحكم؛ تُحتسب عمليات القتل والذرى داخله |
| `operator.threshold` | `0.9` | نسبة `limits.memory` التي يجب أن تبلغها الذروة ليُعد الحمل عائشا عند الحد |
| `operator.raiseFactor` | `1.5` | المضاعف في كل رفع |
| `operator.headroom` | `0.25` | يغطي الرفع أيضا الذروة مضافا إليها هذه النسبة |
| `operator.remediate` | `true` | يمنح صلاحيات patch للرفع الموافق عليه |
| `operator.namespaces` / `excludeNamespaces` | `[]` | مرشح الـ namespaces |
| `operator.namespaceSelector` | `""` | فقط الـ namespaces التي تطابق تسمياتها |
| `agent.cgroupRoot` | `/sys/fs/cgroup` | نقطة تركيب cgroup على العقدة (v2، أو جذر تسلسل v1) |

القائمة الكاملة في [charts/unoom/values.yaml](charts/unoom/values.yaml). يستمع الوكيل على 9820 والمشغّل على 9821، فيمكن لـ unoom وunthrottle مشاركة العقدة نفسها.

## المتطلبات

Kubernetes 1.25 أو أحدث (1.33+ لرفع الـ Pods المنفردة والـ Jobs في مكانها، و1.30+ لسياسات القبول). عقد على cgroup v2 أو v1، بمعمارية amd64 أو arm64، مع containerd أو CRI-O. على v1 يقرأ الوكيل متحكم الذاكرة (`failcnt` لمرات بلوغ الحد، و`oom_control` لعمليات القتل) وتبقى حقول PSI فارغة؛ يحتاج `memory.peak` إلى نواة 5.19+ على v2، ومن دونه تكون الذروة أعلى مجموعة عمل التقطها الوكيل.

## التطوير

```bash
make help        # كل الأهداف
make check       # gofmt وvet والاختبارات وفحص الثغرات وفحص المخطط
make e2e         # عنقود kind، التثبيت، pods تجريبية يقتلها OOM، انتظار التقارير، الرفع وrestore والسياسة
make kind-down
```

```
go.mod                   module github.com/quenchworks/unoom
src/cmd/unoom            نقطة الدخول
src/api/v1alpha1         أنواع MemoryReport وتعليقاته
src/internal/agent       جامع العينات لكل عقدة وخادم HTTP
src/internal/cgroup      متصفح cgroup v2 وv1، ومحللات ملفات الذاكرة
src/internal/operator    النافذة والحكم والتقارير والرفع وrestore
src/internal/policy      unoom policy: التصدير إلى ValidatingAdmissionPolicy وKyverno وGatekeeper
src/internal/telemetry   نص Prometheus وOTLP/HTTP وAlertmanager
src/internal/top         unoom top: عينات cAdvisor عبر وكيل العقدة
charts/unoom             مخطط Helm، والـ CRD في crds/
examples/                Deployment يقتله OOM في كل تشغيل
hack/                    تأكيدات e2e وعداد إصدار النسخ
```

## خارطة الطريق

انظر [ROADMAP.md](ROADMAP.md) لما سيأتي و[CHANGELOG.md](CHANGELOG.md) لما غيرته كل نسخة.

## الرخصة

[MIT](LICENSE)
