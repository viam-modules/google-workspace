package gmailsyncer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/gmail/v1"
)

// DefaultRedirectURL is the loopback redirect used for the OAuth flow. Google allows any loopback
// URL for "Desktop app" clients. Nothing needs to listen there: when the browser fails to load it,
// the user copies the URL from the address bar and passes it to the auth_code command.
const DefaultRedirectURL = "http://127.0.0.1:8085/"

// OAuthConfig builds the Google OAuth config for Gmail from either a credentials file or an inline
// client id and secret. extraScopes are asked for besides read-only Gmail (e.g. Calendar).
func OAuthConfig(credentialsFile, clientID, clientSecret string, extraScopes ...string) (*oauth2.Config, error) {
	return OAuthConfigScopes(credentialsFile, clientID, clientSecret, append([]string{gmail.GmailReadonlyScope}, extraScopes...)...)
}

// OAuthConfigScopes is OAuthConfig for other Google APIs: it asks for the given scopes.
func OAuthConfigScopes(credentialsFile, clientID, clientSecret string, scopes ...string) (*oauth2.Config, error) {
	var conf *oauth2.Config
	if credentialsFile != "" {
		data, err := os.ReadFile(credentialsFile)
		if err != nil {
			return nil, fmt.Errorf("reading credentials_file: %w", err)
		}
		conf, err = google.ConfigFromJSON(data, scopes...)
		if err != nil {
			return nil, fmt.Errorf("parsing credentials_file: %w", err)
		}
	} else {
		if clientID == "" || clientSecret == "" {
			return nil, errors.New("set client_id and client_secret (or credentials_file)")
		}
		conf = &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint:     google.Endpoint,
			Scopes:       scopes,
		}
	}
	conf.RedirectURL = DefaultRedirectURL
	return conf, nil
}

// DefaultTokenFile is where a component's token goes when token_file isn't configured: the module's
// persistent data directory if viam-server provides one, otherwise ~/.google-workspace. The file is named after
// the component so several syncers (one per Gmail account) can run in the same module.
func DefaultTokenFile(componentName string) string {
	return filepath.Join(TokenDir(), "gmail-token-"+componentName+".json")
}

// legacyTokenFile is the shared name the first version used.
func legacyTokenFile() string {
	return filepath.Join(TokenDir(), "gmail-token.json")
}

// TokenDir is where OAuth tokens are kept by default: the module's persistent data directory if
// viam-server provides one, otherwise ~/.google-workspace.
func TokenDir() string {
	if dir := os.Getenv("VIAM_MODULE_DATA"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".google-workspace")
}

// adoptLegacyToken moves a token saved under the old shared name to this component's file, so
// upgrading doesn't require re-authorizing.
func adoptLegacyToken(path string) {
	if _, err := os.Stat(path); err == nil {
		return
	}
	legacy := legacyTokenFile()
	if _, err := os.Stat(legacy); err == nil {
		_ = os.Rename(legacy, path)
	}
}

// LoadToken reads a token file. It returns (nil, nil) if the file doesn't exist.
func LoadToken(path string) (*oauth2.Token, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading token file: %w", err)
	}
	var tok oauth2.Token
	if err := json.Unmarshal(data, &tok); err != nil {
		return nil, fmt.Errorf("parsing token file %s: %w", path, err)
	}
	if tok.RefreshToken == "" {
		return nil, fmt.Errorf("token file %s has no refresh_token; run the auth wizard again", path)
	}
	return &tok, nil
}

// SaveToken writes a token file with mode 0600.
func SaveToken(path string, tok *oauth2.Token) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// TokenMeta records when a token was signed in and when its refresh token stops working.
// Google doesn't say so in the token itself, so it is kept next to the token file.
type TokenMeta struct {
	SignedInAt       time.Time  `json:"signed_in_at"`
	RefreshExpiresAt *time.Time `json:"refresh_expires_at,omitempty"`
}

func tokenMetaPath(tokenPath string) string { return tokenPath + ".meta.json" }

// LoadTokenMeta reads the sidecar of a token file. It returns nil if there is none, as for
// tokens signed in before it was written.
func LoadTokenMeta(tokenPath string) *TokenMeta {
	data, err := os.ReadFile(tokenMetaPath(tokenPath))
	if err != nil {
		return nil
	}
	var m TokenMeta
	if json.Unmarshal(data, &m) != nil || m.SignedInAt.IsZero() {
		return nil
	}
	return &m
}

// SaveTokenMeta writes the sidecar of a token file.
func SaveTokenMeta(tokenPath string, m *TokenMeta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := tokenMetaPath(tokenPath) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, tokenMetaPath(tokenPath))
}

// NewTokenMeta works out when a fresh sign-in expires: from Google's refresh_token_expires_in
// when the token response has it, otherwise now + ttl (no expiry if ttl is 0).
func NewTokenMeta(tok *oauth2.Token, now time.Time, ttl time.Duration) *TokenMeta {
	m := &TokenMeta{SignedInAt: now.UTC()}
	if secs := extraSeconds(tok.Extra("refresh_token_expires_in")); secs > 0 {
		ttl = time.Duration(secs * float64(time.Second))
	}
	if ttl > 0 {
		exp := m.SignedInAt.Add(ttl)
		m.RefreshExpiresAt = &exp
	}
	return m
}

func extraSeconds(v interface{}) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// CheckRedirectURL accepts only loopback http URLs: Google allows any port and path on 127.0.0.1,
// [::1] or localhost for "Desktop app" clients, and nothing else without registering it.
func CheckRedirectURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("redirect_url: %w", err)
	}
	switch u.Hostname() {
	case "127.0.0.1", "::1", "localhost":
	default:
		return fmt.Errorf("redirect_url %q: must be a loopback address (127.0.0.1, [::1] or localhost)", raw)
	}
	if u.Scheme != "http" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return fmt.Errorf("redirect_url %q: must be plain http://<loopback>[:port]/path", raw)
	}
	return nil
}

// NewState returns a random OAuth state value.
func NewState() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// AuthURL is the consent URL. Offline access plus forced consent guarantees a refresh token.
func AuthURL(conf *oauth2.Config, state string) string {
	return conf.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce)
}

// ParseAuthResponse accepts either the full redirect URL (from the browser's address bar) or a bare
// code, and returns the code. If the input is a URL, its state must match.
func ParseAuthResponse(input, wantState string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("empty code")
	}
	u, err := url.Parse(input)
	if err != nil || (u.Query().Get("code") == "" && u.Query().Get("error") == "") {
		return input, nil // bare code
	}
	q := u.Query()
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("authorization failed: %s", e)
	}
	if wantState != "" && q.Get("state") != wantState {
		return "", errors.New("state mismatch: that URL is from an older auth_url; run auth_url again")
	}
	return q.Get("code"), nil
}

// expireIfUnset marks a token with no expiry as already expired. oauth2 takes a missing or zero
// expires_in to mean the token never expires, but Google's always do. Left alone, a dead token
// would be reused forever: every call fails with a 401 and no refresh ever reports invalid_grant,
// so nothing says that the user has to sign in again.
func expireIfUnset(tok *oauth2.Token) {
	if tok.Expiry.IsZero() {
		tok.Expiry = time.Now()
	}
}

// savingTokenSource persists refreshed tokens so a restart doesn't need a fresh refresh.
type savingTokenSource struct {
	src  oauth2.TokenSource
	path string
	mu   sync.Mutex
	last string
}

func (s *savingTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, err := s.src.Token()
	if err != nil {
		return nil, err
	}
	expireIfUnset(tok) // src keeps this same token, so its next call refreshes
	if tok.AccessToken != s.last {
		s.last = tok.AccessToken
		_ = SaveToken(s.path, tok)
	}
	return tok, nil
}

// TokenSource returns a token source that refreshes as needed and saves new tokens to path.
func TokenSource(ctx context.Context, conf *oauth2.Config, tok *oauth2.Token, path string) oauth2.TokenSource {
	t := *tok
	expireIfUnset(&t) // may have been saved before expireIfUnset existed
	return &savingTokenSource{src: conf.TokenSource(ctx, &t), path: path, last: t.AccessToken}
}
