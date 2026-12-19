// Package gmailsyncer is a Viam generic component that keeps a MongoDB database in sync with a
// Gmail mailbox, including every attachment.
package gmailsyncer

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"golang.org/x/oauth2"
)

// Model is the Viam model triplet for this component.
var Model = resource.NewModel("viam", "google-workspace", "gmail-syncer")

func init() {
	resource.RegisterComponent(generic.API, Model, resource.Registration[resource.Resource, *Config]{
		Constructor: newComponent,
	})
}

// apiFactory turns an authenticated HTTP client into a GmailAPI. Tests replace it.
type apiFactory func(ctx context.Context, httpClient *http.Client) (GmailAPI, error)

type component struct {
	resource.Named
	resource.AlwaysRebuild

	logger    logging.Logger
	store     *Store
	oauth     *oauth2.Config
	tokenPath string
	settings  Settings
	newAPI    apiFactory

	runCtx    context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once

	mu        sync.Mutex
	syncer    *Syncer
	authState string
	authRedir string // redirect URL the pending auth_url used
	authErr   string
	http      *http.Client // signed-in client, for calendar calls
	calendar  bool
}

func newComponent(ctx context.Context, _ resource.Dependencies, rawConf resource.Config, logger logging.Logger) (resource.Resource, error) {
	conf, err := resource.NativeConfig[*Config](rawConf)
	if err != nil {
		return nil, err
	}
	return NewComponent(ctx, rawConf.ResourceName(), conf, logger)
}

// NewComponent builds a gmail-syncer. If a token already exists it starts syncing; otherwise it
// waits for the auth_url / auth_code DoCommands.
func NewComponent(ctx context.Context, name resource.Name, conf *Config, logger logging.Logger) (resource.Resource, error) {
	var extra []string
	if conf.Calendar {
		extra = append(extra, calendarScope)
	}
	oauthConf, err := OAuthConfig(conf.CredentialsFile, conf.ClientID, conf.ClientSecret, extra...)
	if err != nil {
		return nil, err
	}
	store, err := OpenStore(ctx, conf.mongoURI(), conf.database())
	if err != nil {
		return nil, err
	}
	quota := conf.quota()
	factory := func(ctx context.Context, hc *http.Client) (GmailAPI, error) { return NewGmail(ctx, hc, quota) }
	c := newComponentWith(name, store, oauthConf, conf.tokenFile(name.Name), conf.settings(), factory, logger)
	c.calendar = conf.Calendar
	if err := c.startFromSavedToken(); err != nil {
		_ = c.Close(ctx)
		return nil, err
	}
	return c, nil
}

func newComponentWith(
	name resource.Name, store *Store, oauthConf *oauth2.Config, tokenPath string,
	settings Settings, newAPI apiFactory, logger logging.Logger,
) *component {
	runCtx, cancel := context.WithCancel(context.Background())
	return &component{
		Named:     name.AsNamed(),
		logger:    logger,
		store:     store,
		oauth:     oauthConf,
		tokenPath: tokenPath,
		settings:  settings,
		newAPI:    newAPI,
		runCtx:    runCtx,
		cancel:    cancel,
	}
}

func (c *component) startFromSavedToken() error {
	tok, err := LoadToken(c.tokenPath)
	if err != nil {
		c.logger.Warnw("ignoring unusable token; run the auth wizard", "error", err)
		c.mu.Lock()
		c.authErr = err.Error()
		c.mu.Unlock()
		return nil
	}
	if tok == nil {
		c.logger.Infow("gmail-syncer needs authorization: send DoCommand {\"command\": \"auth_url\"}",
			"token_file", c.tokenPath)
		return nil
	}
	return c.startSync(tok)
}

// startSync (re)starts the sync loop with a token.
func (c *component) startSync(tok *oauth2.Token) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.syncer != nil {
		// Re-auth while running: stop the old loop and start a fresh context.
		c.cancel()
		c.mu.Unlock()
		c.wg.Wait()
		c.mu.Lock()
		c.runCtx, c.cancel = context.WithCancel(context.Background())
		c.syncer = nil
	}
	ctx := c.runCtx
	hc := oauth2.NewClient(ctx, TokenSource(ctx, c.oauth, tok, c.tokenPath))
	hc.Timeout = 5 * time.Minute
	c.http = hc
	api, err := c.newAPI(ctx, hc)
	if err != nil {
		return err
	}
	sy := NewSyncer(api, c.store, c.settings, c.logger)
	c.syncer = sy
	c.authErr = ""
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		sy.Run(ctx)
	}()
	return nil
}

// DoCommand supports:
//
//	{"command": "status"}                      progress plus message/attachment counts from Mongo
//	{"command": "sync_now"}                    start a sync pass immediately
//	{"command": "auth_url"}                    step 1 of auth: returns a Google consent URL
//	{"command": "auth_url", "redirect_url": "http://127.0.0.1:8887/"}
//	                                           same, but Google sends the browser back to that loopback
//	                                           page (the web app uses this when opened on localhost)
//	{"command": "auth_code", "code": "<url>"}  step 2: the URL your browser was sent to (or just the code)
//	{"command": "calendar_events", "start": "<RFC 3339>", "end": "<RFC 3339>", "calendar": "primary", "query": "..."}
//	                                           events in a time range (default: now to 24h from now); needs calendar: true
//	{"command": "tools"} / {"command": "call_tool", "name": "calendar_events", "arguments": {...}}
//	                                           the same as a tool for a viam:chat-agent agent (list this
//	                                           syncer in its tool_components); no tools when calendar is off
func (c *component) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	switch cmd["command"] {
	case "status", nil:
		return c.Status(ctx)
	case "sync_now":
		c.mu.Lock()
		sy := c.syncer
		c.mu.Unlock()
		if sy == nil {
			return nil, fmt.Errorf("not authorized yet; run {\"command\": \"auth_url\"} first")
		}
		sy.TriggerSync()
		return map[string]interface{}{"triggered": true}, nil
	case "auth_url":
		redirect, _ := cmd["redirect_url"].(string)
		if redirect == "" {
			redirect = c.oauth.RedirectURL
		} else if err := CheckRedirectURL(redirect); err != nil {
			return nil, err
		}
		state := NewState()
		c.mu.Lock()
		c.authState = state
		c.authRedir = redirect
		c.mu.Unlock()
		return map[string]interface{}{
			"url":          AuthURL(c.oauthFor(redirect), state),
			"state":        state,
			"redirect_url": redirect,
			"next_step": "Open url in a browser and approve. Your browser then goes to " + redirect + "... " +
				"If that page doesn't load, copy the whole URL from the address bar and send " +
				"{\"command\": \"auth_code\", \"code\": \"<that URL>\"}",
		}, nil
	case "auth_code":
		input, _ := cmd["code"].(string)
		return c.finishAuth(ctx, input)
	case "calendar_events":
		return c.calendarEvents(ctx, cmd)
	case "tools":
		return c.toolsCommand(), nil
	case "call_tool":
		return c.callTool(ctx, cmd)
	default:
		return nil, fmt.Errorf("unknown command %v (want status, sync_now, auth_url, auth_code, calendar_events, tools or call_tool)", cmd["command"])
	}
}

func (c *component) finishAuth(ctx context.Context, input string) (map[string]interface{}, error) {
	c.mu.Lock()
	state, redirect := c.authState, c.authRedir
	c.mu.Unlock()
	if state == "" {
		return nil, fmt.Errorf("run {\"command\": \"auth_url\"} first")
	}
	code, err := ParseAuthResponse(input, state)
	if err != nil {
		return nil, err
	}
	tok, err := c.oauthFor(redirect).Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("exchanging code with Google: %w", err)
	}
	if tok.RefreshToken == "" {
		return nil, fmt.Errorf("google returned no refresh token; remove the app at " +
			"https://myaccount.google.com/permissions and run auth_url again")
	}
	if err := SaveToken(c.tokenPath, tok); err != nil {
		return nil, fmt.Errorf("saving token: %w", err)
	}
	meta := NewTokenMeta(tok, time.Now(), c.settings.RefreshTokenTTL)
	if err := SaveTokenMeta(c.tokenPath, meta); err != nil {
		c.logger.Warnw("could not save sign-in time", "error", err)
	}
	c.mu.Lock()
	c.authState, c.authRedir = "", ""
	c.mu.Unlock()
	if err := c.startSync(tok); err != nil {
		return nil, err
	}
	out := map[string]interface{}{"authorized": true, "token_file": c.tokenPath, "syncing": true}
	addTokenMeta(out, meta)
	return out, nil
}

// oauthFor is the OAuth config with a different redirect URL. Token refreshes don't use the
// redirect URL, so the sync loop can keep using c.oauth whichever redirect signed in.
func (c *component) oauthFor(redirect string) *oauth2.Config {
	if redirect == "" || redirect == c.oauth.RedirectURL {
		return c.oauth
	}
	conf := *c.oauth
	conf.RedirectURL = redirect
	return &conf
}

func (c *component) Status(ctx context.Context) (map[string]interface{}, error) {
	c.mu.Lock()
	sy, authErr := c.syncer, c.authErr
	c.mu.Unlock()
	if sy == nil {
		out := map[string]interface{}{
			"model":      Model.String(),
			"phase":      "needs_auth",
			"needs_auth": true,
			"token_file": c.tokenPath,
			"next_step":  "send {\"command\": \"auth_url\"}",
		}
		if authErr != "" {
			out["last_error"] = authErr
		}
		return out, nil
	}
	out := sy.Status()
	out["model"] = Model.String()
	out["calendar"] = c.calendar
	addTokenMeta(out, LoadTokenMeta(c.tokenPath))
	// An expired or revoked refresh token leaves the loop retrying forever; say so plainly so
	// the web app can offer to sign in again.
	out["needs_auth"] = sy.NeedsAuth()
	if acct := sy.Account(); acct != "" {
		counts, err := c.store.Counts(ctx, acct)
		if err != nil {
			out["counts_error"] = err.Error()
		} else {
			for k, v := range counts {
				out["stored_"+k] = v
			}
			// Rough time left: Gmail's total (which excludes spam/trash) minus what's stored.
			rate, _ := out["messages_per_sec"].(float64)
			total, _ := out["gmail_messages_total"].(int64)
			stored, _ := counts["messages"].(int64)
			if out["phase"] == "backfill" && rate > 0 && total > stored {
				out["backfill_eta_hours"] = float64(total-stored) / rate / 3600
			}
		}
	}
	return out, nil
}

// addTokenMeta reports when the current sign-in happened and when it expires (RFC 3339).
func addTokenMeta(out map[string]interface{}, m *TokenMeta) {
	if m == nil {
		return
	}
	out["signed_in_at"] = m.SignedInAt.Format(time.RFC3339)
	if m.RefreshExpiresAt != nil {
		out["auth_expires_at"] = m.RefreshExpiresAt.UTC().Format(time.RFC3339)
	}
}

func (c *component) Close(ctx context.Context) error {
	var err error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.cancel()
		c.mu.Unlock()
		c.wg.Wait()
		err = c.store.Close(ctx)
	})
	return err
}
