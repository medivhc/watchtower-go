package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMarkdownBlockStyle(t *testing.T) {
	md := "# 集成注册表\n\n说明文字。\n\n```yaml\nservices:\n  - name: nexus\n    base_url: http://127.0.0.1:8080\n    health: /healthz\n    metrics: /metrics\n    trace: /traces\n  - name: \"easytier\"\n    base_url: https://example.com/base/\n    health: \"https://health.example.com/ready\"\n```\n"
	services, err := ParseMarkdown([]byte(md))
	if err != nil {
		t.Fatalf("ParseMarkdown: %v", err)
	}
	if len(services) != 2 {
		t.Fatalf("got %d services, want 2", len(services))
	}
	nexus := services[0]
	if nexus.Name != "nexus" || nexus.BaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("unexpected first service: %+v", nexus)
	}
	if got, want := nexus.HealthURL(), "http://127.0.0.1:8080/healthz"; got != want {
		t.Errorf("HealthURL = %q, want %q", got, want)
	}
	if got, want := nexus.MetricsURL(), "http://127.0.0.1:8080/metrics"; got != want {
		t.Errorf("MetricsURL = %q, want %q", got, want)
	}
	if got, want := nexus.TraceURL(), "http://127.0.0.1:8080/traces"; got != want {
		t.Errorf("TraceURL = %q, want %q", got, want)
	}
	easytier := services[1]
	if got, want := easytier.HealthURL(), "https://health.example.com/ready"; got != want {
		t.Errorf("absolute HealthURL = %q, want %q", got, want)
	}
	if got, want := easytier.MetricsURL(), ""; got != want {
		t.Errorf("empty MetricsURL = %q, want empty", got)
	}
}

func TestParseMarkdownInlineStyle(t *testing.T) {
	md := "```yml\nservices: [{name: alpha, base_url: \"http://127.0.0.1:9000\", health: /ready, metrics: /m, trace: /t}, {name: beta, base_url: http://127.0.0.1:9001/}]\n```\n"
	services, err := ParseMarkdown([]byte(md))
	if err != nil {
		t.Fatalf("ParseMarkdown: %v", err)
	}
	if len(services) != 2 {
		t.Fatalf("got %d services, want 2", len(services))
	}
	if got, want := services[0].HealthURL(), "http://127.0.0.1:9000/ready"; got != want {
		t.Errorf("alpha HealthURL = %q, want %q", got, want)
	}
	if services[1].Health != "/healthz" {
		t.Errorf("beta default health = %q, want /healthz", services[1].Health)
	}
	if got, want := services[1].HealthURL(), "http://127.0.0.1:9001/healthz"; got != want {
		t.Errorf("beta HealthURL = %q, want %q", got, want)
	}
}

func TestParseMarkdownMultipleBlocksAndOtherKeys(t *testing.T) {
	md := "```yaml\nnot_services: true\n```\n\n" +
		"```yaml\nservices:\n  - name: one\n    base_url: http://127.0.0.1:1\nother: value\n```\n\n" +
		"```yaml\nservices:\n  - name: two\n    base_url: http://127.0.0.1:2\n```\n"
	services, err := ParseMarkdown([]byte(md))
	if err != nil {
		t.Fatalf("ParseMarkdown: %v", err)
	}
	if len(services) != 2 || services[0].Name != "one" || services[1].Name != "two" {
		t.Fatalf("unexpected services: %+v", services)
	}
}

func TestParseMarkdownCommentsAndQuotes(t *testing.T) {
	md := "```yaml\nservices:\n  # 注释行\n  - name: svc-a # 行尾注释\n    base_url: 'http://127.0.0.1:7000/#frag'  # URL 中的 # 保留\n    health: /h#x\n```\n"
	services, err := ParseMarkdown([]byte(md))
	if err != nil {
		t.Fatalf("ParseMarkdown: %v", err)
	}
	if len(services) != 1 {
		t.Fatalf("got %d services, want 1", len(services))
	}
	if got, want := services[0].BaseURL, "http://127.0.0.1:7000/#frag"; got != want {
		t.Errorf("BaseURL = %q, want %q", got, want)
	}
	if got, want := services[0].Health, "/h#x"; got != want {
		t.Errorf("Health = %q, want %q", got, want)
	}
}

func TestParseMarkdownErrors(t *testing.T) {
	tests := []struct {
		name    string
		md      string
		wantSub string
	}{
		{"no yaml block", "# hi\n", "未找到"},
		{"no services key", "```yaml\nfoo: bar\n```\n", "未找到"},
		{"empty list", "```yaml\nservices:\n```\n", "为空"},
		{"missing name", "```yaml\nservices:\n  - base_url: http://127.0.0.1:1\n```\n", "name"},
		{"invalid name", "```yaml\nservices:\n  - name: \"bad name\"\n    base_url: http://127.0.0.1:1\n```\n", "不合法"},
		{"missing base_url", "```yaml\nservices:\n  - name: a\n```\n", "base_url"},
		{"bad scheme", "```yaml\nservices:\n  - name: a\n    base_url: ftp://127.0.0.1:1\n```\n", "http"},
		{"no host", "```yaml\nservices:\n  - name: a\n    base_url: http:///path\n```\n", "主机名"},
		{"duplicate", "```yaml\nservices:\n  - name: a\n    base_url: http://127.0.0.1:1\n  - name: a\n    base_url: http://127.0.0.1:2\n```\n", "重复"},
		{"tab indent", "```yaml\nservices:\n\t- name: a\n```\n", "tab"},
		{"flow not list", "```yaml\nservices: {name: a}\n```\n", "列表"},
		{"flow scalar item", "```yaml\nservices: [a]\n```\n", "映射"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseMarkdown([]byte(tt.md))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Fatalf("error %q does not contain %q", err, tt.wantSub)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.md")
	content := "```yaml\nservices:\n  - name: nexus\n    base_url: http://127.0.0.1:8080\n```\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if reg.Source != path || len(reg.Services) != 1 || reg.Services[0].Name != "nexus" {
		t.Fatalf("unexpected registry: %+v", reg)
	}
	if _, err := Load(filepath.Join(dir, "missing.md")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestServiceResolve(t *testing.T) {
	svc := Service{BaseURL: "http://127.0.0.1:8080/"}
	if got, want := svc.Resolve("/healthz"), "http://127.0.0.1:8080/healthz"; got != want {
		t.Errorf("Resolve relative = %q, want %q", got, want)
	}
	if got, want := svc.Resolve("https://example.com/x"), "https://example.com/x"; got != want {
		t.Errorf("Resolve absolute = %q, want %q", got, want)
	}
	if got := svc.Resolve(""); got != "" {
		t.Errorf("Resolve empty = %q, want empty", got)
	}
}
