package policy

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestRender(t *testing.T) {
	b, err := Render([]Fixed{
		{"Deployment", "shop", "api", "app", 100663296},
		{"Deployment", "shop", "api", "sidecar", 67108864},
		{"StatefulSet", "db", "pg", "postgres", 2147483648},
	}, "Deny", "vap")
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(string(b), "---\n")
	if len(docs) != 2 {
		t.Fatalf("want a policy and a binding:\n%s", b)
	}
	var p struct {
		Kind string
		Spec struct {
			Variables []struct{ Name, Expression string }
		}
	}
	if err := yaml.Unmarshal([]byte(docs[0]), &p); err != nil {
		t.Fatal(err)
	}
	if p.Kind != "ValidatingAdmissionPolicy" || p.Spec.Variables[0].Expression != `{"Deployment/shop/api":{"app":100663296,"sidecar":67108864},"StatefulSet/db/pg":{"postgres":2147483648}}` {
		t.Fatalf("policy wrong:\n%s", docs[0])
	}
	if !strings.Contains(docs[1], "- Deny") || !strings.Contains(docs[1], "policyName: "+Name) {
		t.Fatalf("binding wrong:\n%s", docs[1])
	}
}

func TestRenderEngines(t *testing.T) {
	fixed := []Fixed{{"Deployment", "shop", "api", "app", 100663296}}
	b, err := Render(fixed, "Deny", "kyverno")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"apiVersion: policies.kyverno.io/v1", "kind: ValidatingPolicy", "- Deny", `{"Deployment/shop/api":{"app":100663296}}`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("kyverno: no %q in\n%s", want, b)
		}
	}
	b, err = Render(fixed, "Audit", "gatekeeper")
	if err != nil {
		t.Fatal(err)
	}
	docs := strings.Split(string(b), "---\n")
	if len(docs) != 2 || !strings.Contains(docs[0], "name: unoomkeepmemorylimitsup") || !strings.Contains(docs[0], "engine: K8sNativeValidation") ||
		!strings.Contains(docs[1], "kind: UnoomKeepMemoryLimitsUp") || !strings.Contains(docs[1], "enforcementAction: dryrun") {
		t.Fatalf("gatekeeper wrong:\n%s", b)
	}
	if _, err := Render(fixed, "Deny", "opa"); err == nil {
		t.Fatal("unknown format accepted")
	}
}
