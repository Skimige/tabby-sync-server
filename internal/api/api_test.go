package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/Skimige/tabby-sync-server/internal/store"
)

// sampleConfig resembles what js-yaml dumps for a real Tabby config.yaml.
const sampleConfig = `version: 7
profiles:
  - type: ssh
    name: 'prod: web-01'
    id: ssh:custom:prod-web-01:3c1f2a
    options:
      host: 10.0.0.5
      user: root
      algorithms:
        hmac:
          - hmac-sha2-256
    group: 9b0b9d1e
    icon: fas fa-server
  - type: local
    name: PowerShell
    options:
      command: C:\Program Files\PowerShell\7\pwsh.exe
      args: []
      env: {}
groups:
  - id: 9b0b9d1e
    name: Production
hotkeys:
  new-tab:
    - Ctrl-Shift-T
appearance:
  font: Cascadia Code
  fontSize: 14
terminal:
  wordSeparator: ' ()[]{}''"'
  colorScheme:
    name: Tabby Default
    foreground: '#cacaca'
encrypted: false
`

type env struct {
	t     *testing.T
	srv   *httptest.Server
	st    *store.Store
	token string
}

func setup(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	_, token, err := st.CreateUser(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), MaxBodySize: 1 << 20, ValidateYAML: true}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, st: st, token: token}
}

// do mirrors ConfigSyncService.request in the Tabby client.
func (e *env) do(method, path, token string, body any) (int, []byte) {
	e.t.Helper()
	var rd io.Reader
	req, _ := http.NewRequest(method, e.srv.URL+path, nil)
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
		req, _ = http.NewRequest(method, e.srv.URL+path, rd)
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

type cfg struct {
	ID                  int64   `json:"id"`
	Name                string  `json:"name"`
	Content             string  `json:"content"`
	LastUsedWithVersion *string `json:"last_used_with_version"`
	CreatedAt           string  `json:"created_at"`
	ModifiedAt          string  `json:"modified_at"`
}

func mustJSON[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("bad json %q: %v", b, err)
	}
	return v
}

func TestTabbyClientFlow(t *testing.T) {
	e := setup(t)

	// testConnection()
	code, body := e.do("GET", "/api/1/user", e.token, nil)
	if code != 200 {
		t.Fatalf("user: %d %s", code, body)
	}
	if u := mustJSON[map[string]any](t, body); u["username"] != "alice" || u["config_sync_token"] != nil {
		t.Fatalf("unexpected user payload %v", u)
	}

	// loadConfigs() on an empty account must return [] (not null).
	code, body = e.do("GET", "/api/1/configs", e.token, nil)
	if code != 200 || string(bytes.TrimSpace(body)) != "[]" {
		t.Fatalf("list empty: %d %s", code, body)
	}

	// uploadAsNew(): createNewConfig(name) then upload() which first GETs and yaml.load()s the content.
	code, body = e.do("POST", "/api/1/configs", e.token, map[string]any{"name": "New config on win32"})
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	c := mustJSON[cfg](t, body)
	if c.Content != "{}" || c.Name != "New config on win32" {
		t.Fatalf("new config should default to {}: %+v", c)
	}
	created, _ := time.Parse(time.RFC3339Nano, c.ModifiedAt)

	path := "/api/1/configs/" + jsonNum(c.ID)
	time.Sleep(5 * time.Millisecond)
	code, body = e.do("PATCH", path, e.token, map[string]any{"content": sampleConfig, "last_used_with_version": "1.0.230"})
	if code != 200 {
		t.Fatalf("patch: %d %s", code, body)
	}
	up := mustJSON[cfg](t, body)
	mod, err := time.Parse(time.RFC3339Nano, up.ModifiedAt)
	if err != nil || !mod.After(created) {
		t.Fatalf("modified_at must advance: %v -> %v (%v)", created, up.ModifiedAt, err)
	}
	if up.LastUsedWithVersion == nil || *up.LastUsedWithVersion != "1.0.230" {
		t.Fatalf("version not stored: %+v", up)
	}

	// autoSync() on another device: GET and compare modified_at.
	code, body = e.do("GET", path, e.token, nil)
	if got := mustJSON[cfg](t, body); code != 200 || got.Content != sampleConfig || got.ModifiedAt != up.ModifiedAt {
		t.Fatalf("get: %d %+v", code, got)
	}

	// Re-uploading identical content must not bump modified_at (avoids pointless downloads elsewhere).
	_, body = e.do("PATCH", path, e.token, map[string]any{"content": sampleConfig, "last_used_with_version": "1.0.230"})
	if again := mustJSON[cfg](t, body); again.ModifiedAt != up.ModifiedAt {
		t.Fatalf("no-op upload bumped modified_at: %s -> %s", up.ModifiedAt, again.ModifiedAt)
	}

	// Trailing slash (DRF style) is accepted too.
	if code, _ = e.do("GET", path+"/", e.token, nil); code != 200 {
		t.Fatalf("trailing slash: %d", code)
	}

	// delete() returns an empty 204, which the client handles specially.
	code, body = e.do("DELETE", path, e.token, nil)
	if code != 204 || len(body) != 0 {
		t.Fatalf("delete: %d %q", code, body)
	}
	if code, _ = e.do("GET", path, e.token, nil); code != 404 {
		t.Fatalf("deleted config still readable: %d", code)
	}
}

func TestAuthAndIsolation(t *testing.T) {
	e := setup(t)
	_, bobToken, err := e.st.CreateUser(t.Context(), "bob")
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{"", "wrong"} {
		if code, _ := e.do("GET", "/api/1/configs", tok, nil); code != 401 {
			t.Fatalf("token %q: want 401, got %d", tok, code)
		}
	}
	_, body := e.do("POST", "/api/1/configs", e.token, map[string]any{"name": "a"})
	path := "/api/1/configs/" + jsonNum(mustJSON[cfg](t, body).ID)
	for _, m := range []string{"GET", "PATCH", "DELETE"} {
		var b any
		if m == "PATCH" {
			b = map[string]any{"content": "x: 1"}
		}
		if code, _ := e.do(m, path, bobToken, b); code != 404 {
			t.Fatalf("bob %s alice's config: want 404, got %d", m, code)
		}
	}
	if _, body := e.do("GET", "/api/1/configs", bobToken, nil); string(bytes.TrimSpace(body)) != "[]" {
		t.Fatalf("bob sees alice's configs: %s", body)
	}
	// Rotated token: old one stops working.
	newTok, err := e.st.RotateToken(t.Context(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := e.do("GET", "/api/1/user", e.token, nil); code != 401 {
		t.Fatalf("old token still valid: %d", code)
	}
	if code, _ := e.do("GET", "/api/1/user", newTok, nil); code != 200 {
		t.Fatalf("new token rejected: %d", code)
	}
}

func TestValidationAndLimits(t *testing.T) {
	e := setup(t)
	_, body := e.do("POST", "/api/1/configs", e.token, map[string]any{})
	c := mustJSON[cfg](t, body)
	if c.Name == "" {
		t.Fatal("unnamed config should get a default name")
	}
	path := "/api/1/configs/" + jsonNum(c.ID)
	for _, bad := range []string{"- a\n- b\n", "just a string", "a: [unclosed"} {
		if code, _ := e.do("PATCH", path, e.token, map[string]any{"content": bad}); code != 400 {
			t.Fatalf("content %q: want 400, got %d", bad, code)
		}
	}
	big := "a: '" + string(bytes.Repeat([]byte("x"), 2<<20)) + "'"
	if code, _ := e.do("PATCH", path, e.token, map[string]any{"content": big}); code != 413 {
		t.Fatalf("oversized body: want 413, got %d", code)
	}
	if code, _ := e.do("GET", "/api/1/configs/abc", e.token, nil); code != 404 {
		t.Fatalf("non-numeric id: want 404, got %d", code)
	}
}

func TestHistoryAndRestore(t *testing.T) {
	e := setup(t)
	e.st.HistoryLimit = 3
	_, body := e.do("POST", "/api/1/configs", e.token, map[string]any{"name": "h"})
	c := mustJSON[cfg](t, body)
	path := "/api/1/configs/" + jsonNum(c.ID)
	for i := 1; i <= 5; i++ {
		e.do("PATCH", path, e.token, map[string]any{"content": "n: " + jsonNum(int64(i))})
	}
	vs, err := e.st.ListVersions(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 3 || vs[0].Content != "n: 4" || vs[2].Content != "n: 2" {
		t.Fatalf("history not pruned as expected: %+v", vs)
	}
	before := mustJSON[cfg](t, second(e.do("GET", path, e.token, nil)))
	if _, err := e.st.RestoreVersion(t.Context(), c.ID, vs[2].ID); err != nil {
		t.Fatal(err)
	}
	after := mustJSON[cfg](t, second(e.do("GET", path, e.token, nil)))
	if after.Content != "n: 2" || after.ModifiedAt <= before.ModifiedAt {
		t.Fatalf("restore: %+v (before %s)", after, before.ModifiedAt)
	}
	vs, _ = e.st.ListVersions(t.Context(), c.ID)
	if vs[0].Content != "n: 5" {
		t.Fatalf("restore should snapshot the replaced content, got %q", vs[0].Content)
	}
}

func TestActiveConfig(t *testing.T) {
	e := setup(t)
	_, body := e.do("POST", "/api/1/configs", e.token, map[string]any{"name": "a"})
	id := mustJSON[cfg](t, body).ID
	code, body := e.do("PATCH", "/api/1/user", e.token, map[string]any{"active_config": id})
	if u := mustJSON[map[string]any](t, body); code != 200 || u["active_config"] != float64(id) {
		t.Fatalf("set active: %d %s", code, body)
	}
	if code, _ := e.do("PATCH", "/api/1/user", e.token, map[string]any{"active_config": 9999}); code != 400 {
		t.Fatalf("foreign active_config: want 400, got %d", code)
	}
	e.do("DELETE", "/api/1/configs/"+jsonNum(id), e.token, nil)
	_, body = e.do("GET", "/api/1/user", e.token, nil)
	if u := mustJSON[map[string]any](t, body); u["active_config"] != nil {
		t.Fatalf("active_config not cleared on delete: %s", body)
	}
}

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }

func second(_ int, b []byte) []byte { return b }

func TestClientIP(t *testing.T) {
	tests := []struct {
		name       string
		trustProxy bool
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{
			name:       "direct public peer ignores spoofed headers",
			remoteAddr: "198.51.100.7:54321",
			headers: map[string]string{
				"CF-Connecting-IP": "203.0.113.10",
				"X-Real-IP":        "203.0.113.11",
				"X-Forwarded-For":  "203.0.113.12",
			},
			want: "198.51.100.7",
		},
		{
			name:       "loopback prefers CF-Connecting-IP",
			remoteAddr: "127.0.0.1:44950",
			headers: map[string]string{
				"CF-Connecting-IP": "203.0.113.10",
				"X-Real-IP":        "203.0.113.11",
				"X-Forwarded-For":  "203.0.113.12, 10.0.0.1",
			},
			want: "203.0.113.10",
		},
		{
			name:       "loopback uses X-Real-IP when CF header absent",
			remoteAddr: "[::1]:44950",
			headers: map[string]string{
				"X-Real-IP":       "2001:db8::42",
				"X-Forwarded-For": "203.0.113.12",
			},
			want: "2001:db8::42",
		},
		{
			name:       "loopback uses first X-Forwarded-For entry",
			remoteAddr: "127.0.0.1:44950",
			headers: map[string]string{
				"X-Forwarded-For": " 203.0.113.12 , 10.0.0.1 ",
			},
			want: "203.0.113.12",
		},
		{
			name:       "loopback falls back on invalid header value",
			remoteAddr: "127.0.0.1:44950",
			headers: map[string]string{
				"CF-Connecting-IP": "not-an-ip",
				"X-Forwarded-For":  "garbage, 203.0.113.12",
			},
			want: "127.0.0.1",
		},
		{
			name:       "trustProxy allows non-loopback proxy headers",
			trustProxy: true,
			remoteAddr: "10.0.0.2:44950",
			headers: map[string]string{
				"X-Forwarded-For": "203.0.113.99, 10.0.0.2",
			},
			want: "203.0.113.99",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{TrustProxy: tc.trustProxy}
			req := httptest.NewRequest(http.MethodGet, "/api/1/user", nil)
			req.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if got := s.clientIP(req); got != tc.want {
				t.Fatalf("clientIP() = %q, want %q", got, tc.want)
			}
		})
	}
}
