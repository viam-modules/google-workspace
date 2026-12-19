package gmailsyncer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const quotaErr = `{"error":{"code":403,"message":"Quota exceeded for quota metric 'Total Query Cost'",` +
	`"errors":[{"message":"Quota exceeded","domain":"usageLimits","reason":"rateLimitExceeded"}],"status":"PERMISSION_DENIED"}}`

func TestRateLimitRetriedAndPausesEveryone(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) <= 3 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(quotaErr))
			return
		}
		_, _ = w.Write([]byte(`{"emailAddress":"me@example.com","historyId":"42","messagesTotal":7}`))
	}))
	defer srv.Close()

	g, err := newRealGmail(context.Background(), srv.Client(), 1000, srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	g.rateBackoff = 20 * time.Millisecond
	start := time.Now()
	p, err := g.Profile(context.Background())
	if err != nil {
		t.Fatalf("rate limit should be retried, got %v", err)
	}
	if p.Email != "me@example.com" || p.HistoryID != 42 || calls.Load() != 4 {
		t.Errorf("profile=%+v calls=%d", p, calls.Load())
	}
	// 3 pauses of at least 20, 40, 80ms.
	if time.Since(start) < 140*time.Millisecond {
		t.Errorf("did not back off: %v", time.Since(start))
	}

	// A pause set by one worker blocks the others.
	g.pause(150 * time.Millisecond)
	start = time.Now()
	if _, err := g.Profile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 140*time.Millisecond {
		t.Errorf("shared pause not honored: %v", time.Since(start))
	}

	// Context cancellation ends an indefinite rate-limit wait.
	calls.Store(-1000)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := g.Profile(ctx); err == nil {
		t.Error("expected context error")
	}
}

func TestNonRetryable404(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not Found"}}`))
	}))
	defer srv.Close()
	g, err := newRealGmail(context.Background(), srv.Client(), 1000, srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.GetRaw(context.Background(), "x"); err != ErrNotFound || calls.Load() != 1 {
		t.Errorf("err=%v calls=%d", err, calls.Load())
	}
}

func TestAdaptiveRate(t *testing.T) {
	g, err := newRealGmail(context.Background(), http.DefaultClient, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	g.rateBackoff = time.Millisecond
	g.rateLimited()
	if g.curRate != 85 {
		t.Fatalf("after hit rate = %v", g.curRate)
	}
	// Errors during an active pause don't cut again.
	g.pause(time.Hour)
	g.rateLimited()
	if g.curRate != 85 {
		t.Fatalf("in-pause hit cut rate to %v", g.curRate)
	}
	for range 30 {
		g.pauseUntil = time.Time{}
		g.rateLimited()
	}
	if g.curRate != g.minRate() {
		t.Fatalf("floor = %v", g.curRate)
	}
	// Success right after a hit doesn't raise the rate; after a quiet minute it does.
	g.rateLimitOK()
	if g.curRate != g.minRate() {
		t.Fatal("raised too soon")
	}
	g.lastHit = time.Now().Add(-2 * time.Minute)
	g.rateLimitOK()
	if g.curRate <= g.minRate() {
		t.Fatal("did not raise after quiet period")
	}
	for range 200 {
		g.lastIncrease = time.Time{}
		g.rateLimitOK()
	}
	if g.curRate != 100 {
		t.Fatalf("cap = %v", g.curRate)
	}
}
