package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"duckyard/internal/apppackage"

	"golang.org/x/sys/unix"
)

const api = "/api/v1"

var slug = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

type Config struct {
	StateDir, CatalogDir, WebDir, Password string
	TLSNames                               []string
	TLSCert, TLSKey                        string
	OfflineAfter                           time.Duration
	MarketplaceGitConfig                   string
}

type Server struct {
	store                *store
	ca                   *authority
	tls                  *tls.Config
	lock                 *os.File
	password             [32]byte
	offline              time.Duration
	apps                 []*apppackage.Package
	marketplaceGitConfig string
	marketplaceSyncs     sync.Map
	webDir               string
	mux                  *http.ServeMux
	mu                   sync.Mutex
	sessions             map[string]adminSession
	terminals            terminalBroker
}

func Open(c Config) (*Server, error) {
	if len(c.Password) < 12 {
		return nil, errors.New("administrator password must contain at least 12 bytes")
	}
	if c.OfflineAfter <= 0 {
		return nil, errors.New("offline threshold must be positive")
	}
	dir, err := filepath.Abs(c.StateDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("server state must be private (chmod 700 %s)", dir)
	}
	if c.WebDir != "" {
		if _, err := os.Stat(filepath.Join(c.WebDir, "index.html")); err != nil {
			return nil, fmt.Errorf("web assets: %w", err)
		}
	}
	apps, err := apppackage.Load(c.CatalogDir)
	if err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	sort.Slice(apps, func(i, j int) bool {
		a, b := apps[i].Manifest.Metadata, apps[j].Manifest.Metadata
		if a.ID == b.ID {
			return a.Version < b.Version
		}
		return a.ID < b.ID
	})
	if c.MarketplaceGitConfig != "" {
		c.MarketplaceGitConfig, err = filepath.Abs(c.MarketplaceGitConfig)
		if err != nil {
			return nil, err
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, "server.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("server state is already in use")
	}
	s := &Server{lock: lock, password: sha256.Sum256([]byte(c.Password)), offline: c.OfflineAfter, apps: apps, marketplaceGitConfig: c.MarketplaceGitConfig, webDir: c.WebDir, sessions: map[string]adminSession{}, terminals: newTerminalBroker()}
	defer func() {
		if s.mux == nil {
			s.Close()
		}
	}()
	s.store, err = openStore(dir)
	if err != nil {
		return nil, err
	}
	var registeredHosts bool
	if err := s.store.db.QueryRow("SELECT EXISTS (SELECT 1 FROM hosts)").Scan(&registeredHosts); err != nil {
		return nil, err
	}
	s.ca, err = openAuthority(dir, !registeredHosts)
	if err != nil {
		return nil, err
	}
	s.tls, err = s.ca.tlsConfig(c.TLSNames, c.TLSCert, c.TLSKey)
	if err != nil {
		return nil, err
	}
	s.routes()
	return s, nil
}

func (s *Server) TLSConfig() *tls.Config { return s.tls }

func (s *Server) Close() {
	s.terminals.close()
	s.mu.Lock()
	for _, session := range s.sessions {
		session.cancel()
	}
	clear(s.sessions)
	s.mu.Unlock()
	if s.store != nil {
		s.store.db.Close()
	}
	s.lock.Close()
}

type apiError struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Type   string `json:"type"`
}

func (e *apiError) Error() string { return e.Detail }

func issue(status int, code, detail string) *apiError {
	return &apiError{Status: status, Code: code, Title: http.StatusText(status), Detail: detail, Type: "about:blank"}
}

func failure(w http.ResponseWriter, r *http.Request, err error) {
	var p *apiError
	switch {
	case errors.As(err, &p):
	case errors.Is(err, sql.ErrNoRows):
		p = issue(404, "NOT_FOUND", "The requested record was not found.")
	case errors.Is(err, context.Canceled):
		return
	default:
		slog.Error("request failed", "method", r.Method, "route", r.Pattern, "error", err)
		p = issue(500, "INTERNAL_ERROR", "The request could not be completed.")
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}

func reply(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func readJSON(w http.ResponseWriter, r *http.Request, out any, limit int64) error {
	if media := strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]); media != "application/json" {
		return issue(415, "JSON_REQUIRED", "Use Content-Type application/json.")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return issue(400, "INVALID_JSON", "The request body does not match the JSON API.")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return issue(400, "INVALID_JSON", "Send exactly one JSON value.")
	}
	return nil
}

type endpoint func(http.ResponseWriter, *http.Request) error

func handle(f endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := f(w, r); err != nil {
			failure(w, r, err)
		}
	}
}

func (s *Server) routes() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.store.db.PingContext(r.Context()); err != nil {
			failure(w, r, issue(503, "DATABASE_UNAVAILABLE", "Database is unavailable."))
			return
		}
		reply(w, 200, map[string]string{"status": "ok"})
	})
	admin := func(route string, f endpoint) { mux.HandleFunc(route, handle(s.admin(f))) }
	agent := func(route string, f agentEndpoint) { mux.HandleFunc(route, handle(s.agent(f))) }
	mux.HandleFunc("POST "+api+"/session", handle(s.login))
	admin("GET "+api+"/session", func(w http.ResponseWriter, _ *http.Request) error {
		reply(w, 200, map[string]string{"user": "admin"})
		return nil
	})
	admin("DELETE "+api+"/session", s.logout)
	admin("GET "+api+"/apps", s.listApps)
	admin("GET "+api+"/apps/{id}", s.app)
	admin("POST "+api+"/apps/validate", s.validateApp)
	admin("GET "+api+"/marketplaces", s.listMarketplaces)
	admin("POST "+api+"/marketplaces", s.addMarketplace)
	admin("POST "+api+"/marketplaces/{id}/sync", s.syncMarketplace)
	admin("DELETE "+api+"/marketplaces/{id}", s.removeMarketplace)
	admin("GET "+api+"/hosts", s.listHosts)
	admin("GET "+api+"/hosts/{id}", s.getHost)
	admin("GET "+api+"/hosts/{id}/stats", s.hostStats)
	admin("GET "+api+"/hosts/{id}/instances", s.hostInstances)
	admin("GET "+api+"/hosts/{id}/retained-data", s.hostRetainedData)
	admin("PATCH "+api+"/hosts/{id}", s.modifyHost)
	admin("POST "+api+"/hosts/enrollment-tokens", s.createToken)
	admin("GET "+api+"/instances", s.listInstances)
	admin("POST "+api+"/instances", s.install)
	admin("GET "+api+"/instances/{id}", s.getInstance)
	admin("GET "+api+"/instances/{id}/stats", s.stats)
	admin("GET "+api+"/instances/{id}/logs", s.logs)
	admin("GET "+api+"/instances/{id}/terminal", s.getTerminalTargets)
	mux.HandleFunc("POST "+api+"/instances/{id}/terminal", handle(s.createTerminal))
	mux.HandleFunc("GET "+api+"/instances/{id}/terminal/{session}/stream", handle(s.browserTerminal))
	admin("POST "+api+"/instances/{id}/actions", s.action)
	admin("PATCH "+api+"/instances/{id}/config", s.configure)
	admin("DELETE "+api+"/instances/{id}", s.uninstall)
	admin("GET "+api+"/operations", s.listOperations)
	admin("GET "+api+"/operations/{id}", s.getOperation)
	admin("GET "+api+"/operations/{id}/events", s.operationEvents)
	admin("GET "+api+"/system/status", s.systemStatus)
	admin("GET "+api+"/system/resources", s.systemResources)
	mux.HandleFunc("POST "+api+"/agent/enroll", handle(s.enroll))
	agent("POST "+api+"/agent/heartbeat", s.heartbeat)
	agent("GET "+api+"/agent/operations/next", s.next)
	agent("GET "+api+"/agent/terminal/next", s.nextTerminal)
	agent("GET "+api+"/agent/terminal/{session}/stream", s.agentTerminal)
	agent("POST "+api+"/agent/operations/{id}/events", s.recordEvent)
	agent("POST "+api+"/agent/operations/{id}/complete", s.complete)
	mux.HandleFunc("GET /", handle(s.web))
	s.mux = mux
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Cache-Control", "no-store")
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) web(w http.ResponseWriter, r *http.Request) error {
	if strings.HasPrefix(r.URL.Path, "/api/") || s.webDir == "" {
		return issue(404, "NOT_FOUND", "The requested page was not found.")
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; img-src 'self' data:; style-src 'self' 'unsafe-inline'")
	if strings.HasPrefix(r.URL.Path, "/assets/") || filepath.Ext(r.URL.Path) != "" {
		http.FileServer(http.Dir(s.webDir)).ServeHTTP(w, r)
		return nil
	}
	file, err := os.Open(filepath.Join(s.webDir, "index.html"))
	if errors.Is(err, fs.ErrNotExist) {
		return issue(404, "NOT_FOUND", "The requested page was not found.")
	}
	if err != nil {
		return err
	}
	defer file.Close()
	shell, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	// The shell names the content-hashed assets of its build. Without an explicit
	// rule, browsers may reuse a cached shell for days after an upgrade. Only its
	// content identifies it: a different build can have an older modification time.
	sum := sha256.Sum256(shell)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(shell))
	return nil
}

func (s *Server) checkPassword(raw string) bool {
	sum := sha256.Sum256([]byte(raw))
	return subtle.ConstantTimeCompare(sum[:], s.password[:]) == 1
}

const sessionCookie = "__Host-duckyard"

type adminSession struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type sessionContextKey struct{}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin != "" {
		return origin == "https://"+r.Host
	}
	return r.Header.Get("Sec-Fetch-Site") != "cross-site" && r.Header.Get("Sec-Fetch-Site") != "same-site"
}

func (s *Server) admin(f endpoint) endpoint {
	return func(w http.ResponseWriter, r *http.Request) error {
		if r.Method != "GET" && r.Method != "HEAD" && !sameOrigin(r) {
			return issue(403, "CROSS_ORIGIN", "Open Duckyard directly to make changes.")
		}
		if user, password, ok := r.BasicAuth(); ok && user == "admin" && s.checkPassword(password) {
			return f(w, r)
		}
		if login := s.cookieLogin(r); login != nil {
			ctx := context.WithValue(r.Context(), sessionContextKey{}, login)
			return f(w, r.WithContext(ctx))
		}
		return issue(401, "AUTH_REQUIRED", "Sign in as the administrator.")
	}
}

func (s *Server) cookieLogin(r *http.Request) context.Context {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	session, ok := s.sessions[fingerprint([]byte(cookie.Value))]
	s.mu.Unlock()
	if !ok || session.ctx.Err() != nil {
		return nil
	}
	return session.ctx
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	if !sameOrigin(r) {
		return issue(403, "CROSS_ORIGIN", "Open Duckyard directly to sign in.")
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := readJSON(w, r, &body, 16384); err != nil {
		return err
	}
	if !s.checkPassword(body.Password) {
		return issue(401, "INVALID_PASSWORD", "The administrator password is incorrect.")
	}
	token := randomID("")
	expires := time.Now().Add(12 * time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), expires)
	s.mu.Lock()
	for key, session := range s.sessions {
		if session.ctx.Err() != nil {
			delete(s.sessions, key)
		}
	}
	s.sessions[fingerprint([]byte(token))] = adminSession{ctx: ctx, cancel: cancel}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: expires})
	reply(w, 200, map[string]string{"user": "admin"})
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) error {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		key := fingerprint([]byte(cookie.Value))
		if session, ok := s.sessions[key]; ok {
			session.cancel()
			delete(s.sessions, key)
		}
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	w.WriteHeader(204)
	return nil
}

func (s *Server) validateApp(w http.ResponseWriter, r *http.Request) error {
	// A byte in either YAML document may take six bytes to encode in JSON.
	const requestLimit = 2*6*apppackage.MaxPackageFileBytes + 1024
	var body struct {
		AppYAML     string `json:"appYaml"`
		ComposeYAML string `json:"composeYaml"`
	}
	if err := readJSON(w, r, &body, requestLimit); err != nil {
		return err
	}
	p, err := apppackage.Parse([]byte(body.AppYAML), []byte(body.ComposeYAML))
	if err != nil {
		return issue(422, "INVALID_PACKAGE", err.Error())
	}
	reply(w, 200, map[string]any{"valid": true, "manifest": p.Manifest})
	return nil
}
