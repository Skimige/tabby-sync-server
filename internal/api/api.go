// Package api implements the subset of the tabby-web REST API that the Tabby desktop client
// uses for config sync (tabby-settings/src/services/configSync.service.ts).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Skimige/tabby-sync-server/internal/store"
)

type Server struct {
	Store       *store.Store
	Log         *slog.Logger
	MaxBodySize int64
	// ValidateYAML rejects uploads whose content is not a YAML mapping; the Tabby client
	// would fail to parse such content on every later sync.
	ValidateYAML bool
	// TrustProxy trusts forwarding headers (CF-Connecting-IP, X-Real-IP, X-Forwarded-For)
	// from any peer for request logging. Loopback peers are always trusted.
	TrustProxy bool
}

type ctxKey struct{}

func userFrom(r *http.Request) *store.User { return r.Context().Value(ctxKey{}).(*store.User) }

// Handler returns the HTTP handler. Paths are accepted with or without a trailing slash.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.health)
	mux.HandleFunc("GET /api/health", s.health)

	mux.Handle("GET /api/1/user", s.auth(s.getUser))
	mux.Handle("PATCH /api/1/user", s.auth(s.patchUser))
	mux.Handle("PUT /api/1/user", s.auth(s.patchUser))

	mux.Handle("GET /api/1/configs", s.auth(s.listConfigs))
	mux.Handle("POST /api/1/configs", s.auth(s.createConfig))
	mux.Handle("GET /api/1/configs/{id}", s.auth(s.getConfig))
	mux.Handle("PATCH /api/1/configs/{id}", s.auth(s.patchConfig))
	mux.Handle("PUT /api/1/configs/{id}", s.auth(s.patchConfig))
	mux.Handle("DELETE /api/1/configs/{id}", s.auth(s.deleteConfig))

	return s.logRequests(stripTrailingSlash(mux))
}

func stripTrailingSlash(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Path; len(p) > 1 && strings.HasSuffix(p, "/") {
			r2 := r.Clone(r.Context())
			r2.URL.Path = strings.TrimRight(p, "/")
			r2.URL.RawPath = ""
			r = r2
		}
		next.ServeHTTP(w, r)
	})
}

// ---- middleware ----

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		var user string
		r = r.WithContext(context.WithValue(r.Context(), logUserKey{}, &user))
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/health" || r.URL.Path == "/api/health" {
			return
		}
		s.Log.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"user", user, "remote", s.clientIP(r), "duration", time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	peer, err := netip.ParseAddr(host)
	if err == nil {
		peer = peer.Unmap()
	}
	if s.TrustProxy || (err == nil && peer.IsLoopback()) {
		for _, hdr := range []string{"CF-Connecting-IP", "X-Real-IP"} {
			if ip, ok := parseHeaderIP(r.Header.Get(hdr)); ok {
				return ip
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if first, _, _ := strings.Cut(xff, ","); first != "" {
				if ip, ok := parseHeaderIP(first); ok {
					return ip
				}
			}
		}
	}
	if err == nil {
		return peer.String()
	}
	return r.RemoteAddr
}

func parseHeaderIP(v string) (string, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	addr, err := netip.ParseAddr(v)
	if err != nil {
		return "", false
	}
	return addr.Unmap().String(), true
}

type logUserKey struct{}

func (s *Server) auth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "bearer "
		hdr := r.Header.Get("Authorization")
		if len(hdr) <= len(prefix) || !strings.EqualFold(hdr[:len(prefix)], prefix) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tabby-sync"`)
			writeError(w, http.StatusUnauthorized, "Authentication credentials were not provided.")
			return
		}
		u, err := s.Store.UserByToken(r.Context(), strings.TrimSpace(hdr[len(prefix):]))
		if errors.Is(err, store.ErrNotFound) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tabby-sync"`)
			writeError(w, http.StatusUnauthorized, "Invalid token.")
			return
		}
		if err != nil {
			s.internal(w, err)
			return
		}
		if p, ok := r.Context().Value(logUserKey{}).(*string); ok {
			*p = u.Username
		}
		if r.Body != nil && s.MaxBodySize > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodySize)
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	})
}

// ---- JSON shapes (match tabby-web serializers) ----

type configJSON struct {
	ID                  int64   `json:"id"`
	User                int64   `json:"user"`
	Name                string  `json:"name"`
	Content             string  `json:"content"`
	LastUsedWithVersion *string `json:"last_used_with_version"`
	CreatedAt           string  `json:"created_at"`
	ModifiedAt          string  `json:"modified_at"`
}

func ts(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func toJSON(c *store.Config) configJSON {
	return configJSON{
		ID: c.ID, User: c.UserID, Name: c.Name, Content: c.Content,
		LastUsedWithVersion: c.LastUsedWithVersion,
		CreatedAt:           ts(c.CreatedAt), ModifiedAt: ts(c.ModifiedAt),
	}
}

type userJSON struct {
	ID                           int64   `json:"id"`
	Username                     string  `json:"username"`
	ActiveConfig                 *int64  `json:"active_config"`
	CustomConnectionGateway      *string `json:"custom_connection_gateway"`
	CustomConnectionGatewayToken *string `json:"custom_connection_gateway_token"`
	IsPro                        bool    `json:"is_pro"`
	IsSponsor                    bool    `json:"is_sponsor"`
	GithubUsername               *string `json:"github_username"`
}

func userJSONOf(u *store.User) userJSON {
	return userJSON{ID: u.ID, Username: u.Username, ActiveConfig: u.ActiveConfig, IsPro: true}
}

// ---- handlers ----

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte("ok"))
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, userJSONOf(userFrom(r)))
}

// patchUser only supports changing active_config; other tabby-web fields are accepted and ignored.
func (s *Server) patchUser(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r)
	var body map[string]json.RawMessage
	if !s.decode(w, r, &body) {
		return
	}
	if raw, ok := body["active_config"]; ok {
		var id *int64
		if err := json.Unmarshal(raw, &id); err != nil {
			writeFieldError(w, "active_config", "Incorrect type. Expected pk value.")
			return
		}
		err := s.Store.SetActiveConfig(r.Context(), u.ID, id)
		if errors.Is(err, store.ErrNotFound) {
			writeFieldError(w, "active_config", "Invalid pk - object does not exist.")
			return
		}
		if err != nil {
			s.internal(w, err)
			return
		}
	}
	nu, err := s.Store.UserByName(r.Context(), u.Username)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, userJSONOf(nu))
}

func (s *Server) listConfigs(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Store.ListConfigs(r.Context(), userFrom(r).ID)
	if err != nil {
		s.internal(w, err)
		return
	}
	out := make([]configJSON, 0, len(cs))
	for i := range cs {
		out = append(out, toJSON(&cs[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

type configBody struct {
	Name                *string         `json:"name"`
	Content             *string         `json:"content"`
	LastUsedWithVersion json.RawMessage `json:"last_used_with_version"`
}

func (s *Server) parseConfigBody(w http.ResponseWriter, r *http.Request) (*store.ConfigPatch, bool) {
	var b configBody
	if !s.decode(w, r, &b) {
		return nil, false
	}
	p := &store.ConfigPatch{Name: b.Name, Content: b.Content}
	if b.Name != nil && len(*b.Name) > 255 {
		writeFieldError(w, "name", "Ensure this field has no more than 255 characters.")
		return nil, false
	}
	if b.LastUsedWithVersion != nil {
		var v *string
		if err := json.Unmarshal(b.LastUsedWithVersion, &v); err != nil {
			writeFieldError(w, "last_used_with_version", "Not a valid string.")
			return nil, false
		}
		if v != nil && len(*v) > 32 {
			writeFieldError(w, "last_used_with_version", "Ensure this field has no more than 32 characters.")
			return nil, false
		}
		p.LastUsedWithVersion = &v
	}
	if b.Content != nil && s.ValidateYAML {
		if err := validateYAML(*b.Content); err != nil {
			writeFieldError(w, "content", err.Error())
			return nil, false
		}
	}
	return p, true
}

func validateYAML(content string) error {
	var v any
	if err := yaml.Unmarshal([]byte(content), &v); err != nil {
		return fmt.Errorf("content is not valid YAML: %v", err)
	}
	switch v.(type) {
	case map[string]any, map[any]any:
		return nil
	}
	return errors.New("content must be a YAML mapping")
}

func (s *Server) createConfig(w http.ResponseWriter, r *http.Request) {
	p, ok := s.parseConfigBody(w, r)
	if !ok {
		return
	}
	var name, content string
	var luv *string
	if p.Name != nil {
		name = *p.Name
	}
	if p.Content != nil {
		content = *p.Content
	}
	if p.LastUsedWithVersion != nil {
		luv = *p.LastUsedWithVersion
	}
	c, err := s.Store.CreateConfig(r.Context(), userFrom(r).ID, name, content, luv)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toJSON(c))
}

func (s *Server) configID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "Not found.")
		return 0, false
	}
	return id, true
}

func (s *Server) getConfig(w http.ResponseWriter, r *http.Request) {
	id, ok := s.configID(w, r)
	if !ok {
		return
	}
	c, err := s.Store.GetConfig(r.Context(), userFrom(r).ID, id)
	if s.storeErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, toJSON(c))
}

func (s *Server) patchConfig(w http.ResponseWriter, r *http.Request) {
	id, ok := s.configID(w, r)
	if !ok {
		return
	}
	p, ok := s.parseConfigBody(w, r)
	if !ok {
		return
	}
	c, err := s.Store.UpdateConfig(r.Context(), userFrom(r).ID, id, *p)
	if s.storeErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, toJSON(c))
}

func (s *Server) deleteConfig(w http.ResponseWriter, r *http.Request) {
	id, ok := s.configID(w, r)
	if !ok {
		return
	}
	if s.storeErr(w, s.Store.DeleteConfig(r.Context(), userFrom(r).ID, id)) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ----

func (s *Server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "Request body too large.")
			return false
		}
		writeError(w, http.StatusBadRequest, "JSON parse error - "+err.Error())
		return false
	}
	return true
}

func (s *Server) storeErr(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "Not found.")
	} else {
		s.internal(w, err)
	}
	return true
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.Log.Error("internal error", "err", err)
	writeError(w, http.StatusInternalServerError, "Internal server error.")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func writeFieldError(w http.ResponseWriter, field, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string][]string{field: {msg}})
}
