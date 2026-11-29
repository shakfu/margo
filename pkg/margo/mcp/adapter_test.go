package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shakfu/gilda/tool"
)

func TestAdapterSpecUsesAWireNameAndShowsTheQualifiedOne(t *testing.T) {
	m := NewManager(nil)
	nt := NamespacedTool{
		Server: "fs",
		Tool: Tool{
			Name:        "read",
			Description: "Read a file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		},
		Qualified: "mcp:fs:read",
	}
	tt := AsTool(m, nt)
	spec := tt.Spec()
	if spec.Name != "mcp__fs__read" {
		t.Errorf("Spec.Name = %q, want mcp__fs__read", spec.Name)
	}
	if got := tt.(interface{ DisplayName() string }).DisplayName(); got != "mcp:fs:read" {
		t.Errorf("DisplayName = %q, want mcp:fs:read", got)
	}
	if spec.Description != "Read a file" {
		t.Errorf("Spec.Description = %q, want %q", spec.Description, "Read a file")
	}
	if spec.Schema["required"] == nil {
		t.Errorf("Schema should come from inputSchema, got %v", spec.Schema)
	}
	if err := tool.Check([]tool.Tool{tt}); err != nil {
		t.Errorf("wire name rejected: %v", err)
	}
}

func TestWireNameIsValidAndDistinctWhenLong(t *testing.T) {
	long := strings.Repeat("x", 80)
	a := WireName(NamespacedTool{Server: "my.server", Tool: Tool{Name: long + "a"}, Qualified: "mcp:my.server:" + long + "a"})
	b := WireName(NamespacedTool{Server: "my.server", Tool: Tool{Name: long + "b"}, Qualified: "mcp:my.server:" + long + "b"})
	for _, n := range []string{a, b} {
		if len(n) > 64 || strings.ContainsAny(n, ".:") {
			t.Errorf("invalid wire name %q", n)
		}
	}
	if a == b {
		t.Errorf("long names collide: %q", a)
	}
}

func TestAdapterSpecFallsBackOnMissingDescription(t *testing.T) {
	m := NewManager(nil)
	nt := NamespacedTool{
		Server:    "x",
		Tool:      Tool{Name: "y"},
		Qualified: "mcp:x:y",
	}
	if desc := AsTool(m, nt).Spec().Description; !strings.Contains(desc, "MCP tool") {
		t.Errorf("missing description should yield fallback, got %q", desc)
	}
}

func TestAdapterSpecSurvivesBadSchema(t *testing.T) {
	m := NewManager(nil)
	nt := NamespacedTool{
		Server:    "x",
		Tool:      Tool{Name: "y", InputSchema: json.RawMessage(`not-json`)},
		Qualified: "mcp:x:y",
	}
	sch := AsTool(m, nt).Spec().Schema
	if sch["type"] != "object" || len(sch["properties"].(map[string]any)) != 0 {
		t.Errorf("bad schema should yield a no-args object, got %v", sch)
	}
}

func TestFlattenContent(t *testing.T) {
	got := flattenContent([]Content{
		{Type: "text", Text: "first"},
		{Type: "text", Text: "second"},
	})
	if got != "first\n\nsecond" {
		t.Errorf("text concatenation wrong: %q", got)
	}

	got = flattenContent([]Content{
		{Type: "image", MimeType: "image/png", Data: "AAAA"},
	})
	if !strings.HasPrefix(got, "[image: image/png") {
		t.Errorf("image placeholder missing, got %q", got)
	}

	if flattenContent(nil) != "" {
		t.Errorf("nil content should yield empty string")
	}
}
