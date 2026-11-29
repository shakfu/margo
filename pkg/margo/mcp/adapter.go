package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/shakfu/gilda/llm"
	"github.com/shakfu/gilda/tool"
)

// AsTool wraps a single MCP tool exposed by a managed Server as a gilda tool, so the agent
// runner can equip it alongside builtins.
//
// The provider sees WireName(nt), since the APIs accept only letters, digits, _ and - in a
// tool name. DisplayName returns the "mcp:<server>:<tool>" name the UI and permission grants
// use. MCP's inputSchema passes through verbatim; a malformed or absent one makes a no-args
// tool, which the model can still discover.
func AsTool(mgr *Manager, nt NamespacedTool) tool.Tool {
	return &mcpTool{manager: mgr, nt: nt}
}

// ManagerTools wraps every Ready server's tools in one call.
func ManagerTools(mgr *Manager) []tool.Tool {
	nts := mgr.Tools()
	out := make([]tool.Tool, 0, len(nts))
	for _, nt := range nts {
		out = append(out, AsTool(mgr, nt))
	}
	return out
}

var invalidWire = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// WireName is the tool name sent to the provider: mcp__<server>__<tool>, with other
// characters replaced by _. A name over 64 characters is cut and given a hash of the full
// qualified name, so two long names stay distinct.
func WireName(nt NamespacedTool) string {
	name := invalidWire.ReplaceAllString("mcp__"+nt.Server+"__"+nt.Tool.Name, "_")
	if len(name) <= 64 {
		return name
	}
	sum := sha256.Sum256([]byte(nt.Qualified))
	return name[:55] + "_" + hex.EncodeToString(sum[:4])
}

type mcpTool struct {
	manager *Manager
	nt      NamespacedTool
}

func (a *mcpTool) DisplayName() string { return a.nt.Qualified }

// Spec carries the server's description verbatim; when missing, "MCP tool: <server>/<name>"
// gives the model something better than an empty string.
func (a *mcpTool) Spec() llm.ToolSpec {
	desc := strings.TrimSpace(a.nt.Tool.Description)
	if desc == "" {
		desc = fmt.Sprintf("MCP tool: %s/%s", a.nt.Server, a.nt.Tool.Name)
	}
	spec := llm.ToolSpec{Name: WireName(a.nt), Description: desc}
	if len(a.nt.Tool.InputSchema) > 0 {
		var sch map[string]any
		if err := json.Unmarshal(a.nt.Tool.InputSchema, &sch); err == nil {
			spec.Schema = sch
		}
	}
	if spec.Schema == nil {
		spec.Schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return spec
}

func (a *mcpTool) Label(json.RawMessage) string { return a.nt.Qualified }

// Run forwards the arguments to the server and flattens the CallToolResult's content blocks
// into one string. A transport or protocol failure returns an error. A tool-level error
// (IsError) returns the content prefixed "ERROR:" and marked Failed, so the model sees the
// server's message and can react.
func (a *mcpTool) Run(ctx context.Context, args json.RawMessage) (tool.Result, error) {
	if len(args) == 0 {
		args = nil
	}
	res, err := a.manager.CallQualified(ctx, a.nt.Qualified, args)
	if err != nil {
		return tool.Result{}, err
	}
	out := flattenContent(res.Content)
	if res.IsError {
		return tool.Result{Output: "ERROR: " + out, Failed: true}, nil
	}
	return tool.Result{Output: out}, nil
}

// flattenContent concatenates an MCP tool's content blocks into a
// single string. Text blocks are emitted verbatim; image and other
// binary blocks become a "[image: <mime>, <bytes>]" marker so the
// model knows something was elided (vs. silent loss).
//
// Multi-block responses get blank-line separators so the model can
// still parse paragraph structure when a server returns several text
// blocks (some servers split their output for streaming progress).
func flattenContent(blocks []Content) string {
	if len(blocks) == 0 {
		return ""
	}
	var parts []string
	for _, c := range blocks {
		switch c.Type {
		case "text", "":
			if c.Text != "" {
				parts = append(parts, c.Text)
			}
		case "image":
			mime := c.MimeType
			if mime == "" {
				mime = "image/*"
			}
			// We can't render binary in the chat model's text-only
			// tool-result channel; mark its presence.
			parts = append(parts, fmt.Sprintf("[image: %s, %d bytes]", mime, len(c.Data)))
		default:
			parts = append(parts, fmt.Sprintf("[unsupported content type: %s]", c.Type))
		}
	}
	return strings.Join(parts, "\n\n")
}
