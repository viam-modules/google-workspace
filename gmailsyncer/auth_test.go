package gmailsyncer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// A token without an expiry must be refreshed, not used forever, so that an expired sign-in
// shows up as invalid_grant.
func TestTokenSourceRefreshesTokenWithoutExpiry(t *testing.T) {
	refreshes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshes++
		w.Header().Set("Content-Type", "application/json")
		if refreshes > 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"last","token_type":"Bearer","expires_in":0}`))
	}))
	defer srv.Close()
	conf := &oauth2.Config{ClientID: "id", ClientSecret: "secret", Endpoint: oauth2.Endpoint{TokenURL: srv.URL}}

	for name, saved := range map[string]*oauth2.Token{
		"refresh returns no lifetime": {AccessToken: "old", RefreshToken: "rt", Expiry: time.Now().Add(-time.Hour)},
		"saved without expiry":        {AccessToken: "old", RefreshToken: "rt"},
	} {
		t.Run(name, func(t *testing.T) {
			refreshes = 0
			path := filepath.Join(t.TempDir(), "token.json")
			src := oauth2.ReuseTokenSource(nil, TokenSource(context.Background(), conf, saved, path))
			tok, err := src.Token()
			if err != nil || tok.AccessToken != "last" {
				t.Fatalf("first token = %+v, %v; want a refreshed one", tok, err)
			}
			if _, err := src.Token(); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
				t.Fatalf("second token error = %v, want invalid_grant", err)
			}
		})
	}
}
