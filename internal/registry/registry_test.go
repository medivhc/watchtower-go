package registry

import (
	"strings"
	"testing"
)

func TestLoadMarkdown(t *testing.T) {
	md := "| service | base_url | health |\n|---|---|---|\n| platoon | http://127.0.0.1:8080 | /healthz |\n| tracekit | http://127.0.0.1:9000 | |\n"
	svcs, err := Parse(strings.NewReader(md))
	if err != nil {
		t.Fatal(err)
	}
	if len(svcs) != 2 || svcs[0].Name != "platoon" || svcs[1].HealthPath != "/healthz" {
		t.Fatalf("unexpected %+v", svcs)
	}
	if err := svcs[0].Validate(); err != nil {
		t.Fatal(err)
	}
}
