# unoom

[English](README.md) · [العربية](README.ar.md) · **Español**

<p align="center">
  <a href="https://github.com/quenchworks/unoom/actions/workflows/ci.yml"><img src="https://github.com/quenchworks/unoom/actions/workflows/ci.yml/badge.svg" alt="ci"></a>
  <a href="https://quench-works.com/images/unoom"><img src="https://img.shields.io/badge/image-ghcr.io%2Fquenchworks-black" alt="imagen"></a>
  <a href="https://quench-works.com/charts/unoom"><img src="https://img.shields.io/badge/helm-chart-black" alt="chart de Helm"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-black" alt="MIT"></a>
</p>

unoom encuentra los contenedores de Kubernetes a los que su límite de memoria está matando, o está a punto de matar, te dice a qué cargas de trabajo pertenecen y, donde tú lo autorizas, sube el límite.

Cuando la memoria de un contenedor llega a `limits.memory`, el kernel recupera lo que puede y después el OOM killer termina un proceso. El pod se reinicia con `OOMKilled` en su último estado, el contador de reinicios sube y el siguiente pico vuelve a hacerlo. El kernel cuenta cada muerte y cada vez que el uso tocó el límite; unoom lee esos contadores junto con el working set y su pico, los une con los pods a los que pertenecen y los convierte en una respuesta por carga de trabajo: muerto o cerca de estarlo, cuánto de cerca, y el límite que cabría.

Es la mitad de memoria de [unthrottle](https://github.com/quenchworks/unthrottle), que hace lo mismo con los límites de CPU, y forma parte de las herramientas de [QuenchWorks](https://quench-works.com).

## Cómo funciona

<p align="center"><img src=".github/assets/architecture.svg" alt="Arquitectura: un agente DaemonSet lee memory.current, memory.stat, memory.max, memory.peak, memory.events y memory.pressure de cgroup v2 (o v1) en cada nodo; el operator juzga cada carga sobre una ventana de una hora, escribe MemoryReports y eventos, sube los límites autorizados y alimenta Prometheus, Grafana, Alertmanager y OTLP." width="860"></p>

<p align="center"><img src=".github/assets/flow.svg" alt="Flujo: medir, juzgar, informar, autorizar, subir, mantener." width="860"></p>

- **agent**, uno por nodo: lee de cada cgroup de contenedor el uso, el working set (el uso menos la caché de ficheros inactiva, lo que el kubelet usa para desalojar), el límite, el pico, los eventos `oom_kill` y `max` y el PSI de memoria, en solo lectura y sin privilegios, y los une con los límites del pod, su contador de reinicios y el motivo de su última terminación. Sirve `/metrics` para Prometheus y un `/report` en JSON.
- **operator**, una réplica por defecto (`operator.replicas: 2` o más elige un líder mediante un Lease): recoge el informe de cada agente, agrupa los contenedores en su Deployment, StatefulSet, DaemonSet o Job, y juzga cada contenedor sobre una ventana deslizante (1 hora por defecto). Un nuevo líder siembra su ventana con los MemoryReports.

Un contenedor con límite de memoria cuenta como **corto de memoria** cuando el OOM killer lo mató dentro de la ventana, o cuando su working set máximo llegó al 90% del límite. Una muerte por OOM es un reinicio cuyo último estado es `OOMKilled`, o un `oom_kill` del kernel que se llevó un proceso hijo mientras el contenedor seguía vivo. Cada informe da el pico, la parte del límite que usó, las muertes, cuántas veces el uso tocó el límite, el PSI y un **límite sugerido**: 1,5 veces el actual, o el pico más un 25%, lo que sea mayor.

unoom nunca quita un límite de memoria. Un contenedor sin límite aparece en el informe (y una muerte por OOM sin límite significa que el nodo se quedó sin memoria), pero no hay nada que subir.

## Instalación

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

Nada cambia hasta que una carga de trabajo lo autoriza:

```bash
kubectl annotate deploy/api unoom.quench-works.com/raise-memory-limit=true
kubectl annotate deploy/api unoom.quench-works.com/max-memory-limit=2Gi   # tope opcional
# más tarde, para volver al primer límite y dejar la carga en paz:
kubectl annotate deploy/api unoom.quench-works.com/restore=true
```

El operator sube `limits.memory` un paso por cada juicio mientras el contenedor siga corto, y guarda el primer límite en `unoom.quench-works.com/raised-memory-limits` para `restore`. Una petición igual al límite se mueve con él, así un pod Guaranteed sigue siendo Guaranteed; una petición menor se queda donde está. Un Pod suelto o un Job, que no admiten un cambio de plantilla, se suben con el subrecurso resize (Kubernetes 1.33+). Anotar un Namespace autoriza a todas sus cargas que no fijen la clave por sí mismas. `unoom.quench-works.com/exclude-containers: istio-proxy` deja fuera un sidecar, y `unoom.quench-works.com/threshold: "0.8"` en un Namespace o en la plantilla de un pod cambia el 90%. Una carga que gestiona un VerticalPodAutoscaler (Auto o Recreate) se deja al VPA.

Sin la autorización, cada informe lleva `proposedPatch`: el JSON patch que aplicaría el operator.

`unoom top` da la misma imagen sin instalar nada, a partir del estado de los pods y de las métricas cAdvisor de cada kubelet:

```bash
go install github.com/quenchworks/unoom/src/cmd/unoom@latest
unoom top -n shop
# NAMESPACE  POD                     CONTAINER  OOM     RESTARTS  WORKING SET  LIMIT  USED
# shop       leaky-688b7c545-9w59v   app        killed  1         1Mi          64Mi   3%
# shop       steady-98847f57c-6wjm6  app                0         2Mi          128Mi  2%
```

### Mantener arriba un límite subido

<p align="center"><img src=".github/assets/policy.svg" alt="Política: unoom policy lista las cargas subidas e imprime la misma comprobación CEL como ValidatingAdmissionPolicy, ValidatingPolicy de Kyverno o ConstraintTemplate de Gatekeeper; el siguiente despliegue que fije el límite por debajo del valor subido se deniega, avisa o audita." width="860"></p>

```bash
unoom policy --action Deny | kubectl apply -f -
# ... denied request: unoom raised limits.memory on app in Deployment/shop/api because the lower limit was OOM killed; keep it at or above 100663296 bytes
```

`--format kyverno` imprime una ValidatingPolicy `policies.kyverno.io/v1` (Kyverno 1.20+); `--format gatekeeper` imprime un ConstraintTemplate sobre el motor CEL y su Constraint (Gatekeeper 3.16+, `--action Audit` pasa a `dryrun`). Un límite mayor, otros contenedores y otras cargas pasan. `operator.admissionWarning: true` en el chart añade un aviso (nunca una denegación) para cualquier apply que fije un límite por debajo del pico que midió un MemoryReport.

## Telemetría

| Dónde | Qué |
|---|---|
| Prometheus | `unoom_memory_*` por contenedor desde cada agente, los gauges `unoom_workload_*` desde el operator y `unoom_build_info` desde ambos. `serviceMonitor.enabled=true` raspa los dos. |
| Grafana | `grafanaDashboard.enabled=true` instala un ConfigMap con un dashboard: contenedores cortos de memoria junto a su umbral, los más muertos por OOM, el pico frente al límite y el PSI de memoria. |
| PrometheusRule | `prometheusRule.enabled=true` añade `MemoryLimitOOMKilled` y `MemoryLimitNear` sobre el propio juicio del operator (`unoom_workload_at_limit`), más `UnoomAgentMissing` y `UnoomOperatorDown`. |
| Alertmanager | `operator.alertmanagerURL` hace que el operator publique esas dos alertas por sí mismo. |
| OpenTelemetry | `otlpEndpoint` envía las mismas métricas por OTLP/HTTP. |
| Eventos de Kubernetes | `OOMKilled` o `MemoryAtLimit` cuando una carga queda corta de memoria, `MemoryLimitRaised` y `MemoryLimitRestored` cuando el operator actúa. |

## Configuración

| Valor | Por defecto | Significado |
|---|---|---|
| `operator.window` | `1h` | Historial que usa un juicio; cuentan las muertes por OOM y los picos dentro de él |
| `operator.threshold` | `0.9` | Parte de `limits.memory` que debe alcanzar un pico para contar como viviendo en el límite |
| `operator.raiseFactor` | `1.5` | Multiplicador por cada subida |
| `operator.headroom` | `0.25` | Una subida cubre también el pico más esta parte |
| `operator.remediate` | `true` | Concede permisos de patch para las subidas autorizadas |
| `operator.namespaces` / `excludeNamespaces` | `[]` | Filtro de namespaces |
| `operator.namespaceSelector` | `""` | Solo los namespaces cuyas etiquetas coincidan |
| `agent.cgroupRoot` | `/sys/fs/cgroup` | Montaje de cgroup en el nodo (v2, o la raíz de la jerarquía v1) |

La lista completa está en [charts/unoom/values.yaml](charts/unoom/values.yaml). El agente escucha en el 9820 y el operator en el 9821, así unoom y unthrottle pueden compartir un nodo.

## Requisitos

Kubernetes 1.25 o posterior (1.33+ para subir Pods sueltos y Jobs en caliente, 1.30+ para las políticas de admisión). Nodos con cgroup v2 o v1, amd64 o arm64, containerd o CRI-O. En v1 el agente lee el controlador de memoria (`failcnt` para los toques de límite, `oom_control` para las muertes) y los campos PSI quedan vacíos; `memory.peak` necesita kernel 5.19+ en v2, y sin él el pico es el mayor working set que muestreó el agente.

## Desarrollo

```bash
make help        # todos los targets
make check       # gofmt, vet, tests, escaneo de CVE, lint del chart
make e2e         # cluster kind, instalación, pods de ejemplo muertos por OOM, espera de informes, subidas, restore y la política
make kind-down
```

```
go.mod                   module github.com/quenchworks/unoom
src/cmd/unoom            punto de entrada
src/api/v1alpha1         tipos y anotaciones de MemoryReport
src/internal/agent       muestreador por nodo y servidor HTTP
src/internal/cgroup      recorrido de cgroup v2 y v1, parsers de ficheros de memoria
src/internal/operator    ventana, juicio, informes, subidas y restore
src/internal/policy      unoom policy: exportación a ValidatingAdmissionPolicy, Kyverno y Gatekeeper
src/internal/telemetry   texto de Prometheus, OTLP/HTTP, Alertmanager
src/internal/top         unoom top: muestreo de cAdvisor a través del proxy del nodo
charts/unoom             chart de Helm, CRD en crds/
examples/                un Deployment al que el OOM killer mata en cada arranque
hack/                    aserciones e2e, contador de versión de release
```

## Hoja de ruta

Mira [ROADMAP.md](ROADMAP.md) para lo que viene y [CHANGELOG.md](CHANGELOG.md) para lo que cambió cada release.

## Licencia

[MIT](LICENSE)
