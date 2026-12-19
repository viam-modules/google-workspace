package gmailsyncer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"golang.org/x/oauth2"
)

// fakeGmail is an in-memory mailbox with a history log.
type fakeGmail struct {
	mu        sync.Mutex
	email     string
	msgs      map[string]*RawMessage
	history   []fakeHistory
	historyID uint64
	minHist   uint64 // history ids below this are "expired"
	pageSize  int
	getCalls  int
	failOnce  map[string]bool
}

type fakeHistory struct {
	id uint64
	ev HistoryEvent
}

func newFakeGmail() *fakeGmail {
	return &fakeGmail{
		email: "me@example.com", msgs: map[string]*RawMessage{}, historyID: 100, pageSize: 3, failOnce: map[string]bool{},
	}
}

func (f *fakeGmail) add(id string, raw []byte, labels ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.historyID++
	f.msgs[id] = &RawMessage{
		ID: id, ThreadID: "t-" + id, LabelIDs: labels, HistoryID: f.historyID,
		InternalDate: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), SizeEstimate: int64(len(raw)), Raw: raw,
	}
	f.history = append(f.history, fakeHistory{f.historyID, HistoryEvent{Type: HistoryAdded, MessageID: id}})
}

func (f *fakeGmail) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.historyID++
	delete(f.msgs, id)
	f.history = append(f.history, fakeHistory{f.historyID, HistoryEvent{Type: HistoryDeleted, MessageID: id}})
}

func (f *fakeGmail) relabel(id string, labels ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.historyID++
	f.msgs[id].LabelIDs = labels
	f.history = append(f.history, fakeHistory{f.historyID, HistoryEvent{Type: HistoryLabels, MessageID: id, LabelIDs: labels}})
}

func (f *fakeGmail) Profile(context.Context) (*Profile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &Profile{Email: f.email, HistoryID: f.historyID, MessagesTotal: int64(len(f.msgs))}, nil
}

func (f *fakeGmail) ListMessageIDs(_ context.Context, _ string, _ bool, pageToken string) ([]string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.msgs))
	for id := range f.msgs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	start := 0
	if pageToken != "" {
		fmt.Sscan(pageToken, &start)
	}
	end := min(start+f.pageSize, len(ids))
	next := ""
	if end < len(ids) {
		next = fmt.Sprint(end)
	}
	return ids[start:end], next, nil
}

func (f *fakeGmail) GetRaw(_ context.Context, id string) (*RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.failOnce[id] {
		delete(f.failOnce, id)
		return nil, fmt.Errorf("transient failure for %s", id)
	}
	m, ok := f.msgs[id]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *m
	return &cp, nil
}

func (f *fakeGmail) History(_ context.Context, start uint64, pageToken string) (*HistoryPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if start < f.minHist {
		return nil, ErrHistoryExpired
	}
	var evs []HistoryEvent
	for _, h := range f.history {
		if h.id > start {
			evs = append(evs, h.ev)
		}
	}
	return &HistoryPage{Events: evs, HistoryID: f.historyID}, nil
}

func (f *fakeGmail) Labels(context.Context) ([]Label, error) {
	return []Label{{ID: "INBOX", Name: "INBOX", Type: "system"}, {ID: "Label_1", Name: "family", Type: "user"}}, nil
}

func testStore(t *testing.T) *Store {
	t.Helper()
	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("MONGODB_TEST_URI must be set in CI")
		}
		t.Skip("set MONGODB_TEST_URI (e.g. mongodb://localhost:27017) to run Mongo tests")
	}
	ctx := context.Background()
	dbName := fmt.Sprintf("gw_test_%d", time.Now().UnixNano())
	s, err := OpenStore(ctx, uri, dbName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Use a fresh connection: the test may already have closed s.
		_ = s.Close(context.Background())
		if s2, err := OpenStore(context.Background(), uri, dbName); err == nil {
			_ = s2.Database().Drop(context.Background())
			_ = s2.Close(context.Background())
		}
	})
	return s
}

func msgWithAttachment(subject, attachment string) []byte {
	return crlf(fmt.Sprintf(`From: a@example.com
To: b@example.com
Subject: %s
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="b"

--b
Content-Type: text/plain

body of %s
--b
Content-Type: application/octet-stream
Content-Disposition: attachment; filename="file.bin"

%s
--b--
`, subject, subject, attachment))
}

func getDoc(t *testing.T, s *Store, id string) *MessageDoc {
	t.Helper()
	return getAccountDoc(t, s, "me@example.com", id)
}

func getAccountDoc(t *testing.T, s *Store, account, id string) *MessageDoc {
	t.Helper()
	var d MessageDoc
	if err := s.messages.FindOne(context.Background(), bson.M{"_id": DocID(account, id)}).Decode(&d); err != nil {
		t.Fatalf("message %s: %v", id, err)
	}
	return &d
}

func TestBackfillAndIncremental(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	fg := newFakeGmail()
	for i := range 7 {
		// m0..m6; attachments repeat so dedup is exercised.
		fg.add(fmt.Sprintf("m%d", i), msgWithAttachment(fmt.Sprintf("s%d", i), fmt.Sprintf("payload-%d", i%3)), "INBOX")
	}
	fg.failOnce["m4"] = true

	sy := NewSyncer(fg, store, Settings{Workers: 3}, logging.NewTestLogger(t))

	// First pass: m4 fails transiently, so backfill must not be marked complete.
	if err := sy.SyncOnce(ctx); err == nil {
		t.Fatal("expected failure from transient error")
	}
	st, err := store.LoadState(ctx, "me@example.com")
	if err != nil || st == nil || st.BackfillComplete {
		t.Fatalf("state after failed backfill: %+v %v", st, err)
	}
	startHID := st.BackfillStartHID

	// Second pass resumes and only fetches the missing message.
	calls := fg.getCalls
	if err := sy.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := fg.getCalls - calls; got != 1 {
		t.Errorf("resume fetched %d messages, want 1", got)
	}
	st, _ = store.LoadState(ctx, "me@example.com")
	if !st.BackfillComplete || st.HistoryID < startHID {
		t.Fatalf("state after backfill: %+v", st)
	}

	n, _ := store.messages.CountDocuments(ctx, bson.M{})
	if n != 7 {
		t.Fatalf("stored %d messages, want 7", n)
	}
	d := getDoc(t, store, "m1")
	if d.Subject != "s1" || d.TextBody == "" || len(d.Attachments) != 1 || d.Account != "me@example.com" {
		t.Fatalf("bad doc: %+v", d)
	}
	data, err := store.ReadAttachment(ctx, d.Attachments[0].SHA256)
	if err != nil || string(data) != "payload-1" {
		t.Fatalf("attachment = %q, %v", data, err)
	}
	raw, err := store.ReadRaw(ctx, "me@example.com", "m1")
	if err != nil || string(raw) != string(fg.msgs["m1"].Raw) {
		t.Fatalf("raw mismatch: %v", err)
	}
	atts, _ := store.attachments.GetFilesCollection().CountDocuments(ctx, bson.M{})
	if atts != 3 {
		t.Errorf("attachment files = %d, want 3 (deduplicated)", atts)
	}
	labels, _ := store.labels.CountDocuments(ctx, bson.M{"account": "me@example.com"})
	if labels != 2 {
		t.Errorf("labels = %d", labels)
	}

	// Incremental: add, delete, relabel.
	fg.add("m7", msgWithAttachment("s7", "new-payload"), "INBOX")
	fg.remove("m2")
	fg.relabel("m3", "Label_1")
	calls = fg.getCalls
	if err := sy.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := fg.getCalls - calls; got != 1 {
		t.Errorf("incremental fetched %d, want 1", got)
	}
	if d := getDoc(t, store, "m7"); d.Subject != "s7" {
		t.Errorf("m7 = %+v", d)
	}
	if d := getDoc(t, store, "m2"); !d.Deleted || d.DeletedAt == nil {
		t.Errorf("m2 should be marked deleted: %+v", d)
	}
	if d := getDoc(t, store, "m3"); len(d.LabelIDs) != 1 || d.LabelIDs[0] != "Label_1" {
		t.Errorf("m3 labels = %v", d.LabelIDs)
	}

	// A message added then deleted before we sync is never fetched.
	fg.add("m8", msgWithAttachment("s8", "x"))
	fg.remove("m8")
	if err := sy.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// Expired history triggers a rescan that picks up anything missing.
	fg.mu.Lock()
	fg.minHist = fg.historyID + 1
	fg.mu.Unlock()
	fg.add("m9", msgWithAttachment("s9", "y"))
	fg.mu.Lock()
	fg.minHist = fg.historyID + 1 // even the new history is unavailable
	fg.mu.Unlock()
	if err := sy.SyncOnce(ctx); err == nil {
		// incremental after rescan also hits expired history; that's reported as an error
		t.Log("sync after expiry succeeded")
	}
	fg.mu.Lock()
	fg.minHist = 0
	fg.mu.Unlock()
	if err := sy.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if d := getDoc(t, store, "m9"); d.Subject != "s9" {
		t.Errorf("m9 = %+v", d)
	}

	status := sy.Status()
	if status["account"] != "me@example.com" || status["last_error"] != "" {
		t.Errorf("status = %v", status)
	}
}

// fakeGoogleToken serves the OAuth token endpoint.
// lastExchangeRedirect is the redirect_uri of the last code exchange fakeGoogleToken saw.
var lastExchangeRedirect atomic.Value

func fakeGoogleToken(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "authorization_code" {
			lastExchangeRedirect.Store(r.Form.Get("redirect_uri"))
		}
		if r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") != "good-code" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func waitFor(t *testing.T, c resource.Resource, cond func(map[string]interface{}) bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, err := c.DoCommand(context.Background(), map[string]interface{}{"command": "status"})
		if err != nil {
			t.Fatal(err)
		}
		if cond(st) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met; status = %v", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestComponentAuthWizardAndDoCommand(t *testing.T) {
	store := testStore(t)
	fg := newFakeGmail()
	fg.add("a", msgWithAttachment("hello", "att"), "INBOX")

	srv := fakeGoogleToken(t)
	oauthConf, err := OAuthConfig("", "client-id", "client-secret")
	if err != nil {
		t.Fatal(err)
	}
	oauthConf.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.example/auth", TokenURL: srv.URL}
	tokenPath := filepath.Join(t.TempDir(), "sub", "token.json")
	factory := func(context.Context, *http.Client) (GmailAPI, error) { return fg, nil }
	settings := Settings{Workers: 2, PollInterval: time.Hour, RefreshTokenTTL: 7 * 24 * time.Hour}
	ctx := context.Background()

	c := newComponentWith(generic.Named("gmail"), store, oauthConf, tokenPath, settings, factory, logging.NewTestLogger(t))
	if err := c.startFromSavedToken(); err != nil {
		t.Fatal(err)
	}
	st, _ := c.DoCommand(ctx, map[string]interface{}{"command": "status"})
	if st["phase"] != "needs_auth" || st["needs_auth"] != true || st["model"] != Model.String() {
		t.Fatalf("status before auth = %v", st)
	}
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "sync_now"}); err == nil {
		t.Error("sync_now before auth should fail")
	}
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "auth_code", "code": "good-code"}); err == nil {
		t.Error("auth_code before auth_url should fail")
	}

	res, err := c.DoCommand(ctx, map[string]interface{}{"command": "auth_url"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(res["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("access_type") != "offline" || q.Get("redirect_uri") != DefaultRedirectURL || q.Get("client_id") != "client-id" {
		t.Fatalf("bad auth url %s", u)
	}
	state := q.Get("state")

	if _, err := c.DoCommand(ctx, map[string]interface{}{
		"command": "auth_code", "code": DefaultRedirectURL + "?code=good-code&state=wrong",
	}); err == nil {
		t.Error("expected state mismatch")
	}
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "auth_code", "code": "bad-code"}); err == nil {
		t.Error("expected exchange failure")
	}
	res, err = c.DoCommand(ctx, map[string]interface{}{
		"command": "auth_code", "code": DefaultRedirectURL + "?state=" + state + "&code=good-code&scope=x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res["authorized"] != true {
		t.Fatalf("auth_code result = %v", res)
	}
	tok, err := LoadToken(tokenPath)
	if err != nil || tok == nil || tok.RefreshToken != "rt" {
		t.Fatalf("saved token = %+v, %v", tok, err)
	}
	if fi, err := os.Stat(tokenPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode: %v %v", fi, err)
	}
	exp, err := time.Parse(time.RFC3339, fmt.Sprint(res["auth_expires_at"]))
	if err != nil || time.Until(exp) < 6*24*time.Hour || time.Until(exp) > 8*24*time.Hour {
		t.Errorf("auth_expires_at = %v, want about 7 days out", res["auth_expires_at"])
	}
	if st, _ := c.DoCommand(ctx, map[string]interface{}{"command": "status"}); st["auth_expires_at"] != res["auth_expires_at"] || st["signed_in_at"] == nil {
		t.Errorf("status sign-in times = %v / %v", st["signed_in_at"], st["auth_expires_at"])
	}

	waitFor(t, c, func(st map[string]interface{}) bool {
		return st["stored_messages"] == int64(1) && st["last_sync_at"] != nil
	})
	fg.add("b", msgWithAttachment("second", "att2"))
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "sync_now"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, func(st map[string]interface{}) bool { return st["stored_messages"] == int64(2) })
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "bogus"}); err == nil {
		t.Error("expected error for unknown command")
	}

	if st, _ := c.DoCommand(ctx, map[string]interface{}{"command": "status"}); st["needs_auth"] != false {
		t.Errorf("needs_auth while syncing: %v", st)
	}

	// The web app's redirect back to itself must be loopback.
	if _, err := c.DoCommand(ctx, map[string]interface{}{
		"command": "auth_url", "redirect_url": "https://evil.example/accounts.html",
	}); err == nil {
		t.Error("accepted a non-loopback redirect_url")
	}

	// Re-running the wizard while syncing restarts cleanly, here with the web app's redirect.
	const webRedirect = "http://localhost:8888/accounts.html"
	res, err = c.DoCommand(ctx, map[string]interface{}{"command": "auth_url", "redirect_url": webRedirect})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(res["url"].(string))
	if u.Query().Get("redirect_uri") != webRedirect || res["state"] != u.Query().Get("state") {
		t.Fatalf("auth url %s, result %v", u, res)
	}
	if _, err := c.DoCommand(ctx, map[string]interface{}{
		"command": "auth_code", "code": webRedirect + "?code=good-code&state=" + u.Query().Get("state"),
	}); err != nil {
		t.Fatal(err)
	}
	if got := lastExchangeRedirect.Load(); got != webRedirect {
		t.Errorf("code exchanged with redirect_uri %v, want %s", got, webRedirect)
	}
	waitFor(t, c, func(st map[string]interface{}) bool {
		return st["stored_messages"] == int64(2) && st["last_sync_at"] != nil
	})
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// A new instance (e.g. after a restart) picks up the saved token by itself.
	store2, err := OpenStore(ctx, os.Getenv("MONGODB_TEST_URI"), store.Database().Name())
	if err != nil {
		t.Fatal(err)
	}
	fg.add("c", msgWithAttachment("third", "att3"))
	c2 := newComponentWith(generic.Named("gmail"), store2, oauthConf, tokenPath, settings, factory, logging.NewTestLogger(t))
	defer func() { _ = c2.Close(ctx) }()
	if err := c2.startFromSavedToken(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c2, func(st map[string]interface{}) bool { return st["stored_messages"] == int64(3) })
}

func TestNewTokenMeta(t *testing.T) {
	now := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
	tok := &oauth2.Token{RefreshToken: "rt"}
	if m := NewTokenMeta(tok, now, 7*24*time.Hour); m.RefreshExpiresAt == nil || !m.RefreshExpiresAt.Equal(now.Add(7*24*time.Hour)) {
		t.Errorf("default ttl: %+v", m)
	}
	if m := NewTokenMeta(tok, now, 0); m.RefreshExpiresAt != nil {
		t.Errorf("ttl 0 should not expire: %+v", m)
	}
	google := tok.WithExtra(map[string]interface{}{"refresh_token_expires_in": float64(3600)})
	if m := NewTokenMeta(google, now, 7*24*time.Hour); m.RefreshExpiresAt == nil || !m.RefreshExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("google's lifetime should win: %+v", m)
	}
	path := filepath.Join(t.TempDir(), "tok.json")
	if LoadTokenMeta(path) != nil {
		t.Error("meta without a sidecar")
	}
	m := NewTokenMeta(tok, now, time.Hour)
	if err := SaveTokenMeta(path, m); err != nil {
		t.Fatal(err)
	}
	if got := LoadTokenMeta(path); got == nil || !got.SignedInAt.Equal(now) || !got.RefreshExpiresAt.Equal(*m.RefreshExpiresAt) {
		t.Errorf("round trip: %+v", got)
	}
}

func TestCheckRedirectURL(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:8085/", "http://localhost:8888/accounts.html", "http://[::1]:9/x"} {
		if err := CheckRedirectURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"https://localhost/", "http://example.com/", "http://127.0.0.1.evil.com/", "http://u@localhost/",
		"http://localhost/?x=1", "http://localhost/#f", "localhost:8888",
	} {
		if err := CheckRedirectURL(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestParseAuthResponse(t *testing.T) {
	for _, tc := range []struct {
		in, state, want string
		wantErr         bool
	}{
		{"4/abc", "s", "4/abc", false},
		{"  4/abc \n", "s", "4/abc", false},
		{"http://127.0.0.1:8085/?state=s&code=4%2Fabc&scope=x", "s", "4/abc", false},
		{"http://127.0.0.1:8085/?state=t&code=4%2Fabc", "s", "", true},
		{"http://127.0.0.1:8085/?error=access_denied&state=s", "s", "", true},
		{"", "s", "", true},
	} {
		got, err := ParseAuthResponse(tc.in, tc.state)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("ParseAuthResponse(%q) = %q, %v", tc.in, got, err)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	if _, _, err := (&Config{}).Validate("x"); err == nil {
		t.Error("expected error for empty config")
	}
	if _, _, err := (&Config{ClientID: "id"}).Validate("x"); err == nil {
		t.Error("expected error without client_secret")
	}
	if _, _, err := (&Config{CredentialsFile: "c.json"}).Validate("x"); err != nil {
		t.Error(err)
	}
	c := &Config{ClientID: "id", ClientSecret: "secret"}
	if _, _, err := c.Validate("x"); err != nil {
		t.Error(err)
	}
	t.Setenv("VIAM_MODULE_DATA", "/data/mod")
	if got := c.tokenFile("gmail-a"); got != "/data/mod/gmail-token-gmail-a.json" {
		t.Errorf("token file = %s", got)
	}
	s := c.settings()
	if s.Workers != DefaultWorkers || !s.IncludeSpamTrash || s.PollInterval != time.Minute {
		t.Errorf("defaults wrong: %+v", s)
	}
	if c.mongoURI() != DefaultMongoURI || c.database() != DefaultDatabase || c.quota() != DefaultQuotaUnitsPerS {
		t.Error("store defaults wrong")
	}
}

func TestTwoAccountsShareDatabase(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	a, b := newFakeGmail(), newFakeGmail()
	a.email, b.email = "a@example.com", "b@example.com"
	// Same Gmail ids in both mailboxes, different content.
	a.add("x1", msgWithAttachment("from a", "shared-bytes"), "INBOX")
	b.add("x1", msgWithAttachment("from b", "shared-bytes"), "INBOX")
	b.add("x2", msgWithAttachment("only b", "b-bytes"), "INBOX")

	sa := NewSyncer(a, store, Settings{Workers: 2}, logging.NewTestLogger(t))
	sb := NewSyncer(b, store, Settings{Workers: 2}, logging.NewTestLogger(t))
	var wg sync.WaitGroup
	for _, sy := range []*Syncer{sa, sb} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sy.SyncOnce(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if d := getAccountDoc(t, store, "a@example.com", "x1"); d.Subject != "from a" || d.GmailID != "x1" {
		t.Errorf("a/x1 = %+v", d)
	}
	if d := getAccountDoc(t, store, "b@example.com", "x1"); d.Subject != "from b" {
		t.Errorf("b/x1 = %+v", d)
	}
	rawA, _ := store.ReadRaw(ctx, "a@example.com", "x1")
	rawB, _ := store.ReadRaw(ctx, "b@example.com", "x1")
	if string(rawA) == string(rawB) || len(rawA) == 0 {
		t.Error("raw messages collided across accounts")
	}
	ca, _ := store.Counts(ctx, "a@example.com")
	cb, _ := store.Counts(ctx, "b@example.com")
	if ca["messages"] != int64(1) || cb["messages"] != int64(2) {
		t.Errorf("counts a=%v b=%v", ca, cb)
	}
	// Identical attachment bytes are stored once across accounts.
	if n, _ := store.attachments.GetFilesCollection().CountDocuments(ctx, bson.M{}); n != 2 {
		t.Errorf("attachment files = %d, want 2", n)
	}

	// Deleting x1 in mailbox a must not touch b's x1.
	a.remove("x1")
	if err := sa.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !getAccountDoc(t, store, "a@example.com", "x1").Deleted || getAccountDoc(t, store, "b@example.com", "x1").Deleted {
		t.Error("delete leaked across accounts")
	}
}

func TestMigrateLegacyIDs(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	// Simulate the v1 layout: _id = bare Gmail id, raw file keyed by it, no gmailId field.
	if _, err := store.messages.InsertOne(ctx, bson.M{"_id": "old1", "account": "me@example.com", "subject": "legacy"}); err != nil {
		t.Fatal(err)
	}
	if err := upload(ctx, store.raw, "old1", "old1.eml", []byte("raw-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := store.migrateLegacyIDs(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.migrateLegacyIDs(ctx); err != nil { // idempotent
		t.Fatal(err)
	}
	if d := getDoc(t, store, "old1"); d.GmailID != "old1" || d.Subject != "legacy" {
		t.Errorf("migrated doc = %+v", d)
	}
	if n, _ := store.messages.CountDocuments(ctx, bson.M{"_id": "old1"}); n != 0 {
		t.Error("legacy doc not removed")
	}
	raw, err := store.ReadRaw(ctx, "me@example.com", "old1")
	if err != nil || string(raw) != "raw-bytes" {
		t.Errorf("raw after migration = %q, %v", raw, err)
	}
	have, _ := store.ExistingIDs(ctx, "me@example.com", []string{"old1", "nope"})
	if !have["old1"] || have["nope"] {
		t.Errorf("ExistingIDs = %v", have)
	}
	if err := store.ensureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyTokenAdopted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("VIAM_MODULE_DATA", dir)
	if err := os.WriteFile(filepath.Join(dir, "gmail-token.json"), []byte(`{"refresh_token":"rt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Config{ClientID: "id", ClientSecret: "s"}
	path := c.tokenFile("gmail-syncer")
	tok, err := LoadToken(path)
	if err != nil || tok == nil || tok.RefreshToken != "rt" {
		t.Fatalf("token not adopted: %v %v", tok, err)
	}
	// A second component doesn't get it.
	if tok, _ := LoadToken(c.tokenFile("gmail-other")); tok != nil {
		t.Error("second component should need its own auth")
	}
}

func TestPoisonMessageIsSkipped(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	fg := newFakeGmail()
	fg.add("good", msgWithAttachment("ok", "x"), "INBOX")
	fg.add("bad", nil, "INBOX") // Gmail hands back an empty message every time
	// A transient Gmail error must never count toward giving up.
	fg.failOnce["good"] = true

	sy := NewSyncer(fg, store, Settings{Workers: 2}, logging.NewTestLogger(t))
	for pass := 1; pass < maxStrikes; pass++ {
		if err := sy.SyncOnce(ctx); err == nil {
			t.Fatalf("pass %d: expected the bad message to fail", pass)
		}
	}
	if err := sy.SyncOnce(ctx); err != nil {
		t.Fatalf("pass %d should give up on the bad message: %v", maxStrikes, err)
	}
	st, _ := store.LoadState(ctx, "me@example.com")
	if !st.BackfillComplete {
		t.Fatal("backfill never completed")
	}
	getDoc(t, store, "good")
	var rec bson.M
	if err := store.skipped.FindOne(ctx, bson.M{"_id": DocID("me@example.com", "bad")}).Decode(&rec); err != nil || rec["attempts"] != int32(maxStrikes) {
		t.Fatalf("skip record %v %v", rec, err)
	}
	// A new syncer (module restart) doesn't fetch it again.
	calls := fg.getCalls
	fg.add("new", msgWithAttachment("new", "y"), "INBOX")
	sy2 := NewSyncer(fg, store, Settings{Workers: 2}, logging.NewTestLogger(t))
	if err := sy2.SyncOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := fg.getCalls - calls; got != 1 {
		t.Fatalf("fetched %d messages after restart, want 1 (only the new one)", got)
	}
}
