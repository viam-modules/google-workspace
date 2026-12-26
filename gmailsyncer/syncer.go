package gmailsyncer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.viam.com/rdk/logging"
)

// Syncer keeps a Store in sync with one Gmail account: a full backfill first, then incremental
// updates from the Gmail history API.
type Syncer struct {
	api      GmailAPI
	store    *Store
	logger   logging.Logger
	settings Settings

	trigger chan struct{}

	fetched atomic.Int64
	failed  atomic.Int64
	skipped atomic.Int64
	bytes   atomic.Int64

	// Time spent per stage, to see where throughput goes.
	getNanos   atomic.Int64
	parseNanos atomic.Int64
	saveNanos  atomic.Int64
	started    time.Time

	mu         sync.Mutex
	strikes    map[string]int  // permanent-looking failures per message id
	skippedIDs map[string]bool // ids given up on (loaded from sync_skipped)
	account    string
	phase      string
	lastError  string
	lastSyncAt time.Time
	total      int64
}

// NewSyncer makes a Syncer. Call Run to start it.
func NewSyncer(api GmailAPI, store *Store, settings Settings, logger logging.Logger) *Syncer {
	if settings.Workers <= 0 {
		settings.Workers = DefaultWorkers
	}
	if settings.PollInterval <= 0 {
		settings.PollInterval = DefaultPollIntervalSec * time.Second
	}
	return &Syncer{
		api:      api,
		store:    store,
		logger:   logger,
		settings: settings,
		trigger:  make(chan struct{}, 1),
		phase:    "starting",
		started:  time.Now(),
		strikes:  map[string]int{},
	}
}

// Run syncs until ctx is done.
func (s *Syncer) Run(ctx context.Context) {
	backoff := 10 * time.Second
	for {
		err := s.SyncOnce(ctx)
		wait := s.settings.PollInterval
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			msg := err.Error()
			if strings.Contains(msg, "invalid_grant") {
				msg += " (the Gmail refresh token expired or was revoked; tokens expire every 7 days while the " +
					"Google OAuth app is in Testing mode. Sign in again from the web app's Gmail accounts page, or with auth_url)"
			}
			s.setError(msg)
			// In the message, not a field: log viewers and alert emails may show only the message.
			s.logger.Errorf("gmail sync failed: %s", msg)
			wait = backoff
			if backoff < 10*time.Minute {
				backoff *= 2
			}
		} else {
			backoff = 10 * time.Second
		}
		s.setPhase("idle")
		select {
		case <-ctx.Done():
			return
		case <-s.trigger:
		case <-time.After(wait):
		}
	}
}

// TriggerSync asks Run to start a sync pass now.
func (s *Syncer) TriggerSync() {
	select {
	case s.trigger <- struct{}{}:
	default:
	}
}

// SyncOnce runs one pass: backfill if needed, otherwise incremental.
func (s *Syncer) SyncOnce(ctx context.Context) error {
	prof, err := s.api.Profile(ctx)
	if err != nil {
		return fmt.Errorf("getting gmail profile: %w", err)
	}
	s.mu.Lock()
	s.account = prof.Email
	s.total = prof.MessagesTotal
	s.mu.Unlock()

	if labels, err := s.api.Labels(ctx); err == nil {
		if err := s.store.SaveLabels(ctx, prof.Email, labels); err != nil {
			return fmt.Errorf("saving labels: %w", err)
		}
	} else {
		s.logger.Warnw("could not list labels", "error", err)
	}

	s.mu.Lock()
	needSkipped := s.skippedIDs == nil
	s.mu.Unlock()
	if needSkipped {
		ids, err := s.store.SkippedIDs(ctx, prof.Email)
		if err != nil {
			return fmt.Errorf("loading skipped messages: %w", err)
		}
		s.mu.Lock()
		s.skippedIDs = ids
		s.mu.Unlock()
	}

	st, err := s.store.LoadState(ctx, prof.Email)
	if err != nil {
		return fmt.Errorf("loading sync state: %w", err)
	}
	if st == nil {
		st = &SyncState{Account: prof.Email}
	}

	if st.BackfillComplete && st.HistoryID != 0 {
		err = s.incremental(ctx, st)
		if errors.Is(err, ErrHistoryExpired) {
			s.logger.Warn("gmail history expired; rescanning mailbox")
			st.BackfillComplete = false
			st.BackfillStartHID = 0
			err = nil
		}
		if err != nil {
			return err
		}
	}
	if !st.BackfillComplete {
		if err := s.backfill(ctx, st, prof.HistoryID); err != nil {
			return err
		}
	}

	st.LastSyncAt = time.Now().UTC()
	st.LastError = ""
	if err := s.store.SaveState(ctx, st); err != nil {
		return err
	}
	s.mu.Lock()
	s.lastSyncAt = st.LastSyncAt
	s.lastError = ""
	s.mu.Unlock()
	return nil
}

// backfill lists every message and fetches the ones not yet stored. It is resumable: an
// interrupted backfill just relists and skips what is already in Mongo.
func (s *Syncer) backfill(ctx context.Context, st *SyncState, currentHID uint64) error {
	s.setPhase("backfill")
	// Remember the history id from before the *first* backfill attempt so that changes made
	// while the backfill runs (possibly across restarts) are replayed by incremental sync.
	if st.BackfillStartHID == 0 {
		st.BackfillStartHID = currentHID
		if err := s.store.SaveState(ctx, st); err != nil {
			return err
		}
	}
	s.logger.Infow("starting gmail backfill", "account", st.Account)

	ids := make(chan string, 1000)
	var failed atomic.Int64
	var wg sync.WaitGroup
	for range s.settings.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range ids {
				if err := s.fetchAndStore(ctx, st.Account, id); err != nil && !errors.Is(err, ErrNotFound) {
					failed.Add(1)
				}
			}
		}()
	}

	listErr := func() error {
		defer close(ids)
		pageToken := ""
		for {
			page, next, err := s.api.ListMessageIDs(ctx, s.settings.Query, s.settings.IncludeSpamTrash, pageToken)
			if err != nil {
				return fmt.Errorf("listing messages: %w", err)
			}
			have, err := s.store.ExistingIDs(ctx, st.Account, page)
			if err != nil {
				return err
			}
			for _, id := range page {
				if have[id] {
					s.skipped.Add(1)
					continue
				}
				select {
				case ids <- id:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if next == "" {
				return nil
			}
			pageToken = next
		}
	}()
	wg.Wait()
	if listErr != nil {
		return listErr
	}
	if n := failed.Load(); n > 0 {
		return fmt.Errorf("backfill: %d messages failed; will retry", n)
	}
	st.HistoryID = st.BackfillStartHID
	st.BackfillStartHID = 0
	st.BackfillComplete = true
	s.logger.Infow("gmail backfill complete", "account", st.Account, "fetched", s.fetched.Load())
	// Catch up on anything that changed during the backfill.
	return s.incremental(ctx, st)
}

// incremental replays Gmail history since st.HistoryID.
func (s *Syncer) incremental(ctx context.Context, st *SyncState) error {
	s.setPhase("incremental")
	var events []HistoryEvent
	latest := st.HistoryID
	pageToken := ""
	for {
		page, err := s.api.History(ctx, st.HistoryID, pageToken)
		if err != nil {
			return err
		}
		events = append(events, page.Events...)
		if page.HistoryID > latest {
			latest = page.HistoryID
		}
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}

	// Collapse to the final state per message, preserving order of first appearance.
	type final struct {
		fetch, deleted bool
		labels         []string
		hasLabels      bool
	}
	order := []string{}
	byID := map[string]*final{}
	for _, e := range events {
		f, ok := byID[e.MessageID]
		if !ok {
			f = &final{}
			byID[e.MessageID] = f
			order = append(order, e.MessageID)
		}
		switch e.Type {
		case HistoryAdded:
			f.fetch, f.deleted = true, false
		case HistoryDeleted:
			f.deleted, f.fetch = true, false
		case HistoryLabels:
			f.labels, f.hasLabels = e.LabelIDs, true
		}
	}

	var toFetch []string
	for _, id := range order {
		f := byID[id]
		switch {
		case f.deleted:
			if err := s.store.MarkDeleted(ctx, st.Account, id); err != nil {
				return err
			}
		case f.fetch:
			toFetch = append(toFetch, id)
		case f.hasLabels:
			found, err := s.store.SetLabels(ctx, st.Account, id, f.labels)
			if err != nil {
				return err
			}
			if !found {
				toFetch = append(toFetch, id)
			}
		}
	}
	if len(toFetch) > 0 {
		have, err := s.store.ExistingIDs(ctx, st.Account, toFetch)
		if err != nil {
			return err
		}
		var missing []string
		for _, id := range toFetch {
			if !have[id] {
				missing = append(missing, id)
			}
		}
		if failed := s.fetchMany(ctx, st.Account, missing); failed > 0 {
			return fmt.Errorf("incremental: %d messages failed; will retry", failed)
		}
	}
	st.HistoryID = latest
	return nil
}

func (s *Syncer) fetchMany(ctx context.Context, account string, ids []string) int64 {
	ch := make(chan string)
	var failed atomic.Int64
	var wg sync.WaitGroup
	for range min(s.settings.Workers, max(len(ids), 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range ch {
				if err := s.fetchAndStore(ctx, account, id); err != nil && !errors.Is(err, ErrNotFound) {
					failed.Add(1)
				}
			}
		}()
	}
	for _, id := range ids {
		select {
		case ch <- id:
		case <-ctx.Done():
		}
	}
	close(ch)
	wg.Wait()
	return failed.Load()
}

// maxStrikes is how many passes a message may fail in a way that looks
// permanent (empty raw, or Mongo refusing the document) before the syncer
// records it in sync_skipped and moves on, so one bad message can't keep
// the backfill or the history bookmark from advancing forever.
const maxStrikes = 5

func (s *Syncer) fetchAndStore(ctx context.Context, account, id string) error {
	s.mu.Lock()
	skip := s.skippedIDs[id]
	s.mu.Unlock()
	if skip {
		s.skipped.Add(1)
		return nil
	}
	err := s.fetchAndStoreOnce(ctx, account, id)
	if err == nil || errors.Is(err, ErrNotFound) || ctx.Err() != nil || !permanentFailure(err) {
		return err
	}
	s.mu.Lock()
	s.strikes[id]++
	n := s.strikes[id]
	s.mu.Unlock()
	if n < maxStrikes {
		return err
	}
	if rerr := s.store.RecordSkipped(ctx, account, id, err.Error(), n); rerr != nil {
		return errors.Join(err, rerr)
	}
	s.mu.Lock()
	delete(s.strikes, id)
	if s.skippedIDs == nil {
		s.skippedIDs = map[string]bool{}
	}
	s.skippedIDs[id] = true
	s.mu.Unlock()
	s.logger.Warnw("giving up on message after repeated failures; recorded in "+CollSkipped, "id", id, "attempts", n, "error", err)
	return nil
}

// saveError marks a failure to store a message we did fetch.
type saveError struct{ err error }

func (e saveError) Error() string { return e.err.Error() }
func (e saveError) Unwrap() error { return e.err }

// permanentFailure reports whether retrying err is unlikely to help: the
// message came back empty, or Mongo rejected it for a reason other than
// the network (e.g. a document over 16 MB). Gmail API, auth, and network
// errors are always retried.
func permanentFailure(err error) bool {
	if errors.Is(err, errEmptyRaw) {
		return true
	}
	var se saveError
	if !errors.As(err, &se) {
		return false
	}
	return !mongo.IsNetworkError(err) && !mongo.IsTimeout(err) && !errors.Is(err, context.DeadlineExceeded)
}

func (s *Syncer) fetchAndStoreOnce(ctx context.Context, account, id string) error {
	t0 := time.Now()
	m, err := s.api.GetRaw(ctx, id)
	s.getNanos.Add(int64(time.Since(t0)))
	if errors.Is(err, ErrNotFound) {
		return err // deleted between listing and fetching
	}
	if err != nil {
		return s.fail(id, err)
	}
	if len(m.Raw) == 0 {
		return s.fail(id, errEmptyRaw)
	}
	t1 := time.Now()
	pm, err := ParseMessage(m.Raw)
	if err != nil {
		// Unparseable headers: still keep the raw bytes.
		pm = &ParsedMessage{ParseErrors: []string{err.Error()}}
	}
	t2 := time.Now()
	s.parseNanos.Add(int64(t2.Sub(t1)))
	err = s.store.SaveMessage(ctx, account, m, pm)
	s.saveNanos.Add(int64(time.Since(t2)))
	if err != nil {
		return s.fail(id, saveError{err})
	}
	s.mu.Lock()
	delete(s.strikes, id)
	s.mu.Unlock()
	s.fetched.Add(1)
	s.bytes.Add(int64(len(m.Raw)))
	return nil
}

func (s *Syncer) fail(id string, err error) error {
	s.failed.Add(1)
	if !errors.Is(err, context.Canceled) {
		s.logger.Warnw("failed to sync message", "id", id, "error", err)
		s.setError(fmt.Sprintf("message %s: %v", id, err))
	}
	return err
}

func (s *Syncer) setPhase(p string) {
	s.mu.Lock()
	s.phase = p
	s.mu.Unlock()
}

func (s *Syncer) setError(e string) {
	s.mu.Lock()
	s.lastError = e
	s.mu.Unlock()
}

// Status reports progress.
func (s *Syncer) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{
		"account":                s.account,
		"phase":                  s.phase,
		"gmail_messages_total":   s.total,
		"fetched_this_run":       s.fetched.Load(),
		"skipped_already_stored": s.skipped.Load(),
		"failed_this_run":        s.failed.Load(),
		"bytes_this_run":         s.bytes.Load(),
		"last_error":             s.lastError,
	}
	if !s.lastSyncAt.IsZero() {
		out["last_sync_at"] = s.lastSyncAt.Format(time.RFC3339)
	}
	if n := s.fetched.Load() + s.failed.Load(); n > 0 {
		ms := func(v int64) float64 { return float64(v) / float64(n) / 1e6 }
		out["avg_get_ms"] = ms(s.getNanos.Load())
		out["avg_parse_ms"] = ms(s.parseNanos.Load())
		out["avg_save_ms"] = ms(s.saveNanos.Load())
		out["messages_per_sec"] = float64(s.fetched.Load()) / time.Since(s.started).Seconds()
	}
	if st, ok := s.api.(interface{ Stats() map[string]any }); ok {
		for k, v := range st.Stats() {
			out[k] = v
		}
	}
	return out
}

// NeedsAuth reports whether the last sync failed because Google rejected the refresh token.
func (s *Syncer) NeedsAuth() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Contains(s.lastError, "invalid_grant")
}

// Account returns the Gmail address once known.
func (s *Syncer) Account() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account
}
