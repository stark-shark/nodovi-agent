package policy

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func at(day time.Weekday, h, m int) time.Time {
	// 2026-11-08 is a Sunday.
	return time.Date(2026, 11, 8+int(day), h, m, 0, 0, time.Local)
}

func TestServingQuietHours(t *testing.T) {
	v := &Veto{QuietHours: []QuietRange{
		{Days: []string{"mon", "tue", "wed", "thu", "fri"}, Start: "09:00", End: "17:00"},
		{Start: "23:00", End: "01:00"}, // every day, wraps midnight
	}}
	cases := []struct {
		t    time.Time
		want bool
	}{
		{at(time.Monday, 8, 59), true},
		{at(time.Monday, 9, 0), false},
		{at(time.Monday, 16, 59), false},
		{at(time.Monday, 17, 0), true},
		{at(time.Saturday, 12, 0), true},
		{at(time.Saturday, 23, 30), false},
		{at(time.Sunday, 0, 30), false},
		{at(time.Sunday, 1, 0), true},
	}
	for _, c := range cases {
		if got, _ := v.Serving(c.t); got != c.want {
			t.Errorf("%v: got %v", c.t.Format("Mon 15:04"), got)
		}
	}
	if ok, why := (&Veto{Paused: true}).Serving(time.Now()); ok || why == "" {
		t.Error("paused should not serve")
	}
}

func TestApply(t *testing.T) {
	v := &Veto{AllowedModels: []string{"a"}, MaxTokensCap: 100}
	if _, err := v.Apply(json.RawMessage(`{"model":"b"}`)); !errors.Is(err, ErrDenied) {
		t.Fatalf("model b: %v", err)
	}
	out, err := v.Apply(json.RawMessage(`{"model":"a","max_tokens":5000}`))
	if err != nil || !json.Valid(out) {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	if m["max_tokens"].(float64) != 100 {
		t.Fatalf("not clamped: %s", out)
	}
	out, _ = v.Apply(json.RawMessage(`{"model":"a"}`))
	json.Unmarshal(out, &m)
	if m["max_tokens"].(float64) != 100 {
		t.Fatalf("cap not applied when omitted: %s", out)
	}
	in := json.RawMessage(`{"model":"a","max_tokens":5}`)
	if out, _ := v.Apply(in); string(out) != string(in) {
		t.Fatalf("unchanged body rewritten: %s", out)
	}
	if _, err := (&Veto{}).Apply(json.RawMessage(`{"model":"anything"}`)); err != nil {
		t.Fatal("default veto must allow")
	}
}

func TestStoreReloadKeepsLastGood(t *testing.T) {
	p := filepath.Join(t.TempDir(), "policy.json")
	os.WriteFile(p, []byte(`{"paused":true}`), 0o600)
	s, err := NewStore(p, slog.Default())
	if err != nil || !s.Get().Paused {
		t.Fatalf("load: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(p, []byte(`{"paused":false,"bogus":1}`), 0o600)
	if err := s.reload(); err == nil {
		t.Fatal("unknown field accepted")
	}
	if !s.Get().Paused {
		t.Fatal("invalid edit replaced last good policy")
	}
	if _, err := NewStore(filepath.Join(t.TempDir(), "missing.json"), slog.Default()); err != nil {
		t.Fatal("missing file should be default policy")
	}
	os.WriteFile(p, []byte(`{"quiet_hours":[{"start":"9am","end":"17:00"}]}`), 0o600)
	if _, err := NewStore(p, slog.Default()); err == nil {
		t.Fatal("bad time accepted at startup")
	}
}

func TestCloudBotsAndAllowedModels(t *testing.T) {
	load := func(s string) error {
		var v Veto
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return v.Validate()
	}
	// allowed_models limits this machine's own models, not a cloud brain the
	// owner turned on.
	ok := `{"allowed_models": ["qwen"], "providers": {"anthropic": {"api_key_env": "ANTHROPIC_API_KEY"}},
	        "bots": {"local": {"model": "qwen"}, "claude": {"model": "anthropic:claude-opus-5-5"}}}`
	if err := load(ok); err != nil {
		t.Fatal(err)
	}
	if load(`{"allowed_models": ["qwen"], "bots": {"b": {"model": "llama"}}}`) == nil {
		t.Error("local bot outside allowed_models accepted")
	}
	if load(`{"bots": {"b": {"model": "openai:gpt-x"}}}`) == nil {
		t.Error("cloud bot without its provider accepted")
	}
	var v Veto
	json.Unmarshal([]byte(ok), &v)
	if b := v.BotBrains(); b["local"] != "local" || b["claude"] != "anthropic" {
		t.Errorf("brains %v", b)
	}
}
