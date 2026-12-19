package gmailsyncer

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// ErrHistoryExpired means the stored historyId is too old for history.list and a rescan is needed.
var ErrHistoryExpired = errors.New("gmail history id expired")

// ErrNotFound means the message no longer exists in Gmail.
var ErrNotFound = errors.New("gmail message not found")

// RawMessage is one message fetched with format=RAW (the full RFC 822 bytes, attachments included).
type RawMessage struct {
	ID           string
	ThreadID     string
	LabelIDs     []string
	HistoryID    uint64
	InternalDate int64 // ms since epoch
	SizeEstimate int64
	Raw          []byte
}

// Profile is the account's Gmail profile.
type Profile struct {
	Email         string
	HistoryID     uint64
	MessagesTotal int64
}

// HistoryEventType is the kind of change in a history record.
type HistoryEventType int

// History event types.
const (
	HistoryAdded HistoryEventType = iota
	HistoryDeleted
	HistoryLabels
)

// HistoryEvent is one change to one message, in the order Gmail reported it.
type HistoryEvent struct {
	Type      HistoryEventType
	MessageID string
	LabelIDs  []string // current labels, for HistoryLabels
}

// HistoryPage is one page of history.list.
type HistoryPage struct {
	Events        []HistoryEvent
	HistoryID     uint64
	NextPageToken string
}

// Label is a Gmail label.
type Label struct {
	ID   string
	Name string
	Type string
}

// GmailAPI is the subset of the Gmail API the syncer needs. It is an interface so tests can fake it.
type GmailAPI interface {
	Profile(ctx context.Context) (*Profile, error)
	ListMessageIDs(ctx context.Context, query string, includeSpamTrash bool, pageToken string) ([]string, string, error)
	GetRaw(ctx context.Context, id string) (*RawMessage, error)
	History(ctx context.Context, startHistoryID uint64, pageToken string) (*HistoryPage, error)
	Labels(ctx context.Context) ([]Label, error)
}

// Gmail quota unit costs, see https://developers.google.com/workspace/gmail/api/reference/quota.
// messages.get is 20 units, but 60 with format=raw (or full/html), which is what GetRaw uses.
// With the 6000 units/minute per-user cap that is at most 100 raw fetches a minute.
const (
	costProfile = 1
	costList    = 5
	costGet     = 60
	costHistory = 2
	costLabels  = 1
)

type realGmail struct {
	svc     *gmail.Service
	limiter *rate.Limiter

	// When Gmail says we're over quota, every worker pauses until pauseUntil, not just the one
	// that got the error, so the per-minute window can drain.
	mu         sync.Mutex
	pauseUntil time.Time
	rlLevel    int // consecutive rate-limit episodes; reset by a success

	// Adaptive pacing: Google's effective cost per call doesn't always match its published table,
	// so the rate is cut on every quota episode and crept back up while calls succeed.
	maxRate      float64
	curRate      float64
	lastHit      time.Time
	lastIncrease time.Time
	rateBackoff  time.Duration // first pause after a rate-limit error

	calls          atomic.Int64
	rateLimitHits  atomic.Int64
	pausedNanos    atomic.Int64
	limiterWaitNs  atomic.Int64
	lastRateLimitE atomic.Value // string
}

// Stats reports API usage for status.
func (g *realGmail) Stats() map[string]any {
	out := map[string]any{
		"api_calls":            g.calls.Load(),
		"api_rate_limit_hits":  g.rateLimitHits.Load(),
		"api_quota_paused_sec": float64(g.pausedNanos.Load()) / 1e9,
		"api_limiter_wait_sec": float64(g.limiterWaitNs.Load()) / 1e9,
	}
	g.mu.Lock()
	out["api_units_per_sec_now"] = g.curRate
	g.mu.Unlock()
	if e, ok := g.lastRateLimitE.Load().(string); ok {
		out["api_last_rate_limit_error"] = e
	}
	return out
}

// NewGmail wraps an authenticated HTTP client.
func NewGmail(ctx context.Context, httpClient *http.Client, unitsPerSecond float64) (GmailAPI, error) {
	return newRealGmail(ctx, httpClient, unitsPerSecond, "")
}

func newRealGmail(ctx context.Context, httpClient *http.Client, unitsPerSecond float64, endpoint string) (*realGmail, error) {
	opts := []option.ClientOption{option.WithHTTPClient(httpClient)}
	if endpoint != "" {
		opts = append(opts, option.WithEndpoint(endpoint))
	}
	svc, err := gmail.NewService(ctx, opts...)
	if err != nil {
		return nil, err
	}
	burst := int(unitsPerSecond)
	if burst < costGet {
		burst = costGet
	}
	return &realGmail{
		svc:         svc,
		limiter:     rate.NewLimiter(rate.Limit(unitsPerSecond), burst),
		rateBackoff: 5 * time.Second,
		maxRate:     unitsPerSecond,
		curRate:     unitsPerSecond,
	}, nil
}

// call runs fn under the rate limiter. Quota errors (429, 403 rateLimitExceeded) are retried until
// ctx ends, pausing all workers; server and network errors are retried a few times.
func (g *realGmail) call(ctx context.Context, cost int, fn func() error) error {
	backoff := time.Second
	for attempt := 0; ; attempt++ {
		t0 := time.Now()
		if err := g.waitPause(ctx); err != nil {
			return err
		}
		t1 := time.Now()
		g.pausedNanos.Add(int64(t1.Sub(t0)))
		if err := g.limiter.WaitN(ctx, cost); err != nil {
			return err
		}
		g.limiterWaitNs.Add(int64(time.Since(t1)))
		g.calls.Add(1)
		err := fn()
		if err == nil {
			g.rateLimitOK()
			return nil
		}
		if isRateLimit(err) {
			g.rateLimitHits.Add(1)
			msg := err.Error()
			if len(msg) > 300 {
				msg = msg[:300]
			}
			g.lastRateLimitE.Store(time.Now().UTC().Format(time.RFC3339) + " " + msg)
			g.rateLimited()
			continue
		}
		if !retryable(err) || attempt >= 7 {
			return err
		}
		sleep := backoff + time.Duration(rand.Int64N(int64(backoff)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sleep):
		}
		if backoff < time.Minute {
			backoff *= 2
		}
	}
}

// rateLimited starts a shared pause. Errors from requests that were already in flight when the
// pause began don't escalate it; only a fresh episode after the pause ends does.
func (g *realGmail) rateLimited() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if now.Before(g.pauseUntil) {
		return
	}
	d := g.rateBackoff << min(g.rlLevel, 4) // 5s, 10s, 20s, 40s, 80s
	g.rlLevel++
	g.pauseUntil = now.Add(d + time.Duration(rand.Int64N(int64(d)/2+1)))
	g.lastHit = now
	g.setRateLocked(max(g.curRate*0.85, g.minRate()))
}

// minRate is the floor for adaptive pacing: half the configured rate. Once costs are counted
// correctly, a hit means a brief overshoot (e.g. another client on the same account), not that
// the real ceiling is far lower, so collapsing the rate only wastes days of backfill.
func (g *realGmail) minRate() float64 { return g.maxRate / 2 }

func (g *realGmail) rateLimitOK() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rlLevel = 0
	now := time.Now()
	// Additive increase: after a quiet minute, +5% every 30s up to the configured maximum.
	if g.curRate < g.maxRate && now.Sub(g.lastHit) > time.Minute && now.Sub(g.lastIncrease) > 30*time.Second {
		g.lastIncrease = now
		g.setRateLocked(min(g.curRate*1.05+1, g.maxRate))
	}
}

func (g *realGmail) setRateLocked(r float64) {
	g.curRate = r
	g.limiter.SetLimit(rate.Limit(r))
	g.limiter.SetBurst(max(costGet, int(r)))
}

func (g *realGmail) pause(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if until := time.Now().Add(d); until.After(g.pauseUntil) {
		g.pauseUntil = until
	}
}

func (g *realGmail) waitPause(ctx context.Context) error {
	for {
		g.mu.Lock()
		wait := time.Until(g.pauseUntil)
		g.mu.Unlock()
		if wait <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func isRateLimit(err error) bool {
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) {
		return false
	}
	if gerr.Code == http.StatusTooManyRequests {
		return true
	}
	if gerr.Code != http.StatusForbidden {
		return false
	}
	for _, e := range gerr.Errors {
		if strings.Contains(strings.ToLower(e.Reason), "ratelimitexceeded") {
			return true
		}
	}
	return strings.Contains(gerr.Message, "Quota exceeded") || strings.Contains(gerr.Body, "RATE_LIMIT_EXCEEDED")
}

func retryable(err error) bool {
	var gerr *googleapi.Error
	if errors.As(err, &gerr) {
		return gerr.Code >= 500
	}
	// Network errors, timeouts, etc. OAuth errors (e.g. expired refresh token) are not retryable.
	return !strings.Contains(err.Error(), "oauth2:")
}

func isCode(err error, code int) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == code
}

func (g *realGmail) Profile(ctx context.Context) (*Profile, error) {
	var p *gmail.Profile
	err := g.call(ctx, costProfile, func() (err error) {
		p, err = g.svc.Users.GetProfile("me").Context(ctx).Do()
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Profile{Email: p.EmailAddress, HistoryID: p.HistoryId, MessagesTotal: p.MessagesTotal}, nil
}

func (g *realGmail) ListMessageIDs(ctx context.Context, query string, includeSpamTrash bool, pageToken string) ([]string, string, error) {
	var resp *gmail.ListMessagesResponse
	err := g.call(ctx, costList, func() (err error) {
		c := g.svc.Users.Messages.List("me").Context(ctx).MaxResults(500).IncludeSpamTrash(includeSpamTrash).
			Fields("messages/id", "nextPageToken")
		if query != "" {
			c = c.Q(query)
		}
		if pageToken != "" {
			c = c.PageToken(pageToken)
		}
		resp, err = c.Do()
		return err
	})
	if err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(resp.Messages))
	for _, m := range resp.Messages {
		ids = append(ids, m.Id)
	}
	return ids, resp.NextPageToken, nil
}

func (g *realGmail) GetRaw(ctx context.Context, id string) (*RawMessage, error) {
	var m *gmail.Message
	err := g.call(ctx, costGet, func() (err error) {
		m, err = g.svc.Users.Messages.Get("me", id).Context(ctx).Format("raw").Do()
		return err
	})
	if isCode(err, http.StatusNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	raw, err := decodeBase64URL(m.Raw)
	if err != nil {
		return nil, fmt.Errorf("decoding raw message %s: %w", id, err)
	}
	return &RawMessage{
		ID:           m.Id,
		ThreadID:     m.ThreadId,
		LabelIDs:     m.LabelIds,
		HistoryID:    m.HistoryId,
		InternalDate: m.InternalDate,
		SizeEstimate: m.SizeEstimate,
		Raw:          raw,
	}, nil
}

func decodeBase64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

func (g *realGmail) History(ctx context.Context, start uint64, pageToken string) (*HistoryPage, error) {
	var resp *gmail.ListHistoryResponse
	err := g.call(ctx, costHistory, func() (err error) {
		c := g.svc.Users.History.List("me").Context(ctx).StartHistoryId(start).MaxResults(500)
		if pageToken != "" {
			c = c.PageToken(pageToken)
		}
		resp, err = c.Do()
		return err
	})
	if isCode(err, http.StatusNotFound) {
		return nil, ErrHistoryExpired
	}
	if err != nil {
		return nil, err
	}
	page := &HistoryPage{HistoryID: resp.HistoryId, NextPageToken: resp.NextPageToken}
	for _, h := range resp.History {
		for _, a := range h.MessagesAdded {
			page.Events = append(page.Events, HistoryEvent{Type: HistoryAdded, MessageID: a.Message.Id})
		}
		for _, d := range h.MessagesDeleted {
			page.Events = append(page.Events, HistoryEvent{Type: HistoryDeleted, MessageID: d.Message.Id})
		}
		for _, l := range h.LabelsAdded {
			page.Events = append(page.Events, HistoryEvent{Type: HistoryLabels, MessageID: l.Message.Id, LabelIDs: l.Message.LabelIds})
		}
		for _, l := range h.LabelsRemoved {
			page.Events = append(page.Events, HistoryEvent{Type: HistoryLabels, MessageID: l.Message.Id, LabelIDs: l.Message.LabelIds})
		}
	}
	return page, nil
}

func (g *realGmail) Labels(ctx context.Context) ([]Label, error) {
	var resp *gmail.ListLabelsResponse
	err := g.call(ctx, costLabels, func() (err error) {
		resp, err = g.svc.Users.Labels.List("me").Context(ctx).Do()
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]Label, 0, len(resp.Labels))
	for _, l := range resp.Labels {
		out = append(out, Label{ID: l.Id, Name: l.Name, Type: l.Type})
	}
	return out, nil
}
