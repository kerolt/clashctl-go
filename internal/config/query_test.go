package config

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTestConfig 在临时目录里写入一份待修改的配置。
func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mixin.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	return path
}

// TestSetPathScalarKeepsDocument 核验嵌套写入后文档其余内容保持完整。
func TestSetPathScalarKeepsDocument(t *testing.T) {
	path := writeTestConfig(t, `external-controller: "0.0.0.0:7895"
secret: ktGPlB
dns:
  default-nameserver:
    - 10.1.118.8
tun:
  enable: false
  stack: gvisor
`)

	if err := SetBoolPath(path, []string{"tun", "enable"}, true); err != nil {
		t.Fatalf("SetBoolPath error = %v", err)
	}
	if err := SetBoolPath(path, []string{"tun", "auto-redirect"}, false); err != nil {
		t.Fatalf("SetBoolPath new key error = %v", err)
	}
	if err := SetInt(path, []string{"mixed-port"}, 7891); err != nil {
		t.Fatalf("SetInt error = %v", err)
	}

	values := []struct {
		keys     []string
		expected string
	}{
		{[]string{"external-controller"}, "0.0.0.0:7895"},
		{[]string{"secret"}, "ktGPlB"},
		{[]string{"tun", "enable"}, "true"},
		{[]string{"tun", "stack"}, "gvisor"},
		{[]string{"tun", "auto-redirect"}, "false"},
		{[]string{"mixed-port"}, "7891"},
	}
	for _, item := range values {
		value, err := Value(path, item.keys...)
		if err != nil {
			t.Fatalf("Value(%v) error = %v", item.keys, err)
		}
		if value != item.expected {
			t.Fatalf("Value(%v) = %q, want %q", item.keys, value, item.expected)
		}
	}

	nameservers, err := Values(path, "dns", "default-nameserver")
	if err != nil {
		t.Fatalf("Values(dns.default-nameserver) error = %v", err)
	}
	if len(nameservers) != 1 || nameservers[0] != "10.1.118.8" {
		t.Fatalf("Values(dns.default-nameserver) = %v, want [10.1.118.8]", nameservers)
	}
}

// TestSetPathScalarCreatesMiddleMapping 核验中间映射缺失时自动补齐。
func TestSetPathScalarCreatesMiddleMapping(t *testing.T) {
	path := writeTestConfig(t, "mixed-port: 7890\n")

	if err := SetBoolPath(path, []string{"tun", "enable"}, true); err != nil {
		t.Fatalf("SetBoolPath error = %v", err)
	}

	value, err := Value(path, "mixed-port")
	if err != nil {
		t.Fatalf("Value(mixed-port) error = %v", err)
	}
	if value != "7890" {
		t.Fatalf("Value(mixed-port) = %q, want %q", value, "7890")
	}
	enabled, err := Bool(path, "tun", "enable")
	if err != nil {
		t.Fatalf("Bool(tun.enable) error = %v", err)
	}
	if !enabled {
		t.Fatalf("Bool(tun.enable) = false, want true")
	}
}
