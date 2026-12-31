// Package gateway serves the Telemetry console and project-scoped collectors.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/linlay/error-hub-server/internal/modules/errors/desktoperrors"
	"github.com/linlay/error-hub-server/internal/modules/rollout"
	"github.com/linlay/error-hub-server/internal/store"
)

type Config struct {
	AllowedHosts                     []string
	Dir, InitialPassword, SigningKey string
	SigningArchive                   string
	ProjectsFile                     string
	Proxies                          []string
	Secure                           bool
	UI                               fs.FS
	SSOIssuer, SSOAudience           string
	SSOPublicKey                     *rsa.PublicKey
	BindingIssuer, BindingAudience   string
	BindingPublicKey                 *rsa.PublicKey
	EmployeeClaim                    string
}
type Gateway struct {
	desktopErrors                                                                                   *desktoperrors.Store
	noticeLimit, receiptLimit                                                                       reportLimiter
	reportLimit, profileLimit, feedbackLimit, usageLimit, rolloutLimit, bindingLimit, orgUsageLimit reportLimiter
	reportNow                                                                                       func() time.Time
	proxies                                                                                         []string
}
type Project struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Environment  string `json:"environment"`
	Kind         string `json:"kind"`
	Enabled      bool   `json:"enabled"`
	TokenPending bool   `json:"tokenPending,omitempty"`

	digest  []byte
	gateway *Gateway
}
type Hub struct {
	cfg        Config
	db, reader *sql.DB
	mu         sync.RWMutex
	projects   map[string]Project

	rollout    *rollout.Manager
	loginLimit loginLimiter
	clock      func() time.Time
}

func (h *Hub) now() time.Time {
	if h.clock != nil {
		return h.clock()
	}
	return time.Now()
}

func Open(cfg Config) (*Hub, error) {
	for _, v := range cfg.Proxies {
		if _, e := netip.ParsePrefix(v); e != nil {
			return nil, fmt.Errorf("invalid trusted proxy: %w", e)
		}
	}
	if cfg.Dir == "" {
		return nil, errors.New("data directory required")
	}
	projects, err := readProjects(cfg.ProjectsFile)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Dir, 0700); err != nil {
		return nil, err
	}
	db, reader, err := store.OpenCatalog(filepath.Join(cfg.Dir, "catalog.sqlite"))
	if err != nil {
		return nil, err
	}
	h := &Hub{db: db, reader: reader, cfg: cfg, projects: map[string]Project{}}
	h.cfg.InitialPassword = ""
	h.rollout, err = rollout.New(cfg.SigningKey, cfg.SigningArchive, reader)
	if err != nil {
		h.Close()
		return nil, err
	}

	if err := h.init(cfg.InitialPassword, projects); err != nil {
		h.Close()
		return nil, err
	}
	return h, nil
}
func (h *Hub) init(password string, projects []projectSpec) error {
	if err := store.CleanCatalog(context.Background(), h.db, time.Now()); err != nil {
		return err
	}
	if err := h.bootstrap(password); err != nil {
		return err
	}
	if err := h.ensureProjects(projects); err != nil {
		return err
	}
	rows, err := h.db.Query("SELECT id,name,environment,kind,enabled,token_hash FROM projects")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p Project
		if err = rows.Scan(&p.ID, &p.Name, &p.Environment, &p.Kind, &p.Enabled, &p.digest); err != nil {
			return err
		}
		if err = h.attach(&p); err != nil {
			return err
		}
		h.projects[p.ID] = p
	}
	return rows.Err()
}
func (h *Hub) attach(p *Project) error {
	if p.Kind != "client" && p.Kind != "service" {
		return errors.New("invalid project kind")
	}
	named := p.Kind == "client" && p.Environment == "" && fixedClient(p.Name)
	if id, err := hex.DecodeString(p.ID); (!named || p.ID != p.Name) && (err != nil || len(id) != 16) {
		return errors.New("invalid project id")
	}
	s, err := desktoperrors.OpenProject(context.Background(), filepath.Join(h.cfg.Dir, p.ID+".sqlite"), p.Kind == "service")
	if err != nil {
		return err
	}
	g := &Gateway{desktopErrors: s, proxies: h.cfg.Proxies, reportNow: time.Now}
	p.gateway = g
	p.TokenPending = p.Kind == "service" && len(p.digest) == 0
	return nil
}
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.projects {
		p.gateway.desktopErrors.Close()
	}
	h.reader.Close()
	h.db.Close()
}
func (h *Hub) Clean(ctx context.Context, now time.Time) error {
	h.mu.RLock()
	var stores []*desktoperrors.Store
	for _, p := range h.projects {
		stores = append(stores, p.gateway.desktopErrors)
	}
	h.mu.RUnlock()
	for _, s := range stores {
		if err := s.Clean(ctx, now); err != nil {
			return err
		}
	}
	return store.CleanCatalog(ctx, h.db, now)
}
func random(n int) string  { b := make([]byte, n); _, _ = rand.Read(b); return hex.EncodeToString(b) }
func hash(s string) []byte { v := sha256.Sum256([]byte(s)); return v[:] }
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]) != "application/json" {
		writeError(w, 415, "JSON required")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		writeError(w, 400, "Invalid input")
		return false
	}
	return true
}
func (h *Hub) Handler() http.Handler {
	r := chi.NewRouter()
	cross := http.NewCrossOriginProtection()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; object-src 'none'; base-uri 'none'")
			if strings.HasPrefix(r.URL.Path, "/api/v1/") && !h.allowsCollectorHost(r.Host) {
				writeError(w, http.StatusForbidden, "Host not allowed")
				return
			}
			if (r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/")) && cross.Check(r) != nil {
				writeError(w, 403, "Same origin required")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if h.db.PingContext(r.Context()) != nil {
			writeError(w, 503, "Storage unavailable")
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	r.Post("/api/v1/events", h.collect)
	r.Post("/api/v1/profile", h.collectProfile)
	r.Post("/api/v1/usage", h.collectUsage)
	r.Post("/api/v1/rollout", h.pullRollout)
	r.Post("/api/v1/notices", h.noticeClient)
	r.Post("/api/v1/notices/receipt", h.noticeClient)
	r.Post("/api/v1/feedback", h.collectFeedback)
	r.Post("/api/v1/org/binding", h.collectOrgBinding)
	r.Delete("/api/v1/org/binding", h.collectOrgBinding)
	r.Post("/api/v1/org/usage", h.collectOrgUsage)
	r.Post("/admin/auth/login", h.login)
	r.Group(func(r chi.Router) {
		r.Use(h.auth)
		r.Get("/admin/auth/me", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, current(r)) })
		r.Post("/admin/auth/logout", h.logout)
		r.Put("/admin/auth/password", h.password)
		r.Get("/admin/projects", h.listProjects)
		r.Get("/admin/audit", h.audit)
		r.Get("/admin/notices", h.manageNotices)
		r.Post("/admin/notices", h.manageNotices)
		r.Get("/admin/overview", h.overview)
		r.Get("/admin/rollout/{view}", h.manageRollout)
		r.Put("/admin/rollout/{view}", h.manageRollout)
		r.Delete("/admin/rollout/{view}", h.manageRollout)
		r.Post("/admin/rollout/{view}", h.manageRollout)
		r.Get("/admin/profiles/{view}", h.profiles)
		r.Get("/admin/versions/quality", h.versionQuality)
		r.Get("/admin/usage/{view}", h.usage)
		r.Get("/admin/org/departments", h.adminOrgDepartments)
		r.Post("/admin/org/import", h.adminOrgImport)
		r.Get("/admin/org/users", h.adminOrgUsers)
		r.Get("/admin/org/users/{id}", h.adminOrgUserDetail)
		r.Delete("/admin/org/bindings/{project}/{deviceId}", h.adminOrgRevokeBinding)
		r.Get("/admin/org/usage/{view}", h.adminOrgUsage)
		r.Get("/admin/feedback", h.feedback)
		r.Get("/admin/feedback/{id}", h.feedback)
		r.Get("/admin/feedback/{id}/history", h.feedback)
		r.Put("/admin/feedback/{id}", h.feedback)
		r.Post("/admin/projects", h.createProject)
		r.Put("/admin/projects/{project}", h.updateProject)
		r.Get("/admin/users", h.accounts)
		r.Post("/admin/users", h.accounts)
		r.Delete("/admin/users/{username}", h.accounts)
		r.Get("/admin/issues", h.issues)
		r.Get("/admin/issues/{id}", h.issues)
		r.Put("/admin/issues/{id}", h.issues)
		r.Get("/admin/issues/{id}/accounts", h.issues)
		r.Post("/admin/report-accounts/search", h.issues)
		r.Get("/admin/issues/{id}/history", h.issues)
		r.Get("/admin/stats/daily", h.issues)
	})
	if h.cfg.UI != nil {
		files := http.FileServerFS(h.cfg.UI)
		r.Get("/", files.ServeHTTP)
		r.Get("/assets/*", files.ServeHTTP)
	}
	return r
}
func (h *Hub) lookup(id string) (Project, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	p, ok := h.projects[id]
	return p, ok
}
func (h *Hub) permittedProject(w http.ResponseWriter, r *http.Request) (Project, bool) {
	id := r.Header.Get("X-Project-ID")
	p, ok := h.lookup(id)
	u := current(r)
	if len(r.Header.Values("X-Project-ID")) != 1 || !ok || u.Project != "" && u.Project != p.ID {
		writeError(w, 403, "Project access denied")
		return Project{}, false
	}
	return p, true
}
func (h *Hub) issues(w http.ResponseWriter, r *http.Request) {
	p, ok := h.permittedProject(w, r)
	if !ok {
		return
	}
	u := current(r)
	if r.Method != http.MethodGet && u.Project != "" {
		writeError(w, 403, "Read only")
		return
	}
	g := p.gateway
	if !g.desktopErrorsAvailable(w) {
		return
	}
	if r.Method == http.MethodPost {
		if p.Kind != "client" {
			writeError(w, 403, "Account access denied")
			return
		}
		var in struct {
			Search string `json:"search"`
		}
		if !readJSON(w, r, &in) {
			return
		}
		matches, err := g.desktopErrors.SearchAccounts(r.Context(), strings.TrimSpace(in.Search), g.reportNow())
		if err != nil {
			desktopErrorsFailure(w, err)
			return
		}
		writeJSON(w, 200, matches)
		return
	}
	if chi.RouteContext(r.Context()).RoutePattern() == "/admin/issues/{id}/history" || r.URL.Path == "/admin/stats/daily" {
		var v any
		var err error
		if r.URL.Path == "/admin/stats/daily" {
			v, err = g.desktopErrors.DailyStats(r.Context(), g.reportNow())
		} else {
			v, err = g.desktopErrors.History(r.Context(), chi.URLParam(r, "id"))
		}
		if err != nil {
			desktopErrorsFailure(w, err)
			return
		}
		writeJSON(w, 200, v)
		return
	}
	h.adminDesktopErrors(w, r, p)
}
