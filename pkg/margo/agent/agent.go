// Package agent runs margo's tool-using agents on gilda's agent loop and holds the built-in
// tools they can equip.
package agent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/shakfu/gilda/tool"
)

// textTool builds a tool whose arguments decode into T and whose result is text. A Def that
// fails tool.New is a programmer error in a fixed definition, so it panics.
func textTool[T any](d tool.Def, run func(context.Context, T) (string, error)) tool.Tool {
	d.Run = func(ctx context.Context, args json.RawMessage) (tool.Result, error) {
		var in T
		if len(args) > 0 {
			if err := json.Unmarshal(args, &in); err != nil {
				return tool.Result{}, err
			}
		}
		out, err := run(ctx, in)
		return tool.Result{Output: out}, err
	}
	t, err := tool.New(d)
	if err != nil {
		panic(err)
	}
	return t
}

// object is the JSON Schema of an object with the given properties.
func object(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

// CurrentTimeTool returns the current time in RFC3339 format.
func CurrentTimeTool() tool.Tool {
	type args struct {
		Timezone string `json:"timezone"`
	}
	return textTool(tool.Def{
		Name:        "current_time",
		Description: "Returns the current wall-clock time as an RFC3339 string. Call this when the user asks what time it is or needs the current date.",
		Schema:      object(map[string]any{"timezone": prop("string", "Optional IANA timezone name; defaults to UTC")}),
		ReadOnly:    true,
	}, func(_ context.Context, in args) (string, error) {
		loc := time.UTC
		if in.Timezone != "" {
			l, err := time.LoadLocation(in.Timezone)
			if err != nil {
				return "", err
			}
			loc = l
		}
		return time.Now().In(loc).Format(time.RFC3339), nil
	})
}
