package gmailsyncer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestCalendarToolProtocol(t *testing.T) {
	ctx := context.Background()
	off := &component{}
	out, err := off.DoCommand(ctx, map[string]interface{}{"command": "tools"})
	if err != nil {
		t.Fatal(err)
	}
	if tools, _ := out["tools"].([]interface{}); len(tools) != 0 {
		t.Fatalf("tools with calendar off: %v", out)
	}

	on := &component{calendar: true}
	out, err = on.DoCommand(ctx, map[string]interface{}{"command": "tools", "user_name": "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	tools, _ := out["tools"].([]interface{})
	if len(tools) != 1 || !strings.Contains(out["prompt"].(string), "calendar_events") {
		t.Fatalf("tools = %v", out)
	}
	// Plain JSON types only (it crosses protobuf Struct).
	b, _ := json.Marshal(tools)
	var round []interface{}
	if err := json.Unmarshal(b, &round); err != nil || len(round) != 1 {
		t.Fatalf("round trip: %v", err)
	}
	if tools[0].(map[string]interface{})["name"] != "calendar_events" {
		t.Fatalf("tool = %v", tools[0])
	}

	if _, err := on.DoCommand(ctx, map[string]interface{}{"command": "call_tool", "name": "nope"}); err == nil {
		t.Fatal("unknown tool accepted")
	}
	// Not signed in: the call reaches calendarEvents and fails there.
	_, err = on.DoCommand(ctx, map[string]interface{}{"command": "call_tool", "name": "calendar_events", "arguments": map[string]interface{}{"start": "2026-12-18 09:00"}})
	if err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("call_tool err = %v", err)
	}
}
