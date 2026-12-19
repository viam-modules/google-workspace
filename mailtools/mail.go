package mailtools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/viam-modules/chat-agent/agent"
	"github.com/viam-modules/chat-agent/agent/llm"
	agenttools "github.com/viam-modules/chat-agent/agent/tools"
)

// TextIndexName is the name of the full-text index on messages. An existing
// text index under another name is reused, since Mongo allows only one.
const TextIndexName = "messages_text"

// Mail gives the agent read-only tools over the gmail-syncer messages
// collection. Nothing leaves the machine: queries go to the local Mongo.
type Mail struct {
	Messages *mongo.Collection
	// Accounts limits every query to these mailboxes (empty: all).
	Accounts []string
	// IncludeSpamTrash also searches SPAM and TRASH.
	IncludeSpamTrash bool
	// Now is the clock (tests).
	Now func() time.Time
	// Atts reads attachment text (nil: no read_attachment tool).
	Atts *Attachments
	// userEmails are the user's own addresses (writing_samples); see
	// SetUserEmails.
	emailsMu   sync.Mutex
	userEmails []string
	// Style configures writing_samples (nil: on with defaults).
	Style *StyleConfig
}

// EnsureTextIndex creates the text index used by search_mail if it is
// missing. On a big archive this takes a while; queries fail until done.
func (m *Mail) EnsureTextIndex(ctx context.Context) error {
	// search_mail's exact "to" match also checks cc; without this index
	// that half of the $or scans the collection.
	if _, err := m.Messages.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "cc.address", Value: 1}, {Key: "internalDate", Value: -1}},
	}); err != nil {
		return err
	}
	if has, err := hasTextIndex(ctx, m.Messages); err != nil || has {
		return err // Mongo allows only one text index per collection
	}
	_, err := m.Messages.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{
			{Key: "subject", Value: "text"},
			{Key: "textBody", Value: "text"},
			{Key: "from.name", Value: "text"},
			{Key: "from.address", Value: "text"},
			{Key: "to.name", Value: "text"},
		},
		Options: options.Index().
			SetName(TextIndexName).
			SetWeights(bson.D{
				{Key: "subject", Value: 5}, {Key: "from.name", Value: 3}, {Key: "from.address", Value: 3},
				{Key: "to.name", Value: 2}, {Key: "textBody", Value: 1},
			}).
			SetDefaultLanguage("english").
			SetLanguageOverride("no_language_field"),
	})
	return err
}

// Tools returns search_mail, read_message, read_thread, and (with Atts)
// read_attachment.
func (m *Mail) Tools() []*agent.Tool {
	ts := m.baseTools()
	if m.Atts != nil {
		ts = append(ts, m.attachmentTool())
	}
	if m.Style.on() {
		ts = append(ts, m.styleTool())
	}
	return ts
}

func (m *Mail) baseTools() []*agent.Tool {
	return []*agent.Tool{
		{
			Def: llm.Tool{
				Name: "search_mail",
				Description: "Search the user's email archive. query is full-text (words, \"exact phrases\", -excluded) over " +
					"subjects, bodies, names, and the text of attachments (PDFs, scans, Office files); " +
					"omit it to list the newest mail matching the filters. Returns one line per message with its id and attachments, " +
					"then matches found inside attachments.",
				Parameters: agent.Object(map[string]any{
					"query":   agent.String("full-text search terms"),
					"from":    agent.String("sender name or address contains this"),
					"to":      agent.String("a recipient (to/cc) name or address contains this"),
					"after":   agent.String("only mail on or after this date, YYYY-MM-DD"),
					"before":  agent.String("only mail before this date, YYYY-MM-DD"),
					"label":   agent.String("Gmail label id, e.g. SENT, INBOX, IMPORTANT"),
					"account": agent.String("only this mailbox"),
					"limit":   agent.Integer("max results (default 15, max 50)"),
				}),
			},
			ReadOnly: true,
			Run:      m.search,
		},
		{
			Def: llm.Tool{
				Name:        "read_message",
				Description: "Read one email in full by its id (from search_mail).",
				Parameters:  agent.Object(map[string]any{"id": agent.String("message id")}, "id"),
			},
			ReadOnly: true,
			Run:      m.readMessage,
		},
		{
			Def: llm.Tool{
				Name:        "read_thread",
				Description: "Read a whole email conversation, oldest first, given any message id in it.",
				Parameters:  agent.Object(map[string]any{"id": agent.String("id of any message in the thread")}, "id"),
			},
			ReadOnly: true,
			Run:      m.readThread,
		},
	}
}

type mailDoc struct {
	ID           string     `bson:"_id"`
	Account      string     `bson:"account"`
	ThreadID     string     `bson:"threadId"`
	LabelIDs     []string   `bson:"labelIds"`
	InternalDate time.Time  `bson:"internalDate"`
	Date         time.Time  `bson:"date"`
	Subject      string     `bson:"subject"`
	From         []mailAddr `bson:"from"`
	To           []mailAddr `bson:"to"`
	Cc           []mailAddr `bson:"cc"`
	TextBody     string     `bson:"textBody"`
	HTMLBody     string     `bson:"htmlBody"`
	Attachments  []struct {
		Filename  string `bson:"filename"`
		MimeType  string `bson:"contentType"`
		Size      int64  `bson:"size"`
		ContentID string `bson:"contentId"`
		SHA256    string `bson:"sha256"`
	} `bson:"attachments"`
	Deleted bool `bson:"deleted"`
}

type mailAddr struct {
	Name    string `bson:"name"`
	Address string `bson:"address"`
}

func (a mailAddr) String() string {
	if a.Name == "" {
		return a.Address
	}
	return fmt.Sprintf("%s <%s>", a.Name, a.Address)
}

func addrs(as []mailAddr) string {
	parts := make([]string, len(as))
	for i, a := range as {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func (d *mailDoc) when() time.Time {
	if !d.Date.IsZero() {
		return d.Date
	}
	return d.InternalDate
}

func (d *mailDoc) body() string {
	if strings.TrimSpace(d.TextBody) != "" {
		return d.TextBody
	}
	return htmlToText(d.HTMLBody)
}

var (
	reQuoteOn = regexp.MustCompile(`(?m)^On .{5,200}wrote:\s*$`)
)

func htmlToText(h string) string { return agenttools.HTMLToText(h) }

// stripQuoted drops the quoted history under "On ... wrote:" and ">" lines,
// so a thread doesn't repeat every earlier message.
func stripQuoted(s string) string {
	if loc := reQuoteOn.FindStringIndex(s); loc != nil {
		s = s[:loc[0]]
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), ">") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func snippet(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	return agent.Clip(s, n)
}

func (m *Mail) baseFilter() bson.M {
	q := bson.M{"deleted": bson.M{"$ne": true}}
	if !m.IncludeSpamTrash {
		q["labelIds"] = bson.M{"$nin": bson.A{"SPAM", "TRASH", "DRAFT"}}
	}
	if len(m.Accounts) > 0 {
		q["account"] = bson.M{"$in": m.Accounts}
	}
	return q
}

func parseDay(s string) (time.Time, error) {
	return time.Parse("2006-01-02", strings.TrimSpace(s))
}

func containsCI(field, v string) bson.M {
	return bson.M{field: bson.M{"$regex": regexp.QuoteMeta(v), "$options": "i"}}
}

func (m *Mail) search(ctx context.Context, args string) (string, error) {
	var a struct {
		Query, From, To, After, Before, Label, Account string
		Limit                                          int
	}
	if err := llm.ParseArgs(args, &a); err != nil {
		return "", err
	}
	if a.Limit <= 0 {
		a.Limit = 15
	}
	a.Limit = min(a.Limit, 50)
	q := m.baseFilter()
	var and bson.A
	if a.From != "" {
		if addr, ok := fullAddress(a.From); ok {
			// Exact match uses the from.address index; a substring regex
			// scans the whole archive.
			and = append(and, bson.M{"from.address": addr})
		} else {
			and = append(and, bson.M{"$or": bson.A{containsCI("from.address", a.From), containsCI("from.name", a.From)}})
		}
	}
	if a.To != "" {
		if addr, ok := fullAddress(a.To); ok {
			and = append(and, bson.M{"$or": bson.A{bson.M{"to.address": addr}, bson.M{"cc.address": addr}}})
		} else {
			and = append(and, bson.M{"$or": bson.A{
				containsCI("to.address", a.To), containsCI("to.name", a.To),
				containsCI("cc.address", a.To), containsCI("cc.name", a.To),
			}})
		}
	}
	dates := bson.M{}
	if a.After != "" {
		t, err := parseDay(a.After)
		if err != nil {
			return "", fmt.Errorf("after: want YYYY-MM-DD: %w", err)
		}
		dates["$gte"] = t
	}
	if a.Before != "" {
		t, err := parseDay(a.Before)
		if err != nil {
			return "", fmt.Errorf("before: want YYYY-MM-DD: %w", err)
		}
		dates["$lt"] = t
	}
	if len(dates) > 0 {
		q["internalDate"] = dates
	}
	if a.Label != "" {
		and = append(and, bson.M{"labelIds": strings.ToUpper(a.Label)})
	}
	if a.Account != "" {
		if len(m.Accounts) > 0 && !contains(m.Accounts, a.Account) {
			return "", fmt.Errorf("account %q is not available (have %v)", a.Account, m.Accounts)
		}
		q["account"] = a.Account
	}
	if len(and) > 0 {
		q["$and"] = and
	}
	proj := bson.M{"account": 1, "threadId": 1, "labelIds": 1, "internalDate": 1, "date": 1, "subject": 1, "from": 1, "to": 1, "textBody": 1, "htmlBody": 1, "attachments": 1}
	opts := options.Find().SetLimit(int64(a.Limit)).SetProjection(proj)
	if strings.TrimSpace(a.Query) != "" {
		q["$text"] = bson.M{"$search": a.Query}
		proj["score"] = bson.M{"$meta": "textScore"}
		opts.SetProjection(proj).SetSort(bson.D{{Key: "score", Value: bson.M{"$meta": "textScore"}}})
	} else {
		opts.SetSort(bson.D{{Key: "internalDate", Value: -1}})
	}
	cur, err := m.Messages.Find(ctx, q, opts)
	if err != nil {
		var ce mongo.CommandError
		if errors.As(err, &ce) && strings.Contains(ce.Message, "text index") {
			return "", errors.New("the full-text index is not ready yet (it is built once and can take tens of minutes); search with from/to/dates and no query meanwhile")
		}
		return "", err
	}
	var docs []mailDoc
	if err := cur.All(ctx, &docs); err != nil {
		return "", err
	}
	var b strings.Builder
	if len(docs) == 0 {
		b.WriteString("No messages found.\n")
	} else {
		fmt.Fprintf(&b, "%d messages:\n", len(docs))
	}
	for _, d := range docs {
		fmt.Fprintf(&b, "- id=%s | %s | from %s | to %s | %s | %s",
			d.ID, d.when().Format("2006-01-02 15:04"), addrs(d.From), agent.Clip(addrs(d.To), 120),
			d.Subject, snippet(stripQuoted(d.body()), 200))
		if atts := d.listedAttachments(); len(atts) > 0 {
			names := make([]string, 0, len(atts))
			for _, at := range atts {
				names = append(names, at.Filename)
			}
			fmt.Fprintf(&b, " | attachments: %s", agent.Clip(strings.Join(names, "; "), 300))
		}
		b.WriteString("\n")
	}
	if strings.TrimSpace(a.Query) != "" {
		more, err := m.searchAttachments(ctx, a.Query, q, min(a.Limit, 10))
		if err != nil {
			fmt.Fprintf(&b, "\n(attachment search failed: %v)\n", err)
		}
		b.WriteString(more)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// fullAddress reports whether v is a whole email address, returned
// lowercased as gmail-syncer stores addresses.
func fullAddress(v string) (string, bool) {
	v = strings.ToLower(strings.Trim(strings.TrimSpace(v), "<>"))
	at := strings.IndexByte(v, '@')
	if at <= 0 || at != strings.LastIndexByte(v, '@') || strings.ContainsAny(v, " \t,;") || !strings.Contains(v[at:], ".") {
		return "", false
	}
	return v, true
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func (m *Mail) get(ctx context.Context, id string) (*mailDoc, error) {
	q := m.baseFilter()
	delete(q, "labelIds") // reading a message by id is fine whatever its labels
	q["_id"] = id
	var d mailDoc
	err := m.Messages.FindOne(ctx, q).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, fmt.Errorf("no message with id %q", id)
	}
	return &d, err
}

func (d *mailDoc) render(maxBody int, quoted bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "id: %s\nDate: %s\nFrom: %s\nTo: %s\n", d.ID, d.when().Format(time.RFC1123Z), addrs(d.From), addrs(d.To))
	if len(d.Cc) > 0 {
		fmt.Fprintf(&b, "Cc: %s\n", addrs(d.Cc))
	}
	fmt.Fprintf(&b, "Subject: %s\nLabels: %s\n", d.Subject, strings.Join(d.LabelIDs, ", "))
	for _, at := range d.listedAttachments() {
		fmt.Fprintf(&b, "Attachment %d: %s (%s, %d bytes)\n", at.N, at.Filename, at.MimeType, at.Size)
	}
	body := d.body()
	if !quoted {
		body = stripQuoted(body)
	}
	b.WriteString("\n")
	b.WriteString(agent.TruncateMiddle(body, maxBody))
	return b.String()
}

func (m *Mail) readMessage(ctx context.Context, args string) (string, error) {
	var a struct{ ID string }
	if err := llm.ParseArgs(args, &a); err != nil {
		return "", err
	}
	d, err := m.get(ctx, a.ID)
	if err != nil {
		return "", err
	}
	return d.render(20000, true), nil
}

// maxThread is how many messages read_thread shows.
var maxThread int64 = 100

func (m *Mail) readThread(ctx context.Context, args string) (string, error) {
	var a struct{ ID string }
	if err := llm.ParseArgs(args, &a); err != nil {
		return "", err
	}
	d, err := m.get(ctx, a.ID)
	if err != nil {
		return "", err
	}
	q := m.baseFilter()
	delete(q, "labelIds")
	q["account"] = d.Account
	q["threadId"] = d.ThreadID
	total, err := m.Messages.CountDocuments(ctx, q)
	if err != nil {
		return "", err
	}
	// The newest messages matter most: take the last maxThread, then put
	// them back in order.
	cur, err := m.Messages.Find(ctx, q, options.Find().SetSort(bson.D{{Key: "internalDate", Value: -1}}).SetLimit(maxThread))
	if err != nil {
		return "", err
	}
	var docs []mailDoc
	if err := cur.All(ctx, &docs); err != nil {
		return "", err
	}
	slices.Reverse(docs)
	var b strings.Builder
	if int(total) > len(docs) {
		fmt.Fprintf(&b, "Thread with %d messages; showing the newest %d:\n", total, len(docs))
	} else {
		fmt.Fprintf(&b, "Thread with %d messages:\n", len(docs))
	}
	for i, t := range docs {
		fmt.Fprintf(&b, "\n--- message %d of %d ---\n%s\n", i+1, len(docs), t.render(6000, false))
	}
	return b.String(), nil
}

// hasTextIndex reports whether coll already has a text index, whatever its
// name (an older build, or another tool, may have created it).
func hasTextIndex(ctx context.Context, coll *mongo.Collection) (bool, error) {
	specs, err := coll.Indexes().ListSpecifications(ctx)
	if err != nil {
		return false, err
	}
	for _, s := range specs {
		elems, _ := s.KeysDocument.Elements()
		for _, k := range elems {
			if v, err := k.ValueErr(); err == nil && v.Type == bson.TypeString && v.StringValue() == "text" {
				return true, nil
			}
		}
	}
	return false, nil
}
