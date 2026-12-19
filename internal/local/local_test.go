package local

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/notice"
)

func setup(t *testing.T) (http.Handler, *manage.Manager) {
	t.Helper()
	d := t.TempDir()
	m := &manage.Manager{Path: filepath.Join(d, "machine.json"), ModelsDir: filepath.Join(d, "models")}
	return Handler(Options{Manager: m, Version: "test"}, "secret-token", 47821), m
}

func do(h http.Handler, method, path, host, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = host
	if token != "" {
		r.Header.Set("authorization", "Bearer "+token)
	}
	if body != "" {
		r.Header.Set("content-type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestTokenRequired(t *testing.T) {
	h, _ := setup(t)
	if w := do(h, "GET", "/api/status", "127.0.0.1:47821", "", ""); w.Code != 401 {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := do(h, "GET", "/api/status", "127.0.0.1:47821", "wrong", ""); w.Code != 401 {
		t.Fatalf("wrong token: %d", w.Code)
	}
	w := do(h, "GET", "/api/status", "127.0.0.1:47821", "secret-token", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"version":"test"`) {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
}

func TestForeignHostRejected(t *testing.T) {
	h, _ := setup(t)
	for _, host := range []string{"evil.example:47821", "127.0.0.1:1", "192.168.1.5:47821", ""} {
		if w := do(h, "GET", "/", host, "", ""); w.Code != 403 {
			t.Errorf("host %q: %d", host, w.Code)
		}
	}
	if w := do(h, "GET", "/", "localhost:47821", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Nodovi") {
		t.Fatalf("page: %d", w.Code)
	}
}

func TestSettingsAndPull(t *testing.T) {
	h, m := setup(t)
	if w := do(h, "PUT", "/api/settings", "127.0.0.1:47821", "secret-token", `{"ctx_size":8192,"parallel":2}`); w.Code != 200 {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
	if c := m.Config(); c.Llama.CtxSize != 8192 || c.Llama.Parallel != 2 {
		t.Fatalf("%+v", c.Llama)
	}
	if w := do(h, "PUT", "/api/settings", "127.0.0.1:47821", "secret-token", `{"host":"0.0.0.0"}`); w.Code != 400 {
		t.Fatalf("unknown field accepted: %d", w.Code)
	}
	if w := do(h, "POST", "/api/pull", "127.0.0.1:47821", "secret-token", `{"repo":"org/repo","file":"m.gguf"}`); w.Code != 200 {
		t.Fatalf("pull: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/api/pull", "127.0.0.1:47821", "secret-token", `{"repo":"org/repo","file":"../../etc/x.gguf"}`); w.Code != 400 {
		t.Fatalf("bad path accepted: %d", w.Code)
	}
	if len(m.Config().Pull) != 1 {
		t.Fatal("pull not saved")
	}
}

func TestHeaders(t *testing.T) {
	h, _ := setup(t)
	w := do(h, "GET", "/", "127.0.0.1:47821", "", "")
	if csp := w.Header().Get("content-security-policy"); !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("csp %q", csp)
	}
}

func TestStatusShowsDeprovisionNotice(t *testing.T) {
	d := t.TempDir()
	m := &manage.Manager{Path: filepath.Join(d, "machine.json"), ModelsDir: filepath.Join(d, "models")}
	np := filepath.Join(d, "deprovisioned.json")
	h := Handler(Options{Manager: m, Version: "test", NoticePath: np}, "secret-token", 47821)
	if w := do(h, "GET", "/api/status", "127.0.0.1:47821", "secret-token", ""); strings.Contains(w.Body.String(), "deprovisioned") {
		t.Fatalf("no notice expected: %s", w.Body)
	}
	if err := notice.Save(np, notice.Notice{Reason: notice.OrgSuspended, Message: "<b>relay text</b>", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w := do(h, "GET", "/api/status", "127.0.0.1:47821", "secret-token", "")
	if !strings.Contains(w.Body.String(), `"reason":"org_suspended"`) || strings.Contains(w.Body.String(), "relay text") {
		t.Fatalf("notice: %s", w.Body)
	}
}
