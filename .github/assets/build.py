"""Writes architecture.drawio, flow.drawio and policy.drawio. Export: make assets (drawio CLI). Labels are plain text (html=0)
so the SVG export keeps real <text> instead of rasterising HTML labels."""
from xml.sax.saxutils import quoteattr

INK, PAPER, MUTED, FILL = "#111111", "#ffffff", "#6b6b6b", "#f4f4f4"
SANS, MONO = "Helvetica", "Courier New"
cells, n = [], [0]


def nid():
    n[0] += 1
    return f"c{n[0]}"


def text(x, y, w, h, value, size=13, color=INK, bold=False, font=SANS):
    st = (f"text;html=0;fontFamily={font};fontSize={size};fontColor={color};align=left;"
          f"verticalAlign=top;spacing=0;fontStyle={1 if bold else 0};")
    cells.append(f'<mxCell id="{nid()}" value={quoteattr(value)} style="{st}" vertex="1" parent="1">'
                 f'<mxGeometry x="{x}" y="{y}" width="{w}" height="{h}" as="geometry"/></mxCell>')


def box(x, y, w, h, title="", body=(), fill=PAPER, fc=INK, dashed=False, mono=False):
    i = nid()
    st = (f"rounded=1;arcSize=6;html=0;fillColor={fill};strokeColor={INK};strokeWidth=1.5;"
          + ("dashed=1;" if dashed else ""))
    cells.append(f'<mxCell id="{i}" value="" style="{st}" vertex="1" parent="1">'
                 f'<mxGeometry x="{x}" y="{y}" width="{w}" height="{h}" as="geometry"/></mxCell>')
    if title:
        text(x + 14, y + 12, w - 28, 18, title, 13, fc, bold=True)
    if body:
        text(x + 14, y + 34, w - 28, h - 40, "\n".join(body), 11 if mono else 13, fc, font=MONO if mono else SANS)
    return i


def edge(s, t, label="", dashed=False, ex=None, ey=None, nx=None, ny=None):
    st = (f"edgeStyle=orthogonalEdgeStyle;rounded=1;html=0;strokeColor={INK};strokeWidth=1.5;endArrow=block;"
          f"endFill=1;fontFamily={MONO};fontSize=11;fontColor={MUTED};labelBackgroundColor={PAPER};"
          + ("dashed=1;" if dashed else ""))
    for k, v in (("exitX", ex), ("exitY", ey), ("entryX", nx), ("entryY", ny)):
        if v is not None:
            st += f"{k}={v};"
    cells.append(f'<mxCell id="{nid()}" value={quoteattr(label)} style="{st}" edge="1" parent="1" source="{s}" '
                 f'target="{t}"><mxGeometry relative="1" as="geometry"/></mxCell>')


def save(path, w, h):
    with open(path, "w") as f:
        f.write(f'<mxfile><diagram name="d"><mxGraphModel grid="0" page="1" pageWidth="{w}" pageHeight="{h}" '
                f'background="{PAPER}"><root><mxCell id="0"/><mxCell id="1" parent="0"/>{"".join(cells)}'
                f'</root></mxGraphModel></diagram></mxfile>')
    cells.clear()


# architecture
text(20, 10, 600, 30, "unoom", 22, bold=True)
box(20, 56, 330, 380, fill=FILL, dashed=True)
text(36, 64, 300, 18, "Every Linux node", 12, MUTED)
cg = box(40, 96, 290, 120, "cgroup v2 (or v1)", ["/sys/fs/cgroup/kubepods/…", "memory.current  memory.stat",
                                                  "memory.max  memory.peak", "memory.events  memory.pressure",
                                                  "v1: memory controller"], mono=True)
agent = box(40, 256, 290, 160, "agent", ["DaemonSet, one per node", "working set, peak, OOM kills, PSI",
                                          "pod status: restarts, OOMKilled", "/metrics  /report  /healthz"])
edge(cg, agent, "read")
op = box(440, 120, 300, 270, "operator", ["Deployment, leader-elected", "1 h window per workload",
                                           "short of memory: OOM killed, or", "  peak ≥ 90% of the limit",
                                           "writes MemoryReport and Events", "opted in: raises limits.memory",
                                           "  ×1.5 or peak + 25%, capped", "  request = limit moves with it",
                                           "restore puts it back", "never removes a limit, skips VPA",
                                           "/metrics  /healthz"])
edge(agent, op, "GET /report", ex=1, ey=0.5, nx=0, ny=0.6)
api = box(840, 46, 270, 76, "Kubernetes API", ["MemoryReport CRD, Events", "workload patch, pod resize"], fill=FILL)
prom = box(840, 140, 270, 76, "Prometheus", ["scrapes agent + operator", "ServiceMonitor, PrometheusRule"], fill=FILL)
graf = box(840, 234, 270, 60, "Grafana", ["dashboard ConfigMap, release asset"], fill=FILL)
am = box(840, 312, 270, 60, "Alertmanager", ["MemoryLimitOOMKilled, …Near"], fill=FILL)
otel = box(840, 390, 270, 60, "OpenTelemetry collector", ["OTLP/HTTP push"], fill=FILL)
edge(op, api, "write", ex=1, ey=0.1, nx=0, ny=0.5)
edge(prom, op, "scrape", dashed=True, ex=0, ey=0.5, nx=1, ny=0.3)
edge(graf, prom, dashed=True, ex=0.5, ey=0, nx=0.5, ny=1)
edge(op, am, "alert", ex=1, ey=0.75, nx=0, ny=0.5)
edge(op, otel, "push", ex=1, ey=0.95, nx=0, ny=0.5)
save("architecture.drawio", 1130, 470)

# flow
text(20, 10, 900, 30, "From an OOM kill to a limit that fits", 20, bold=True)
steps = [("Measure", ["agent samples every 10 s"]), ("Judge", ["1 h window", "OOM kill or peak ≥ 90%"]),
         ("Report", ["MemoryReport, Event", "alert, suggested limit"]), ("Opt in", ["annotate the workload",
                                                                              "raise-memory-limit=true"]),
         ("Raise", ["limits.memory ×1.5", "or peak + 25%, capped"]), ("Keep", ["unoom policy", "denies lowering it"])]
prev, x = None, 20
for i, (t, d) in enumerate(steps):
    fix = t == "Raise"
    b = box(x, 60, 180, 100, f"{i + 1}  {t}", d, fill=INK if fix else PAPER, fc=PAPER if fix else INK,
            dashed=t == "Keep")
    if prev:
        edge(prev, b)
    prev, x = b, x + 212
text(20, 176, 1260, 20, "Nothing changes without the annotation. max-memory-limit caps the raises; restore=true puts the "
                        "first limit back. operator.remediate=false removes the patch permission.", 12, MUTED)
save("flow.drawio", 1300, 210)

# policy
text(20, 10, 900, 30, "Keeping a raised limit up", 20, bold=True)
fixed = box(20, 60, 260, 120, "raised workload", ["annotation", "raised-memory-limits", '{"app":"64Mi"}', "limit now 96Mi"], mono=True)
cli = box(360, 70, 250, 100, "unoom policy", ["--format vap | kyverno", "  | gatekeeper", "--action Deny | Warn | Audit"],
          mono=True)
edge(fixed, cli, "list")
vap = box(670, 46, 300, 60, "Kubernetes 1.30+", ["ValidatingAdmissionPolicy + binding"], fill=FILL)
kyv = box(670, 120, 300, 60, "Kyverno 1.20+", ["policies.kyverno.io/v1 ValidatingPolicy"], fill=FILL)
gk = box(670, 194, 300, 60, "Gatekeeper 3.16+", ["ConstraintTemplate (CEL) + Constraint"], fill=FILL)
for t, y in ((vap, 0.2), (kyv, 0.5), (gk, 0.8)):
    edge(cli, t, ex=1, ey=y, nx=0, ny=0.5)
dep = box(1030, 100, 250, 100, "next deploy", ["sets app below 96Mi", "denied, warned or audited"],
          fill=INK, fc=PAPER)
for t in (vap, kyv, gk):
    edge(t, dep, ex=1, ey=0.5, nx=0, ny=0.5)
text(20, 270, 1230, 20, "The same CEL check in every format. A higher limit, other containers and other workloads pass; "
                        "run it again after unoom raises more.", 12, MUTED)
save("policy.drawio", 1300, 300)
