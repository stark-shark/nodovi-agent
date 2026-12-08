//go:build !windows

package harness

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func str(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("output not a JSON string: %s", raw)
	}
	return s
}

func TestValidate(t *testing.T) {
	good := map[string]Spec{
		"echo":  {Command: []string{"echo", "{input}"}},
		"stdin": {Command: []string{"cat"}, Stdin: true},
		"http":  {URL: "http://127.0.0.1:7300/run"},
	}
	for n, s := range good {
		if err := s.Validate(n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	bad := map[string]Spec{
		"Bad Name": {Command: []string{"echo", "{input}"}},
		"none":     {},
		"both":     {Command: []string{"echo", "{input}"}, URL: "http://127.0.0.1:1/"},
		"embedded": {Command: []string{"sh", "-c", "echo {input}"}}, // would allow shell injection
		"twice":    {Command: []string{"echo", "{input}", "{input}"}},
		"missing":  {Command: []string{"echo", "hi"}},
		"stdinarg": {Command: []string{"cat", "{input}"}, Stdin: true},
		"remote":   {URL: "http://192.168.1.5:7300/run"},
		"https":    {URL: "https://example.com/run"},
		"slow":     {Command: []string{"echo", "{input}"}, TimeoutSeconds: 7200},
		"output":   {Command: []string{"echo", "{input}"}, Output: "xml"},
	}
	for n, s := range bad {
		if err := s.Validate(n); err == nil {
			t.Errorf("%s: expected rejection", n)
		}
	}
}

func TestInputIsOneArgumentNeverShell(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pwned")
	input := `hello; touch ` + marker + ` $(touch ` + marker + `) "quoted"`
	s := Spec{Command: []string{"printf", "%s", "{input}"}}
	res, err := Run(context.Background(), "echo", s, input, "job_1")
	if err != nil {
		t.Fatal(err)
	}
	if got := str(t, res.Output); got != input {
		t.Fatalf("output %q, want literal input", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("input was interpreted by a shell")
	}
}

func TestStdinAndMinimalEnv(t *testing.T) {
	t.Setenv("NODOVI_NODE_TOKEN", "ndvn_secret_should_not_leak")
	s := Spec{Command: []string{"sh", "-c", `cat; echo; echo "job=$NODOVI_JOB_ID token=$NODOVI_NODE_TOKEN extra=$EXTRA"`}, Stdin: true, Env: map[string]string{"EXTRA": "x"}}
	res, err := Run(context.Background(), "stdin", s, "task text", "job_42")
	if err != nil {
		t.Fatal(err)
	}
	got := str(t, res.Output)
	if !strings.Contains(got, "task text") || !strings.Contains(got, "job=job_42") || !strings.Contains(got, "extra=x") {
		t.Fatalf("output %q", got)
	}
	if strings.Contains(got, "ndvn_secret") {
		t.Fatal("agent credential leaked into harness environment")
	}
}

func TestFailureCarriesExitCodeAndStderr(t *testing.T) {
	s := Spec{Command: []string{"sh", "-c", "echo boom >&2; exit 3", "sh", "{input}"}}
	_, err := Run(context.Background(), "fail", s, "x", "j")
	var he *Error
	if !errors.As(err, &he) || he.Code != "harness_failed" || !strings.Contains(he.Message, "exit code 3") || !strings.Contains(he.Message, "boom") {
		t.Fatalf("got %v", err)
	}
	_, err = Run(context.Background(), "missing", Spec{Command: []string{"/nonexistent/bot", "{input}"}}, "x", "j")
	if !errors.As(err, &he) || he.Code != "harness_unavailable" {
		t.Fatalf("missing binary: %v", err)
	}
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	// The harness starts a grandchild that would outlive a naive kill.
	s := Spec{Command: []string{"sh", "-c", `sleep 30 & echo $! > "$1"; wait`, "sh", "{input}"}, TimeoutSeconds: 1}
	t0 := time.Now()
	_, err := Run(context.Background(), "slow", s, pidFile, "j")
	var he *Error
	if !errors.As(err, &he) || he.Code != "timeout" {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(t0); d > 8*time.Second {
		t.Fatalf("took %v", d)
	}
	time.Sleep(200 * time.Millisecond)
	b, _ := os.ReadFile(pidFile)
	if pid := strings.TrimSpace(string(b)); pid != "" {
		if _, err := os.Stat("/proc/" + pid); err == nil {
			if st, _ := os.ReadFile("/proc/" + pid + "/stat"); !strings.Contains(string(st), ") Z ") {
				t.Fatalf("grandchild %s still running", pid)
			}
		}
	}
}

func TestCancelStopsHarness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	t0 := time.Now()
	_, err := Run(ctx, "slow", Spec{Command: []string{"sleep", "{input}"}}, "30", "j")
	if err == nil || time.Since(t0) > 6*time.Second {
		t.Fatalf("not cancelled: %v after %v", err, time.Since(t0))
	}
}

func TestOutputLimitsAndJSON(t *testing.T) {
	_, err := Run(context.Background(), "big", Spec{Command: []string{"head", "-c", "2000000", "{input}"}}, "/dev/zero", "j")
	var he *Error
	if !errors.As(err, &he) || he.Code != "result_too_large" {
		t.Fatalf("got %v", err)
	}
	res, err := Run(context.Background(), "js", Spec{Command: []string{"printf", "%s", "{input}"}, Output: "json"}, `{"answer": 42}`, "j")
	if err != nil || string(res.Output) != `{"answer": 42}` {
		t.Fatalf("json output: %v %s", err, res.Output)
	}
	_, err = Run(context.Background(), "js", Spec{Command: []string{"printf", "%s", "{input}"}, Output: "json"}, `not json`, "j")
	if !errors.As(err, &he) || he.Code != "harness_bad_output" {
		t.Fatalf("got %v", err)
	}
}

func TestHTTPHarness(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &in)
		if in["input"] == "fail" {
			w.WriteHeader(500)
			return
		}
		io.WriteString(w, "bot says: "+in["input"]+" ("+in["job_id"]+")")
	}))
	defer srv.Close()
	s := Spec{URL: srv.URL + "/run"}
	if err := s.Validate("bot"); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), "bot", s, "hi", "job_7")
	if err != nil || str(t, res.Output) != "bot says: hi (job_7)" {
		t.Fatalf("%v %s", err, res.Output)
	}
	_, err = Run(context.Background(), "bot", s, "fail", "j")
	var he *Error
	if !errors.As(err, &he) || he.Code != "harness_failed" {
		t.Fatalf("got %v", err)
	}
}
