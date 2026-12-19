// Package webapp is viam:google-workspace:accounts, a Viam generic component that serves
// the Google accounts page: it shows every gmail-syncer and photos-syncer
// on the machine and signs them in to Google.
//
// The page is TypeScript on the Viam TypeScript SDK (see src/). It connects
// to the machine over WebRTC through app.viam.com and calls the syncers'
// DoCommand verbs itself. This component only serves the built page and
// cookies carrying the machine's address and API key (from the module's
// environment) so the page can connect. The same page also runs as a Viam
// application (meta.json). The chat UI is viam:chat-agent:webapp.
package webapp

import (
	"context"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	rutils "go.viam.com/rdk/utils"
)

// Model is viam:google-workspace:accounts.
var Model = resource.NewModel("viam", "google-workspace", "accounts")

// DefaultPort is used when the config sets none (8888 is the chat UI's).
const DefaultPort = 8887

func init() {
	resource.RegisterComponent(generic.API, Model, resource.Registration[resource.Resource, *Config]{
		Constructor: newComponent,
	})
}

// Config is the component's attributes.
type Config struct {
	// Port to listen on (default 8887).
	Port int `json:"port,omitempty"`
	// Host to bind (default all interfaces). Use 127.0.0.1 to keep the UI
	// local to the machine.
	Host string `json:"host,omitempty"`
	// Password, if set, requires HTTP basic auth (any user name) before the
	// page, and with it the machine's API key, is served.
	Password string `json:"password,omitempty"`
}

// Validate implements resource.ConfigValidator.
func (c *Config) Validate(path string) ([]string, []string, error) {
	if c.Port < 0 || c.Port > 65535 {
		return nil, nil, fmt.Errorf("%s: port %d out of range", path, c.Port)
	}
	return nil, nil, nil
}

// Addr is the listen address the config asks for.
func (c *Config) Addr() string {
	port := c.Port
	if port == 0 {
		port = DefaultPort
	}
	return net.JoinHostPort(c.Host, strconv.Itoa(port))
}

//go:embed all:dist
var embedded embed.FS

// Dist is the built page (webapp/dist, from `make webapp`).
func Dist() fs.FS {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}

type component struct {
	resource.Named
	resource.AlwaysRebuild
	logger logging.Logger

	srv  *http.Server
	ln   net.Listener
	done chan struct{}
}

func newComponent(_ context.Context, _ resource.Dependencies, conf resource.Config, logger logging.Logger) (resource.Resource, error) {
	cfg, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return nil, err
	}
	return Start(conf.ResourceName(), cfg, Dist(), logger)
}

// Start listens and serves the page from dist (exported for tests and tools).
func Start(name resource.Name, cfg *Config, dist fs.FS, logger logging.Logger) (resource.Resource, error) {
	if _, err := fs.Stat(dist, "index.html"); err != nil {
		logger.Warnf("the web app was built without its page (run `make webapp`); serving a placeholder")
	}
	creds := MachineCookies()
	if len(creds) == 0 {
		logger.Warnf("no %s/%s/%s in the environment: the page will need ?host=&api-key=&authEntity= to connect",
			rutils.MachineFQDNEnvVar, rutils.APIKeyIDEnvVar, rutils.APIKeyEnvVar)
	}
	ln, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		return nil, err
	}
	c := &component{
		Named:  name.AsNamed(),
		logger: logger,
		ln:     ln,
		done:   make(chan struct{}),
		srv:    &http.Server{Handler: NewHandler(cfg, dist, creds), ReadHeaderTimeout: 10 * time.Second},
	}
	go func() {
		defer close(c.done)
		if err := c.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Errorf("web app server: %v", err)
		}
	}()
	logger.Infof("google accounts page listening on http://%s", ln.Addr())
	return c, nil
}

func (c *component) DoCommand(context.Context, map[string]any) (map[string]any, error) {
	return map[string]any{"addr": c.ln.Addr().String()}, nil
}

func (c *component) Close(ctx context.Context) error {
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := c.srv.Shutdown(sctx)
	if err != nil {
		err = c.srv.Close()
	}
	<-c.done
	return err
}

// MachineCookies are the cookies the page reads to connect to this machine:
// host, api-key-id, and api-key, from the environment viam-server gives
// modules. Nil when any is missing.
func MachineCookies() []*http.Cookie {
	var out []*http.Cookie
	for _, kv := range [][2]string{
		{"host", rutils.MachineFQDNEnvVar},
		{"api-key-id", rutils.APIKeyIDEnvVar},
		{"api-key", rutils.APIKeyEnvVar},
	} {
		v := os.Getenv(kv[1])
		if v == "" {
			return nil
		}
		out = append(out, &http.Cookie{Name: kv[0], Value: v, Path: "/", SameSite: http.SameSiteStrictMode})
	}
	return out
}

const placeholder = `<!DOCTYPE html><title>Google accounts</title><p>This build of viam:google-workspace has no web page. Run <code>make webapp</code> (needs Node.js) and rebuild the module.</p>`

// NewHandler serves dist and the machine cookies.
func NewHandler(cfg *Config, dist fs.FS, cookies []*http.Cookie) http.Handler {
	_, err := fs.Stat(dist, "index.html")
	built := err == nil

	mux := http.NewServeMux()
	if built {
		mux.Handle("GET /", http.FileServerFS(dist))
	} else {
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(placeholder))
		})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.Password != "" {
			_, pw, ok := r.BasicAuth()
			if !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(cfg.Password)) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="google-workspace"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		for _, c := range cookies {
			http.SetCookie(w, c)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		mux.ServeHTTP(w, r)
	})
}
