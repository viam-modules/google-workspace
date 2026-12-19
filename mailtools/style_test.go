package mailtools

import (
	"context"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/viam-modules/chat-agent/agent"
)

func TestOwnText(t *testing.T) {
	for in, want := range map[string]string{
		"Sounds good, see you Tuesday.\n\n-- \nA. Person\nCEO":                          "Sounds good, see you Tuesday.",
		"Yes please.\n\nSent from my iPhone":                                            "Yes please.",
		"FYI\n\n---------- Forwarded message ---------\nFrom: x\n\nlong forwarded text": "FYI",
		"Works for me.\n\nFrom: Bob\nSent: Monday\nTo: me\n\nold text":                  "Works for me.",
		"Thursday is better.\n\nOn Tue, Mar 3, 2026 Bob wrote:\n> Can we meet?":         "Thursday is better.",
	} {
		if got := ownText(in); got != want {
			t.Errorf("ownText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWritingSamples(t *testing.T) {
	client, db := testMongo(t)
	ctx := context.Background()
	coll := client.Database(db).Collection("messages")
	long := "Hey Carol, quick note on the plan for next week. " + strings.Repeat("More detail here. ", 3)
	sent := func(id, thread, at, to, body string) bson.M {
		return bson.M{"_id": "me@x.com/" + id, "account": "me@x.com", "threadId": thread, "labelIds": bson.A{"SENT"},
			"internalDate": day(at), "subject": "s" + id,
			"from": bson.A{bson.M{"address": "me@x.com"}}, "to": bson.A{bson.M{"name": "R", "address": to}},
			"textBody": body, "deleted": false}
	}
	docs := []any{
		sent("1", "t1", "2026-03-01 09:00", "carol@x.com", long+"\n\nOn Mon Carol wrote:\n> secret quoted text"),
		sent("2", "t2", "2026-03-02 09:00", "dan@x.com", "Dan, the shades go in on Friday morning, which works for me."),
		sent("3", "t2", "2026-03-02 10:00", "dan@x.com", "Dan, also bring the remote controls for the shades please."),
		sent("4", "t4", "2026-03-03 09:00", "dan@x.com", "ok"),
		sent("5", "t5", "2026-03-04 09:00", "erin@x.com", strings.Repeat("very long memo ", 200)),
		// Written by someone else on a shared mailbox: not the user's voice.
		bson.M{"_id": "me@x.com/6", "account": "me@x.com", "threadId": "t6", "labelIds": bson.A{"SENT"},
			"internalDate": day("2026-03-05 09:00"), "from": bson.A{bson.M{"address": "assistant@x.com"}},
			"textBody": "Sent on behalf of the boss, please confirm the meeting.", "deleted": false},
		bson.M{"_id": "me@x.com/7", "account": "me@x.com", "threadId": "t7", "labelIds": bson.A{"INBOX"},
			"internalDate": day("2026-03-06 09:00"), "from": bson.A{bson.M{"address": "carol@x.com"}},
			"textBody": "Incoming mail is not the user's writing at all, clearly.", "deleted": false},
	}
	if _, err := coll.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	m := &Mail{Messages: coll}
	m.SetUserEmails([]string{"ME@x.com"})
	tool := toolMap(m.Tools())["writing_samples"]
	if tool == nil {
		t.Fatal("no writing_samples tool")
	}
	out, err := tool.Run(ctx, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	// Newest first, one per thread, no quotes, no one-liners, no memos,
	// nothing from other senders or other people's mail.
	if !strings.HasPrefix(out, "2 emails the user wrote:") || !strings.Contains(out, "remote controls") ||
		strings.Contains(out, "Friday morning") || !strings.Contains(out, "Hey Carol") ||
		strings.Contains(out, "secret") || strings.Contains(out, "memo") || strings.Contains(out, "behalf") ||
		strings.Contains(out, "Incoming") || strings.Index(out, "remote controls") > strings.Index(out, "Hey Carol") {
		t.Fatalf("samples: %s", out)
	}
	out, err = tool.Run(ctx, `{"to":"carol@x.com","count":2}`)
	if err != nil || !strings.HasPrefix(out, `1 emails the user wrote to "carol@x.com", then 1 others`) ||
		strings.Index(out, "Hey Carol") > strings.Index(out, "remote controls") {
		t.Fatalf("to: %s %v", out, err)
	}
	out, err = tool.Run(ctx, `{"to":"nobody"}`)
	if err != nil || !strings.HasPrefix(out, `Nothing the user wrote to "nobody"`) {
		t.Fatalf("unknown recipient: %s %v", out, err)
	}
	if _, ok := toolMap((&Mail{Style: &StyleConfig{Off: true}}).Tools())["writing_samples"]; ok {
		t.Fatal("off still adds the tool")
	}
}

func toolMap(ts []*agent.Tool) map[string]*agent.Tool {
	m := map[string]*agent.Tool{}
	for _, t := range ts {
		m[t.Def.Name] = t
	}
	return m
}
