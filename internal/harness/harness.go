// Package harness runs owner-configured agent harnesses (OpenClaw, Hermes,
// Rakazo, MausBot, custom bots...) for `agent.run` jobs.
//
// Security model: harnesses are defined ONLY in the owner's local policy file.
// A job from the cloud can name a harness and pass task text; it can never
// supply a command, arguments, environment or URL. The task text is passed as
// a single argv element (or on stdin), never through a shell.
package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Spec is one harness in the policy file:
//
//	"harnesses": {
//	  "openclaw": {"command": ["openclaw", "agent", "exec", "{input}", "--json"], "timeout_seconds": 900},
//	  "hermes":   {"command": ["hermes", "--query", "{input}"]},
//	  "mybot":    {"command": ["python3", "/opt/bot/run.py"], "stdin": true, "dir": "/opt/bot"},
//	  "rakazo":   {"url": "http://127.0.0.1:7300/run"}
//	}
type Spec struct {
	Command        []string          `json:"command,omitempty"`
	Stdin          bool              `json:"stdin,omitempty"` // pass the task on stdin instead of {input}
	Dir            string            `json:"dir,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	URL            string            `json:"url,omitempty"` // loopback HTTP endpoint: POST {"input","job_id"}
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	// Output "json": stdout/response must be JSON and is returned as structured output.
	Output string `json:"output,omitempty"`
}

const (
	DefaultTimeout = 10 * time.Minute
	MaxTimeout     = time.Hour
	maxOutput      = 1 << 20
	maxStderr      = 4 << 10
	placeholder    = "{input}"
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Validate checks a harness definition (called when the policy file loads).
func (s Spec) Validate(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("harness %q: name must match %s", name, nameRE)
	}
	if (len(s.Command) == 0) == (s.URL == "") {
		return fmt.Errorf("harness %q: set exactly one of command or url", name)
	}
	if s.TimeoutSeconds < 0 || time.Duration(s.TimeoutSeconds)*time.Second > MaxTimeout {
		return fmt.Errorf("harness %q: timeout_seconds must be 0-%d", name, int(MaxTimeout.Seconds()))
	}
	if s.Output != "" && s.Output != "text" && s.Output != "json" {
		return fmt.Errorf("harness %q: output must be text or json", name)
	}
	if len(s.Command) > 0 {
		n := 0
		for _, a := range s.Command {
			if strings.Contains(a, placeholder) && a != placeholder {
				return fmt.Errorf("harness %q: %s must be a whole argument, not part of one", name, placeholder)
			}
			if a == placeholder {
				n++
			}
		}
		if s.Stdin && n > 0 {
			return fmt.Errorf("harness %q: use either stdin or %s, not both", name, placeholder)
		}
		if !s.Stdin && n != 1 {
			return fmt.Errorf("harness %q: command needs exactly one %s argument (or \"stdin\": true)", name, placeholder)
		}
	}
	if s.URL != "" {
		u, err := url.Parse(s.URL)
		if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost" && u.Hostname() != "::1") {
			return fmt.Errorf("harness %q: url must be http://127.0.0.1:<port>/... (loopback only)", name)
		}
	}
	return nil
}

func (s Spec) timeout() time.Duration {
	if s.TimeoutSeconds > 0 {
		return time.Duration(s.TimeoutSeconds) * time.Second
	}
	return DefaultTimeout
}

// Timeout is the deadline the relay should allow for this harness.
func (s Spec) Timeout() time.Duration { return s.timeout() }

// Result is returned to the cloud as the job result.
type Result struct {
	Harness    string          `json:"harness"`
	Output     json.RawMessage `json:"output"` // JSON string, or JSON value when output="json"
	ExitCode   int             `json:"exit_code"`
	DurationMS int64           `json:"duration_ms"`
}

// Error carries a stable code for the relay.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Run executes the harness with the task text and returns its result.
func Run(ctx context.Context, name string, s Spec, input, jobID string) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	t0 := time.Now()
	var out []byte
	code := 0
	var err error
	if s.URL != "" {
		out, err = runHTTP(ctx, s, input, jobID)
	} else {
		out, code, err = runCommand(ctx, s, input, jobID)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &Error{Code: "timeout", Message: fmt.Sprintf("harness %s exceeded %s", name, s.timeout())}
		}
		return nil, err
	}
	var output json.RawMessage
	if s.Output == "json" {
		trimmed := bytes.TrimSpace(out)
		if !json.Valid(trimmed) {
			return nil, &Error{Code: "harness_bad_output", Message: "harness output is not valid JSON"}
		}
		output = trimmed
	} else {
		output, _ = json.Marshal(string(out))
	}
	return &Result{Harness: name, Output: output, ExitCode: code, DurationMS: time.Since(t0).Milliseconds()}, nil
}

func runCommand(ctx context.Context, s Spec, input, jobID string) ([]byte, int, error) {
	args := make([]string, len(s.Command))
	copy(args, s.Command)
	for i, a := range args {
		if a == placeholder {
			args[i] = input // one argv element, never shell-parsed
		}
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = s.Dir
	// Minimal environment: don't leak the agent's own credentials to the harness.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "NODOVI_JOB_ID=" + jobID}
	for _, k := range []string{"LANG", "TMPDIR", "USER", "SYSTEMROOT", "APPDATA", "LOCALAPPDATA", "USERPROFILE"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	for k, v := range s.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if s.Stdin {
		cmd.Stdin = strings.NewReader(input)
	}
	configureProcess(cmd) // kill the whole process group on cancel
	var stdout limitedBuffer
	stdout.max = maxOutput
	var stderr tailBuffer
	stderr.max = maxStderr
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	if stdout.overflow {
		return nil, -1, &Error{Code: "result_too_large", Message: "harness output exceeded 1 MiB"}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = "no error output"
		}
		return nil, exitErr.ExitCode(), &Error{Code: "harness_failed", Message: fmt.Sprintf("exit code %d: %s", exitErr.ExitCode(), msg)}
	}
	if err != nil {
		return nil, -1, &Error{Code: "harness_unavailable", Message: err.Error()}
	}
	return stdout.Bytes(), 0, nil
}

func runHTTP(ctx context.Context, s Spec, input, jobID string) ([]byte, error) {
	body, _ := json.Marshal(map[string]string{"input": input, "job_id": jobID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := &http.Client{
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Code: "harness_unavailable", Message: "harness endpoint not reachable"}
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, maxOutput+1))
	if len(out) > maxOutput {
		return nil, &Error{Code: "result_too_large", Message: "harness output exceeded 1 MiB"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Code: "harness_failed", Message: fmt.Sprintf("harness returned HTTP %d", resp.StatusCode)}
	}
	return out, nil
}

// limitedBuffer caps captured output. It deliberately does not embed
// bytes.Buffer: io.Copy would use the embedded ReadFrom and skip the cap.
type limitedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.overflow || b.buf.Len()+len(p) > b.max {
		b.overflow = true
		return len(p), nil // keep draining so the child doesn't block
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }

type tailBuffer struct {
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }
