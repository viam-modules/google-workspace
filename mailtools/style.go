package mailtools

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/viam-modules/chat-agent/agent"
	"github.com/viam-modules/chat-agent/agent/llm"
)

// StyleConfig is the style_examples attribute: the writing_samples tool,
// which shows the model emails the user wrote so drafts sound like them.
// It is on by default whenever mail is on; models that can't be
// fine-tuned on the user's mail get the user's voice this way instead.
type StyleConfig struct {
	Off bool `json:"off,omitempty"`
	// Count is how many samples a call returns by default (default 12,
	// max 40).
	Count int `json:"count,omitempty"`
	// MaxChars skips samples longer than this after quotes and
	// signatures are stripped (default 1500): long memos say little
	// about everyday tone.
	MaxChars int `json:"max_chars,omitempty"`
}

func (s *StyleConfig) on() bool { return s == nil || !s.Off }

func (s *StyleConfig) count() int {
	if s == nil || s.Count <= 0 {
		return 12
	}
	return min(s.Count, 40)
}

func (s *StyleConfig) maxChars() int {
	if s == nil || s.MaxChars <= 0 {
		return 1500
	}
	return s.MaxChars
}

// PromptStyle goes with the mail prompt when writing_samples is on.
const PromptStyle = ` Writing as the user: before you draft an email, reply, or message for the user, call writing_samples (with the recipient's address when you know it) and match how the user actually writes: length, greeting, sign-off, tone, punctuation. Write it the way they would, not the way an assistant would.`

// minSampleChars drops one-word replies ("thanks", "ok"): they're most
// of anyone's sent mail and show little.
const minSampleChars = 40

// styleScan is how many of the newest sent messages a call looks at.
var styleScan int64 = 600

var (
	reSigDash   = regexp.MustCompile(`(?m)^-- ?$`)
	reMobileSig = regexp.MustCompile(`(?mi)^\s*sent from my .*$`)
	reFwd       = regexp.MustCompile(`(?mi)^-{3,} ?(forwarded|original) message ?-{3,}`)
	reOutlookQ  = regexp.MustCompile(`(?m)^(From|De): .+\n(Sent|Date|Envoyé): `)
)

// ownText is what the user wrote in a sent message: no quoted history,
// forwarded content, or signature. "" when the message was a forward.
func ownText(body string) string {
	if loc := reFwd.FindStringIndex(body); loc != nil {
		body = body[:loc[0]]
	}
	if loc := reOutlookQ.FindStringIndex(body); loc != nil {
		body = body[:loc[0]]
	}
	body = stripQuoted(body)
	if loc := reSigDash.FindStringIndex(body); loc != nil {
		body = body[:loc[0]]
	}
	body = reMobileSig.ReplaceAllString(body, "")
	return strings.TrimSpace(body)
}

func (m *Mail) styleTool() *agent.Tool {
	return &agent.Tool{
		Def: llm.Tool{
			Name: "writing_samples",
			Description: "Emails the user wrote themselves (newest first, quotes and signatures removed), to copy their voice " +
				"when drafting for them. Pass to (a recipient's address or name) to get what the user wrote to that person first; " +
				"other recent samples fill the rest.",
			Parameters: agent.Object(map[string]any{
				"to":    agent.String("recipient address or name to prefer"),
				"count": agent.Integer("how many samples (default 12, max 40)"),
			}),
		},
		ReadOnly: true,
		Run:      m.writingSamples,
	}
}

// SetUserEmails sets the user's own addresses: writing_samples only
// shows sent mail from them (a shared mailbox's SENT holds others' mail).
func (m *Mail) SetUserEmails(emails []string) {
	m.emailsMu.Lock()
	defer m.emailsMu.Unlock()
	m.userEmails = slices.Clone(emails)
}

func (m *Mail) sentFilter() bson.M {
	q := m.baseFilter()
	q["labelIds"] = "SENT"
	m.emailsMu.Lock()
	defer m.emailsMu.Unlock()
	if len(m.userEmails) > 0 {
		// from.address is indexed with internalDate; SENT alone isn't.
		emails := make(bson.A, len(m.userEmails))
		for i, e := range m.userEmails {
			emails[i] = strings.ToLower(e)
		}
		q["from.address"] = bson.M{"$in": emails}
	}
	return q
}

type styleSample struct {
	when    time.Time
	to      string
	subject string
	text    string
}

func (m *Mail) samples(ctx context.Context, q bson.M, want int, seen map[string]bool) ([]styleSample, error) {
	cur, err := m.Messages.Find(ctx, q, options.Find().
		SetSort(bson.D{{Key: "internalDate", Value: -1}}).
		SetLimit(styleScan).
		SetProjection(bson.M{"threadId": 1, "internalDate": 1, "date": 1, "subject": 1, "to": 1, "textBody": 1, "htmlBody": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	maxChars := m.Style.maxChars()
	perThread := map[string]int{}
	var out []styleSample
	for len(out) < want && cur.Next(ctx) {
		var d mailDoc
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		if seen[d.ID] || perThread[d.ThreadID] >= 1 {
			continue
		}
		text := ownText(d.body())
		if n := len([]rune(text)); n < minSampleChars || n > maxChars {
			continue
		}
		seen[d.ID] = true
		perThread[d.ThreadID]++
		out = append(out, styleSample{when: d.when(), to: addrs(d.To), subject: d.Subject, text: text})
	}
	return out, cur.Err()
}

func (m *Mail) writingSamples(ctx context.Context, args string) (string, error) {
	var a struct {
		To    string
		Count int
	}
	if err := llm.ParseArgs(args, &a); err != nil {
		return "", err
	}
	want := a.Count
	if want <= 0 {
		want = m.Style.count()
	}
	want = min(want, 40)
	seen := map[string]bool{}
	var got []styleSample
	if to := strings.TrimSpace(a.To); to != "" {
		q := m.sentFilter()
		if addr, ok := fullAddress(to); ok {
			q["to.address"] = addr
		} else {
			q["$or"] = bson.A{containsCI("to.address", to), containsCI("to.name", to)}
		}
		s, err := m.samples(ctx, q, want, seen)
		if err != nil {
			return "", err
		}
		got = s
	}
	toRecipient := len(got)
	if len(got) < want {
		s, err := m.samples(ctx, m.sentFilter(), want-len(got), seen)
		if err != nil {
			return "", err
		}
		got = append(got, s...)
	}
	if len(got) == 0 {
		return "No samples: found no sent mail written by the user.", nil
	}
	var b strings.Builder
	switch {
	case a.To == "":
		fmt.Fprintf(&b, "%d emails the user wrote:\n", len(got))
	case toRecipient == 0:
		fmt.Fprintf(&b, "Nothing the user wrote to %q; %d other emails they wrote:\n", a.To, len(got))
	default:
		fmt.Fprintf(&b, "%d emails the user wrote to %q, then %d others:\n", toRecipient, a.To, len(got)-toRecipient)
	}
	for i, s := range got {
		fmt.Fprintf(&b, "\n--- %d. %s to %s, %q\n%s\n", i+1, s.when.Format("2006-01-02"), s.to, s.subject, s.text)
	}
	return b.String(), nil
}
