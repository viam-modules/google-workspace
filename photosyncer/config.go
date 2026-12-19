package photosyncer

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/viam-modules/google-workspace/gmailsyncer"
)

// Defaults applied when a config field is left empty.
const (
	DefaultMongoURI        = "mongodb://localhost:27017"
	DefaultDatabase        = "google_workspace"
	DefaultPollIntervalSec = 3600
	// DefaultRefreshTokenDays is how long Google keeps a sign-in for an OAuth app in Testing mode.
	DefaultRefreshTokenDays = 7
)

// Config is the attribute block for the photos-syncer component.
type Config struct {
	// DestDir is where photos and videos go: <dest_dir>/<year>/<file>. Required.
	DestDir string `json:"dest_dir"`
	// InboxDir is a folder to drop Takeout archives into by hand. Imported archives move to its
	// imported/ subfolder. Defaults to <dest_dir>/takeout-inbox.
	InboxDir string `json:"inbox_dir,omitempty"`

	// MongoURI and Database hold the photo index. Default: local mongod, database "google_workspace".
	MongoURI string `json:"mongo_uri,omitempty"`
	Database string `json:"database,omitempty"`

	// ClientID and ClientSecret (or CredentialsFile) are a Google OAuth "Desktop app" client with
	// the Drive API enabled. With them, the syncer signs in to Google Drive and imports the
	// Takeout exports Google delivers there. Without them, only inbox_dir is imported.
	ClientID        string `json:"client_id,omitempty"`
	ClientSecret    string `json:"client_secret,omitempty"`
	CredentialsFile string `json:"credentials_file,omitempty"`
	// TokenFile defaults to photos-token-<component name>.json in the module's data directory.
	TokenFile string `json:"token_file,omitempty"`
	// DriveFolderID limits the Drive search to one folder (Takeout uses a folder named "Takeout").
	DriveFolderID string `json:"drive_folder_id,omitempty"`

	// PollIntervalSec is how often Drive and the inbox are checked. Default 3600.
	PollIntervalSec int `json:"poll_interval_sec,omitempty"`
	// RefreshTokenDays: see gmail-syncer. 7 while the OAuth app is in Testing mode; 0 once published.
	RefreshTokenDays *float64 `json:"refresh_token_days,omitempty"`
}

// Validate implements resource.ConfigValidator.
func (c *Config) Validate(path string) ([]string, []string, error) {
	if c.DestDir == "" {
		return nil, nil, fmt.Errorf("%s: dest_dir is required", path)
	}
	if !filepath.IsAbs(c.DestDir) || (c.InboxDir != "" && !filepath.IsAbs(c.InboxDir)) {
		return nil, nil, fmt.Errorf("%s: dest_dir and inbox_dir must be absolute paths", path)
	}
	if (c.ClientID == "") != (c.ClientSecret == "") {
		return nil, nil, fmt.Errorf("%s: set both client_id and client_secret, or neither", path)
	}
	if c.PollIntervalSec < 0 || (c.RefreshTokenDays != nil && *c.RefreshTokenDays < 0) {
		return nil, nil, errors.New(path + ": poll_interval_sec and refresh_token_days must be >= 0")
	}
	return nil, nil, nil
}

func (c *Config) usesDrive() bool { return c.CredentialsFile != "" || c.ClientID != "" }

func (c *Config) inboxDir() string {
	if c.InboxDir == "" {
		return filepath.Join(c.DestDir, "takeout-inbox")
	}
	return c.InboxDir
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
		return filepath.Join(gmailsyncer.TokenDir(), "photos-token-"+componentName+".json")
	}
	return c.TokenFile
}

func (c *Config) pollInterval() time.Duration {
	if c.PollIntervalSec == 0 {
		return DefaultPollIntervalSec * time.Second
	}
	return time.Duration(c.PollIntervalSec) * time.Second
}

func (c *Config) refreshTTL() time.Duration {
	if c.RefreshTokenDays != nil {
		return time.Duration(*c.RefreshTokenDays * float64(24*time.Hour))
	}
	return DefaultRefreshTokenDays * 24 * time.Hour
}
