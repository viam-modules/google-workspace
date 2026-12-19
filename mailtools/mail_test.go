package mailtools

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/viam-modules/chat-agent/agent"
)

func TestFullAddress(t *testing.T) {
	for in, want := range map[string]string{"Bob@Acme.com": "bob@acme.com", " <bob@acme.com> ": "bob@acme.com", "bob": "", "@acme.com": "", "bob@acme": "", "a@b.com, c@d.com": ""} {
		got, ok := fullAddress(in)
		if got != want || ok != (want != "") {
			t.Fatalf("%q: %q %v", in, got, ok)
		}
	}
}

func TestStripQuotedAndHTML(t *testing.T) {
	s := "Sounds good.\n\nOn Tue, Mar 3, 2026 at 9:00 AM Bob <b@x.com> wrote:\n> old stuff\n"
	if got := stripQuoted(s); got != "Sounds good." {
		t.Fatalf("%q", got)
	}
	if got := htmlToText("<p>Hi&nbsp;there</p><style>x{}</style><div>Second</div>"); !strings.Contains(got, "Hi") || !strings.Contains(got, "Second") || strings.Contains(got, "x{}") {
		t.Fatalf("%q", got)
	}
}

func testMongo(t *testing.T) (*mongo.Client, string) {
	t.Helper()
	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("MONGODB_TEST_URI must be set in CI")
		}
		t.Skip("set MONGODB_TEST_URI (e.g. mongodb://localhost:27017) to run Mongo tests")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := "gw_mail_test_" + agent.NewID()
	t.Cleanup(func() {
		ctx := context.Background()
		_ = client.Database(db).Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	return client, db
}

func day(s string) time.Time {
	t, _ := time.Parse("2006-01-02 15:04", s)
	return t
}

func seed(t *testing.T, coll *mongo.Collection) {
	t.Helper()
	docs := []any{
		bson.M{"_id": "me@x.com/1", "account": "me@x.com", "threadId": "t1", "labelIds": bson.A{"INBOX"},
			"internalDate": day("2026-03-03 09:00"), "subject": "Lisbon offsite",
			"from": bson.A{bson.M{"name": "Bob Smith", "address": "bob@acme.com"}}, "to": bson.A{bson.M{"address": "me@x.com"}},
			"textBody": "Can we do the offsite in Lisbon on May 12?", "deleted": false},
		bson.M{"_id": "me@x.com/2", "account": "me@x.com", "threadId": "t1", "labelIds": bson.A{"SENT"},
			"internalDate": day("2026-03-03 10:00"), "subject": "Re: Lisbon offsite",
			"from": bson.A{bson.M{"address": "me@x.com"}}, "to": bson.A{bson.M{"name": "Bob Smith", "address": "bob@acme.com"}},
			"textBody": "May 12 works.\n\nOn Tue, Mar 3, 2026 Bob wrote:\n> Can we do the offsite in Lisbon on May 12?", "deleted": false},
		bson.M{"_id": "me@x.com/3", "account": "me@x.com", "threadId": "t2", "labelIds": bson.A{"SPAM"},
			"internalDate": day("2026-03-04 10:00"), "subject": "Lisbon villas cheap", "textBody": "lisbon", "deleted": false},
		bson.M{"_id": "other@x.com/4", "account": "other@x.com", "threadId": "t3", "labelIds": bson.A{"INBOX"},
			"internalDate": day("2026-03-05 10:00"), "subject": "Lisbon trip", "htmlBody": "<p>Lisbon <b>flights</b></p>", "deleted": false},
	}
	if _, err := coll.InsertMany(context.Background(), docs); err != nil {
		t.Fatal(err)
	}
}

func TestMailTools(t *testing.T) {
	client, db := testMongo(t)
	ctx := context.Background()
	coll := client.Database(db).Collection("messages")
	seed(t, coll)
	m := &Mail{Messages: coll, Accounts: []string{"me@x.com"}}
	if err := m.EnsureTextIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.EnsureTextIndex(ctx); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	tools := map[string]*agent.Tool{}
	for _, tl := range m.Tools() {
		tools[tl.Def.Name] = tl
	}
	out, err := tools["search_mail"].Run(ctx, `{"query":"lisbon"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "2 messages") || strings.Contains(out, "villas") || strings.Contains(out, "other@x.com") {
		t.Fatalf("search: %s", out)
	}
	out, err = tools["search_mail"].Run(ctx, `{"from":"bob","after":"2026-03-01","before":"2026-03-04"}`)
	if err != nil || !strings.Contains(out, "1 messages") || !strings.Contains(out, "id=me@x.com/1") {
		t.Fatalf("filter search: %s %v", out, err)
	}
	out, err = tools["search_mail"].Run(ctx, `{"from":"BOB@acme.com"}`)
	if err != nil || !strings.Contains(out, "id=me@x.com/1") {
		t.Fatalf("exact address search: %s %v", out, err)
	}
	out, err = tools["search_mail"].Run(ctx, `{"label":"sent"}`)
	if err != nil || !strings.Contains(out, "id=me@x.com/2") || strings.Contains(out, "Can we do") {
		t.Fatalf("label search (quotes stripped from snippet): %s %v", out, err)
	}
	if _, err := tools["search_mail"].Run(ctx, `{"account":"other@x.com"}`); err == nil {
		t.Fatal("searched an account outside the allowed list")
	}
	out, err = tools["read_message"].Run(ctx, `{"id":"me@x.com/1"}`)
	if err != nil || !strings.Contains(out, "Bob Smith <bob@acme.com>") || !strings.Contains(out, "May 12?") {
		t.Fatalf("read: %s %v", out, err)
	}
	if _, err := tools["read_message"].Run(ctx, `{"id":"other@x.com/4"}`); err == nil {
		t.Fatal("read a message outside the allowed accounts")
	}
	out, err = tools["read_thread"].Run(ctx, `{"id":"me@x.com/2"}`)
	if err != nil || !strings.Contains(out, "Thread with 2 messages") || strings.Index(out, "Can we do") > strings.Index(out, "May 12 works") {
		t.Fatalf("thread: %s %v", out, err)
	}
	maxThread = 1
	out, err = tools["read_thread"].Run(ctx, `{"id":"me@x.com/1"}`)
	maxThread = 100
	if err != nil || !strings.Contains(out, "Thread with 2 messages; showing the newest 1") || !strings.Contains(out, "May 12 works") {
		t.Fatalf("long thread keeps the newest: %s %v", out, err)
	}
	m.Accounts = nil
	out, err = tools["read_message"].Run(ctx, `{"id":"other@x.com/4"}`)
	if err != nil || !strings.Contains(out, "Lisbon flights") {
		t.Fatalf("html fallback: %s %v", out, err)
	}
}
