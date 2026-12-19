package mailtools

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestToolProtocol drives the component the way viam:chat-agent:agent's
// tool_components does: list the tools, then call one.
func TestToolProtocol(t *testing.T) {
	client, db := testMongo(t)
	ctx := context.Background()
	seed(t, client.Database(db).Collection("messages"))
	res, err := NewComponent(ctx, generic.Named("mail"), &Config{
		MongoURI: os.Getenv("MONGODB_TEST_URI"), Database: db, Accounts: []string{"me@x.com"},
		Attachments: &AttachmentConfig{Off: true},
	}, logging.NewTestLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close(ctx)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st, err := res.DoCommand(ctx, map[string]any{"command": "status"})
		if err != nil {
			t.Fatal(err)
		}
		if st["text_index_building"] == false {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("text index never finished")
		}
	}

	out, err := res.DoCommand(ctx, map[string]any{"command": "tools", "user_name": "Alice", "user_emails": []any{"me@x.com"}})
	if err != nil {
		t.Fatal(err)
	}
	// The reply has to survive DoCommand's protobuf Struct.
	if _, err := structpb.NewStruct(out); err != nil {
		t.Fatalf("not a plain struct: %v", err)
	}
	var names []string
	for _, it := range out["tools"].([]any) {
		m := it.(map[string]any)
		names = append(names, m["name"].(string))
		if m["parameters"].(map[string]any)["type"] != "object" || m["read_only"] != true {
			t.Fatalf("%v", m)
		}
	}
	if strings.Join(names, ",") != "search_mail,read_message,read_thread,writing_samples" {
		t.Fatalf("tools %v (attachments are off)", names)
	}
	p := out["prompt"].(string)
	if !strings.Contains(p, "email archive") || strings.Contains(p, "read_attachment") || !strings.Contains(p, "label SENT") ||
		!strings.Contains(p, "writing_samples") {
		t.Fatal(p)
	}

	out, err = res.DoCommand(ctx, map[string]any{"command": "call_tool", "name": "search_mail", "arguments": map[string]any{"query": "offsite"}})
	if err != nil {
		t.Fatal(err)
	}
	if r := out["result"].(string); !strings.Contains(r, "id=me@x.com/1") || strings.Contains(r, "other@x.com") {
		t.Fatal(r)
	}
	// Arguments as a JSON string work too.
	out, err = res.DoCommand(ctx, map[string]any{"command": "call_tool", "name": "read_message", "arguments": `{"id":"me@x.com/1"}`})
	if err != nil || !strings.Contains(out["result"].(string), "May 12?") {
		t.Fatalf("%v %v", out, err)
	}
	// writing_samples picks up the user_emails sent with "tools".
	out, err = res.DoCommand(ctx, map[string]any{"command": "call_tool", "name": "writing_samples"})
	if err != nil || !strings.Contains(out["result"].(string), "No samples") {
		t.Fatalf("%v %v", out, err)
	}
	if res.(*component).mail.sentFilter()["from.address"] == nil {
		t.Fatal("user_emails from the tools request not used")
	}
	if _, err := res.DoCommand(ctx, map[string]any{"command": "call_tool", "name": "rm_rf"}); err == nil {
		t.Fatal("unknown tool accepted")
	}
	if _, err := res.DoCommand(ctx, map[string]any{"command": "call_tool", "name": "read_message", "arguments": map[string]any{"id": "other@x.com/4"}}); err == nil {
		t.Fatal("read mail outside accounts")
	}
}
