// Package photosyncer is a Viam generic component that copies a Google Photos library (photos and
// videos, originals plus Google's metadata) to a local folder.
//
// Google stopped letting apps read a whole Photos library in March 2025, so this works from
// Google Takeout: schedule a Photos export to Google Drive (it repeats every two months for a
// year), and the syncer downloads each archive from Drive, unpacks it into the folder, and
// indexes every file in Mongo. Archives dropped into a local inbox folder are imported too.
package photosyncer

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"golang.org/x/oauth2"
	"google.golang.org/api/drive/v3"

	"github.com/viam-modules/google-workspace/gmailsyncer"
)

// Model is the Viam model triplet for this component.
var Model = resource.NewModel("viam", "google-workspace", "photos-syncer")

func init() {
	resource.RegisterComponent(generic.API, Model, resource.Registration[resource.Resource, *Config]{
		Constructor: newComponent,
	})
}

// driveFactory turns an authenticated HTTP client into a DriveAPI. Tests replace it.
type driveFactory func(ctx context.Context, hc *http.Client) (DriveAPI, error)

type component struct {
	resource.Named
	resource.AlwaysRebuild

	logger    logging.Logger
	store     *Store
	destDir   string
	inboxDir  string
	poll      time.Duration
	oauth     *oauth2.Config // nil: inbox only
	tokenPath string
	ttl       time.Duration
	newDrive  driveFactory

	runCtx    context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
	trigger   chan struct{}

	mu         sync.Mutex
	drive      DriveAPI
	driveGen   int // bumped on each sign-in
	account    string
	phase      string
	current    string // archive being worked on
	downloaded int64
	total      int64
	importer   *Importer
	lastSync   time.Time
	lastErr    string
	lastStats  Stats
	passes     int // finished sync passes
	authState  string
	authRedir  string
}

func newComponent(ctx context.Context, _ resource.Dependencies, rawConf resource.Config, logger logging.Logger) (resource.Resource, error) {
	conf, err := resource.NativeConfig[*Config](rawConf)
	if err != nil {
		return nil, err
	}
	return NewComponent(ctx, rawConf.ResourceName(), conf, logger)
}

// NewComponent builds a photos-syncer and starts its loop.
func NewComponent(ctx context.Context, name resource.Name, conf *Config, logger logging.Logger) (resource.Resource, error) {
	var oauthConf *oauth2.Config
	if conf.usesDrive() {
		var err error
		oauthConf, err = gmailsyncer.OAuthConfigScopes(conf.CredentialsFile, conf.ClientID, conf.ClientSecret,
			drive.DriveReadonlyScope)
		if err != nil {
			return nil, err
		}
	}
	for _, d := range []string{conf.DestDir, conf.inboxDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("creating %s: %w", d, err)
		}
	}
	store, err := OpenStore(ctx, conf.mongoURI(), conf.database())
	if err != nil {
		return nil, err
	}
	folder := conf.DriveFolderID
	factory := func(ctx context.Context, hc *http.Client) (DriveAPI, error) { return NewDrive(ctx, hc, folder) }
	c := newComponentWith(name, store, conf.DestDir, conf.inboxDir(), conf.pollInterval(), oauthConf,
		conf.tokenFile(name.Name), conf.refreshTTL(), factory, logger)
	c.start()
	return c, nil
}

func newComponentWith(
	name resource.Name, store *Store, destDir, inboxDir string, poll time.Duration,
	oauthConf *oauth2.Config, tokenPath string, ttl time.Duration, newDrive driveFactory, logger logging.Logger,
) *component {
	runCtx, cancel := context.WithCancel(context.Background())
	return &component{
		Named:     name.AsNamed(),
		logger:    logger,
		store:     store,
		destDir:   destDir,
		inboxDir:  inboxDir,
		poll:      poll,
		oauth:     oauthConf,
		tokenPath: tokenPath,
		ttl:       ttl,
		newDrive:  newDrive,
		runCtx:    runCtx,
		cancel:    cancel,
		trigger:   make(chan struct{}, 1),
		phase:     "starting",
	}
}

// start signs in with a saved token, if any, and runs the sync loop.
func (c *component) start() {
	if c.oauth != nil {
		tok, err := gmailsyncer.LoadToken(c.tokenPath)
		switch {
		case err != nil:
			c.logger.Warnw("ignoring unusable token; sign in again", "error", err)
			c.lastErr = err.Error()
		case tok == nil:
			c.logger.Infow("photos-syncer needs Google Drive sign-in: send DoCommand {\"command\": \"auth_url\"}",
				"token_file", c.tokenPath)
		default:
			if err := c.useToken(tok); err != nil {
				c.lastErr = err.Error()
			}
		}
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.run(c.runCtx)
	}()
}

func (c *component) useToken(tok *oauth2.Token) error {
	hc := oauth2.NewClient(c.runCtx, gmailsyncer.TokenSource(c.runCtx, c.oauth, tok, c.tokenPath))
	hc.Timeout = 0 // archive downloads take as long as they take; ctx cancels them
	api, err := c.newDrive(c.runCtx, hc)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.drive = api
	c.driveGen++
	c.account = ""
	c.lastErr = ""
	c.mu.Unlock()
	return nil
}

func (c *component) run(ctx context.Context) {
	for {
		c.syncOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-c.trigger:
		case <-time.After(c.poll):
		}
	}
}

// TriggerSync starts a pass now (or right after the current one).
func (c *component) TriggerSync() {
	select {
	case c.trigger <- struct{}{}:
	default:
	}
}

func (c *component) setPhase(phase, current string) {
	c.mu.Lock()
	c.phase, c.current, c.downloaded, c.total = phase, current, 0, 0
	c.mu.Unlock()
}

func (c *component) syncOnce(ctx context.Context) {
	err := c.importInbox(ctx)
	if err == nil {
		err = c.importDrive(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.phase, c.current, c.importer = "idle", "", nil
	c.lastSync = time.Now().UTC()
	c.passes++
	if err != nil {
		c.lastErr = err.Error()
		c.logger.Warnw("photos sync pass failed", "error", err)
	} else {
		c.lastErr = ""
	}
}

// importInbox imports archives dropped into the inbox and moves each to imported/ when done.
func (c *component) importInbox(ctx context.Context) error {
	ents, err := os.ReadDir(c.inboxDir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range ents {
		if e.Type().IsRegular() && IsArchive(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		file := filepath.Join(c.inboxDir, n)
		fi, err := os.Stat(file)
		if err != nil {
			return err
		}
		id := "file:" + file + ":" + strconv.FormatInt(fi.Size(), 10) + ":" + strconv.FormatInt(fi.ModTime().Unix(), 10)
		done, err := c.store.Imported(ctx, id)
		if err != nil {
			return err
		}
		if !done {
			c.setPhase("importing", n)
			st, err := c.importFile(ctx, file, "")
			if err != nil {
				return fmt.Errorf("importing %s: %w", n, err)
			}
			err = c.store.MarkImported(ctx, &ImportDoc{
				ID: id, Name: n, Group: ArchiveGroup(n), Size: fi.Size(), Stats: st, ImportedAt: time.Now().UTC(),
			})
			if err != nil {
				return err
			}
		}
		moved := filepath.Join(c.inboxDir, "imported")
		if err := os.MkdirAll(moved, 0o755); err != nil {
			return err
		}
		if err := os.Rename(file, filepath.Join(moved, n)); err != nil {
			return err
		}
	}
	return nil
}

// importDrive downloads and imports every Takeout archive in Drive not imported yet.
func (c *component) importDrive(ctx context.Context) error {
	c.mu.Lock()
	api, gen, account := c.drive, c.driveGen, c.account
	c.mu.Unlock()
	if api == nil {
		return nil
	}
	if account == "" {
		var err error
		if account, err = api.Account(ctx); err != nil {
			return fmt.Errorf("google drive: %w", err)
		}
		c.mu.Lock()
		if c.driveGen == gen {
			c.account = account
		}
		c.mu.Unlock()
	}
	c.setPhase("listing", "")
	archives, err := api.ListArchives(ctx)
	if err != nil {
		return fmt.Errorf("listing takeout archives in google drive: %w", err)
	}
	downloads := filepath.Join(c.destDir, ".photos-syncer", "downloads")
	for _, a := range archives {
		id := "drive:" + a.ID
		done, err := c.store.Imported(ctx, id)
		if err != nil {
			return err
		}
		if done {
			continue
		}
		c.setPhase("downloading", a.Name)
		c.mu.Lock()
		c.total = a.Size
		c.mu.Unlock()
		file, err := downloadTo(ctx, api, a, downloads, func(n int64) {
			c.mu.Lock()
			c.downloaded = n
			c.mu.Unlock()
		})
		if err != nil {
			return err
		}
		c.setPhase("importing", a.Name)
		st, err := c.importFile(ctx, file, account)
		if err != nil {
			return fmt.Errorf("importing %s: %w", a.Name, err)
		}
		err = c.store.MarkImported(ctx, &ImportDoc{
			ID: id, Name: a.Name, Group: ArchiveGroup(a.Name), Account: account, Size: a.Size, Stats: st,
			ImportedAt: time.Now().UTC(),
		})
		if err != nil {
			return err
		}
		if err := os.Remove(file); err != nil {
			c.logger.Warnw("could not remove downloaded archive", "file", file, "error", err)
		}
	}
	return nil
}

func (c *component) importFile(ctx context.Context, file, account string) (Stats, error) {
	im := &Importer{Dest: c.destDir, Store: c.store, Account: account}
	c.mu.Lock()
	c.importer = im
	c.mu.Unlock()
	st, err := im.ImportArchive(ctx, file)
	c.mu.Lock()
	c.lastStats = st
	c.mu.Unlock()
	if err == nil {
		c.logger.Infow("imported takeout archive", "file", filepath.Base(file), "new", st.New,
			"duplicates", st.Duplicates, "sidecars", st.Sidecars)
	}
	return st, err
}

// DoCommand supports:
//
//	{"command": "status"}                      progress, plus photo counts from Mongo
//	{"command": "sync_now"}                    check Drive and the inbox now
//	{"command": "auth_url"}                    step 1 of Google Drive sign-in: a consent URL
//	{"command": "auth_url", "redirect_url": "http://127.0.0.1:8887/"}
//	{"command": "auth_code", "code": "<url>"}  step 2: the URL your browser was sent to (or the code)
func (c *component) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	switch cmd["command"] {
	case "status", nil:
		return c.Status(ctx)
	case "sync_now":
		c.TriggerSync()
		return map[string]interface{}{"triggered": true}, nil
	case "auth_url":
		if c.oauth == nil {
			return nil, fmt.Errorf("set client_id and client_secret (or credentials_file) to sign in to Google Drive")
		}
		redirect, _ := cmd["redirect_url"].(string)
		if redirect == "" {
			redirect = c.oauth.RedirectURL
		} else if err := gmailsyncer.CheckRedirectURL(redirect); err != nil {
			return nil, err
		}
		state := gmailsyncer.NewState()
		c.mu.Lock()
		c.authState, c.authRedir = state, redirect
		c.mu.Unlock()
		return map[string]interface{}{
			"url":          gmailsyncer.AuthURL(c.oauthFor(redirect), state),
			"state":        state,
			"redirect_url": redirect,
			"next_step": "Open url in a browser and approve. Your browser then goes to " + redirect + "... " +
				"If that page doesn't load, copy the whole URL from the address bar and send " +
				"{\"command\": \"auth_code\", \"code\": \"<that URL>\"}",
		}, nil
	case "auth_code":
		input, _ := cmd["code"].(string)
		return c.finishAuth(ctx, input)
	default:
		return nil, fmt.Errorf("unknown command %v (want status, sync_now, auth_url or auth_code)", cmd["command"])
	}
}

func (c *component) oauthFor(redirect string) *oauth2.Config {
	if redirect == "" || redirect == c.oauth.RedirectURL {
		return c.oauth
	}
	conf := *c.oauth
	conf.RedirectURL = redirect
	return &conf
}

func (c *component) finishAuth(ctx context.Context, input string) (map[string]interface{}, error) {
	if c.oauth == nil {
		return nil, fmt.Errorf("set client_id and client_secret (or credentials_file) to sign in to Google Drive")
	}
	c.mu.Lock()
	state, redirect := c.authState, c.authRedir
	c.mu.Unlock()
	if state == "" {
		return nil, fmt.Errorf("run {\"command\": \"auth_url\"} first")
	}
	code, err := gmailsyncer.ParseAuthResponse(input, state)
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
	if err := gmailsyncer.SaveToken(c.tokenPath, tok); err != nil {
		return nil, fmt.Errorf("saving token: %w", err)
	}
	meta := gmailsyncer.NewTokenMeta(tok, time.Now(), c.ttl)
	if err := gmailsyncer.SaveTokenMeta(c.tokenPath, meta); err != nil {
		c.logger.Warnw("could not save sign-in time", "error", err)
	}
	c.mu.Lock()
	c.authState, c.authRedir = "", ""
	c.mu.Unlock()
	if err := c.useToken(tok); err != nil {
		return nil, err
	}
	c.TriggerSync()
	out := map[string]interface{}{"authorized": true, "token_file": c.tokenPath, "syncing": true}
	addTokenMeta(out, meta)
	return out, nil
}

// Status reports what the syncer is doing. The fields the web app's accounts page reads
// (model, account, phase, needs_auth, token_file, last_error, last_sync_at, auth_expires_at)
// match gmail-syncer's.
func (c *component) Status(ctx context.Context) (map[string]interface{}, error) {
	c.mu.Lock()
	out := map[string]interface{}{
		"model":     Model.String(),
		"phase":     c.phase,
		"dest_dir":  c.destDir,
		"inbox_dir": c.inboxDir,
	}
	if c.current != "" {
		out["current_archive"] = c.current
	}
	if c.phase == "downloading" {
		out["downloaded_bytes"] = c.downloaded
		if c.total > 0 {
			out["archive_bytes"] = c.total
		}
	}
	if c.importer != nil {
		out["entries_done"] = c.importer.EntriesDone()
	}
	if c.account != "" {
		out["account"] = c.account
	}
	if !c.lastSync.IsZero() {
		out["last_sync_at"] = c.lastSync.Format(time.RFC3339)
	}
	if c.lastErr != "" {
		out["last_error"] = c.lastErr
	}
	out["last_archive"] = c.lastStats
	hasDrive := c.drive != nil
	lastErr := c.lastErr
	c.mu.Unlock()

	if c.oauth != nil {
		out["token_file"] = c.tokenPath
		needs := !hasDrive || strings.Contains(lastErr, "invalid_grant")
		out["needs_auth"] = needs
		if !hasDrive {
			out["next_step"] = "send {\"command\": \"auth_url\"} to sign in to Google Drive"
		}
		addTokenMeta(out, gmailsyncer.LoadTokenMeta(c.tokenPath))
	}
	counts, err := c.store.Counts(ctx)
	if err != nil {
		out["counts_error"] = err.Error()
	} else {
		for k, v := range counts {
			out["stored_"+k] = v
		}
	}
	return out, nil
}

func addTokenMeta(out map[string]interface{}, m *gmailsyncer.TokenMeta) {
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
		c.cancel()
		c.wg.Wait()
		err = c.store.Close(ctx)
	})
	return err
}
