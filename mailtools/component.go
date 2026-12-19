// Package mailtools is viam:google-workspace:mail, a Viam generic component that gives a
// chat agent (viam:chat-agent:agent, through its tool_components) read-only
// tools over the mail gmail-syncer keeps in MongoDB: search_mail,
// read_message, read_thread, and read_attachment. It also builds the
// full-text index and extracts attachment text in the background. Mail
// never leaves the machine: the tools query the local Mongo.
package mailtools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"

	"github.com/viam-modules/chat-agent/agent"

	"github.com/viam-modules/google-workspace/gmailsyncer"
)

// Model is viam:google-workspace:mail.
var Model = resource.NewModel("viam", "google-workspace", "mail")

func init() {
	resource.RegisterComponent(generic.API, Model, resource.Registration[resource.Resource, *Config]{
		Constructor: newComponent,
	})
}

// Config is the component's attributes.
type Config struct {
	// MongoURI is gmail-syncer's Mongo (default mongodb://localhost:27017).
	MongoURI string `json:"mongo_uri,omitempty"`
	// Database is gmail-syncer's database (default "google_workspace").
	Database string `json:"database,omitempty"`
	// Accounts limits the mail the agent can see (default: all accounts).
	Accounts         []string `json:"accounts,omitempty"`
	IncludeSpamTrash bool     `json:"include_spam_trash,omitempty"`
	// EnsureTextIndex builds the full-text index if missing (default true).
	EnsureTextIndex *bool `json:"ensure_text_index,omitempty"`
	// Attachments configures reading attachment text (read_attachment and
	// attachment matches in search_mail). Extraction is local: poppler,
	// tesseract, and Go; the module apt-installs poppler-utils and
	// tesseract-ocr when missing and running as root.
	Attachments *AttachmentConfig `json:"attachments,omitempty"`
	// StyleExamples configures writing_samples, which shows the model
	// emails the user wrote so drafts sound like them (default on).
	StyleExamples *StyleConfig `json:"style_examples,omitempty"`
	// UserEmails are the user's own addresses, used to pick mail they
	// wrote for writing_samples. The chat agent's user_emails (sent with
	// the tools request) are used when this is empty.
	UserEmails []string `json:"user_emails,omitempty"`
}

func (c *Config) withDefaults() Config {
	out := *c
	if out.MongoURI == "" {
		out.MongoURI = "mongodb://localhost:27017"
	}
	if out.Database == "" {
		out.Database = gmailsyncer.DefaultDatabase
	}
	return out
}

// Validate implements resource.ConfigValidator.
func (c *Config) Validate(string) ([]string, []string, error) { return nil, nil, nil }

// AttachmentConfig is the attachments attribute.
type AttachmentConfig struct {
	// Off disables attachment reading entirely.
	Off bool `json:"off,omitempty"`
	// Index extracts text from every document attachment in the
	// background so search_mail can match it (default true).
	Index *bool `json:"index,omitempty"`
	// OCR scanned PDFs during background indexing (default true).
	// read_attachment always OCRs scans and images on demand.
	OCR *bool `json:"ocr,omitempty"`
	// Workers is how many attachments are extracted at once (default 4).
	Workers int `json:"workers,omitempty"`
}

func (a *AttachmentConfig) on() bool    { return a == nil || !a.Off }
func (a *AttachmentConfig) index() bool { return a.on() && (a == nil || a.Index == nil || *a.Index) }
func (a *AttachmentConfig) ocr() bool   { return a == nil || a.OCR == nil || *a.OCR }
func (a *AttachmentConfig) workers() int {
	if a == nil || a.Workers <= 0 {
		return 4
	}
	return a.Workers
}

// Prompt text the component hands the chat agent with its tools.
const (
	PromptMail = `Email: you have read-only access to the user's complete email archive (search_mail, read_message, read_thread). Search it before answering any question about people, events, plans, commitments, or past conversations. Try names, nicknames, email addresses, distinctive words, and date ranges. Cite emails by date and subject, e.g. (2026-03-04, "Re: Lisbon offsite").`

	PromptAttachments = ` Many facts (sizes, prices, dates, terms, plans) are only in attachments, not in the email body. search_mail also matches text inside attachments and lists each message's attachments; when an attachment could hold the answer, read it with read_attachment before saying you can't find something.`

	PromptUserEmails = ` Mail from the user's own addresses was written by the user; label SENT also marks it.`
)

type component struct {
	resource.Named
	resource.AlwaysRebuild
	logger logging.Logger

	cfg    Config
	client *mongo.Client
	mail   *Mail
	tools  map[string]*agent.Tool
	order  []string

	mu       sync.Mutex
	indexing bool
	indexErr error

	stop context.CancelFunc
	wg   sync.WaitGroup
}

func newComponent(ctx context.Context, _ resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {
	cfg, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return nil, err
	}
	return NewComponent(ctx, conf.ResourceName(), cfg, logger)
}

// NewComponent builds the component (exported for tests).
func NewComponent(ctx context.Context, name resource.Name, conf *Config, logger logging.Logger) (resource.Resource, error) {
	cfg := conf.withDefaults()
	client, err := mongo.Connect(options.Client().ApplyURI(cfg.MongoURI).SetAppName("google-workspace-mail"))
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(pctx, nil); err != nil {
		_ = client.Disconnect(ctx)
		return nil, fmt.Errorf("mongo ping: %w", err)
	}
	db := client.Database(cfg.Database)
	mail := &Mail{
		Messages:         db.Collection("messages"),
		Accounts:         cfg.Accounts,
		IncludeSpamTrash: cfg.IncludeSpamTrash,
		Now:              time.Now,
		Style:            cfg.StyleExamples,
	}
	mail.SetUserEmails(cfg.UserEmails)
	if cfg.Attachments.on() {
		mail.Atts = NewAttachments(db, cfg.Attachments.ocr(), logger)
	}
	c := &component{
		Named:  name.AsNamed(),
		logger: logger,
		cfg:    cfg,
		client: client,
		mail:   mail,
		tools:  map[string]*agent.Tool{},
	}
	for _, t := range mail.Tools() {
		c.tools[t.Def.Name] = t
		c.order = append(c.order, t.Def.Name)
	}
	bg, stop := context.WithCancel(context.Background())
	c.stop = stop
	if cfg.EnsureTextIndex == nil || *cfg.EnsureTextIndex {
		c.indexing = true
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			err := mail.EnsureTextIndex(bg)
			c.mu.Lock()
			c.indexing, c.indexErr = false, err
			c.mu.Unlock()
			if err != nil && bg.Err() == nil {
				logger.Warnf("building the mail text index: %v", err)
			}
		}()
	}
	if mail.Atts != nil && cfg.Attachments.index() {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			mail.RunIndexer(bg, cfg.Attachments.workers())
		}()
	} else if mail.Atts != nil {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			if err := EnsureExtractTools(bg); err != nil {
				logger.Warnf("attachment text: %v", err)
			}
			_ = mail.Atts.EnsureIndex(bg)
		}()
	}
	return c, nil
}

// Prompt is the system prompt text that goes with the tools.
func (c *component) Prompt(userEmails []string) string {
	p := PromptMail
	if c.mail.Atts != nil {
		p += PromptAttachments
	}
	if len(userEmails) > 0 {
		p += PromptUserEmails
	}
	if c.mail.Style.on() {
		p += PromptStyle
	}
	return p
}

// Verbs lists the DoCommand verbs.
var Verbs = []string{"tools", "call_tool", "status"}

// DoCommand answers the chat agent's tool protocol:
//
//	{"command": "tools"} -> {"tools": [...], "prompt": "..."}
//	{"command": "call_tool", "name": "search_mail", "arguments": {...}} -> {"result": "..."}
//
// and "status".
func (c *component) DoCommand(ctx context.Context, cmd map[string]any) (map[string]any, error) {
	switch verb, _ := cmd["command"].(string); verb {
	case "tools":
		var emails []string
		if list, ok := cmd["user_emails"].([]any); ok {
			for _, e := range list {
				if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
					emails = append(emails, s)
				}
			}
		}
		if len(c.cfg.UserEmails) == 0 && len(emails) > 0 {
			c.mail.SetUserEmails(emails)
		}
		var tools []any
		for _, n := range c.order {
			t := c.tools[n]
			tools = append(tools, map[string]any{
				"name": t.Def.Name, "description": t.Def.Description,
				"parameters": t.Def.Parameters, "read_only": t.ReadOnly,
			})
		}
		// Plain JSON types only, so the reply survives the trip through
		// protobuf Struct (schemas hold []string and the like).
		b, err := json.Marshal(tools)
		if err != nil {
			return nil, err
		}
		var plain []any
		if err := json.Unmarshal(b, &plain); err != nil {
			return nil, err
		}
		return map[string]any{"tools": plain, "prompt": c.Prompt(emails)}, nil
	case "call_tool":
		name, _ := cmd["name"].(string)
		t := c.tools[name]
		if t == nil {
			return nil, fmt.Errorf("unknown tool %q (have %s)", name, strings.Join(c.order, ", "))
		}
		args := "{}"
		if a, ok := cmd["arguments"]; ok && a != nil {
			if s, ok := a.(string); ok {
				args = s
			} else {
				b, err := json.Marshal(a)
				if err != nil {
					return nil, err
				}
				args = string(b)
			}
		}
		out, err := t.Run(ctx, args)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": out}, nil
	case "status", "":
		return c.status(), nil
	case "help":
		return map[string]any{"verbs": Verbs}, nil
	default:
		return nil, fmt.Errorf("unknown command %q (have %s)", verb, strings.Join(Verbs, ", "))
	}
}

func (c *component) status() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]any{
		"text_index_building": c.indexing,
		"tools":               slices.Clone(c.order),
	}
	if c.indexErr != nil {
		out["text_index_error"] = c.indexErr.Error()
	}
	if c.mail.Atts != nil {
		out["attachment_index"] = c.mail.Atts.Stats()
	}
	return out
}

func (c *component) Close(ctx context.Context) error {
	c.stop()
	c.wg.Wait()
	return c.client.Disconnect(ctx)
}
