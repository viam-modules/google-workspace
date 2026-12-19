package gmailsyncer

import (
	"errors"
	"fmt"
	"time"
)

// Defaults applied when a config field is left empty.
const (
	DefaultMongoURI = "mongodb://localhost:27017"
	DefaultDatabase = "google_workspace"
	DefaultWorkers  = 8
	// Gmail allows 6000 units/minute per user (100/s) and messages.get with format=raw costs 60
	// units, so the backfill tops out around 1.6 messages/s. 95 leaves a little headroom.
	DefaultQuotaUnitsPerS  = 95
	DefaultPollIntervalSec = 60
	// DefaultRefreshTokenDays is how long Google keeps a sign-in for an OAuth app in Testing mode.
	DefaultRefreshTokenDays = 7
)

// Config is the attribute block for the gmail-syncer component.
type Config struct {
	// MongoURI is where mail is stored. Defaults to a local mongod.
	MongoURI string `json:"mongo_uri,omitempty"`
	// Database is the Mongo database name. Defaults to "google_workspace".
	Database string `json:"database,omitempty"`

	// ClientID and ClientSecret are the Google OAuth "Desktop app" client. Alternatively set
	// CredentialsFile to the client JSON downloaded from Google Cloud console.
	// Calendar also asks Google for read-only access to the account's calendars, so the
	// calendar_events DoCommand (and chat's calendar tool) can read them. Turning it on
	// needs one new sign-in, and the Google Calendar API enabled in the Google project.
	Calendar        bool   `json:"calendar,omitempty"`
	ClientID        string `json:"client_id,omitempty"`
	ClientSecret    string `json:"client_secret,omitempty"`
	CredentialsFile string `json:"credentials_file,omitempty"`
	// TokenFile is where the OAuth token is kept. Defaults to gmail-token-<component name>.json in
	// the module's data directory.
	// The auth_url / auth_code DoCommands write it.
	TokenFile string `json:"token_file,omitempty"`

	// Workers is how many messages are fetched in parallel.
	Workers int `json:"workers,omitempty"`
	// QuotaUnitsPerSecond caps Gmail API usage. A raw messages.get is 60 units, so 95 ≈ 1.6 messages/s.
	// Keep it under your project's per-user quota (default 6000/minute = 100/s).
	QuotaUnitsPerSecond float64 `json:"quota_units_per_second,omitempty"`
	// PollIntervalSec is how often incremental sync runs after the backfill finishes.
	PollIntervalSec int `json:"poll_interval_sec,omitempty"`
	// IncludeSpamTrash also syncs messages in Spam and Trash. Defaults to true.
	IncludeSpamTrash *bool `json:"include_spam_trash,omitempty"`
	// Query optionally restricts the backfill with a Gmail search query (e.g. "after:2020/01/01").
	Query string `json:"query,omitempty"`
	// RefreshTokenDays is how long a sign-in lasts, used to report when it expires. Google
	// expires refresh tokens after 7 days while the OAuth app is in Testing mode (the default
	// here); set 0 once the app is published and sign-ins no longer expire. When Google's token
	// response says how long the refresh token lasts, that wins.
	RefreshTokenDays *float64 `json:"refresh_token_days,omitempty"`
}

// Validate implements resource.ConfigValidator.
func (c *Config) Validate(path string) ([]string, []string, error) {
	if c.CredentialsFile == "" && (c.ClientID == "" || c.ClientSecret == "") {
		return nil, nil, fmt.Errorf("%s: set client_id and client_secret (or credentials_file)", path)
	}
	if c.Workers < 0 || c.QuotaUnitsPerSecond < 0 || c.PollIntervalSec < 0 ||
		(c.RefreshTokenDays != nil && *c.RefreshTokenDays < 0) {
		return nil, nil, errors.New(path +
			": workers, quota_units_per_second, poll_interval_sec and refresh_token_days must be >= 0")
	}
	return nil, nil, nil
}

// Settings are the resolved runtime settings for a Syncer.
type Settings struct {
	Workers          int
	PollInterval     time.Duration
	IncludeSpamTrash bool
	Query            string
	// RefreshTokenTTL is how long a sign-in lasts (0: it doesn't expire).
	RefreshTokenTTL time.Duration
}

func (c *Config) mongoURI() string {
	if c.MongoURI == "" {
		return DefaultMongoURI
	}
	return c.MongoURI
}

func (c *Config) database() string {
	if c.Database == "" {
		return DefaultDatabase
	}
	return c.Database
}

func (c *Config) tokenFile(componentName string) string {
	if c.TokenFile == "" {
		path := DefaultTokenFile(componentName)
		adoptLegacyToken(path)
		return path
	}
	return c.TokenFile
}

func (c *Config) quota() float64 {
	if c.QuotaUnitsPerSecond == 0 {
		return DefaultQuotaUnitsPerS
	}
	return c.QuotaUnitsPerSecond
}

func (c *Config) settings() Settings {
	s := Settings{
		Workers:          c.Workers,
		PollInterval:     time.Duration(c.PollIntervalSec) * time.Second,
		IncludeSpamTrash: true,
		Query:            c.Query,
		RefreshTokenTTL:  DefaultRefreshTokenDays * 24 * time.Hour,
	}
	if c.RefreshTokenDays != nil {
		s.RefreshTokenTTL = time.Duration(*c.RefreshTokenDays * float64(24*time.Hour))
	}
	if s.Workers == 0 {
		s.Workers = DefaultWorkers
	}
	if s.PollInterval == 0 {
		s.PollInterval = DefaultPollIntervalSec * time.Second
	}
	if c.IncludeSpamTrash != nil {
		s.IncludeSpamTrash = *c.IncludeSpamTrash
	}
	return s
}
