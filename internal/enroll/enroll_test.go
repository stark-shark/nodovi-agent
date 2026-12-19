package enroll

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fakeRelay(t *testing.T, approveAfter int32, final string) (*httptest.Server, *atomic.Int32) {
	var polls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/agent/enroll/start", func(w http.ResponseWriter, r *http.Request) {
		var info map[string]string
		json.NewDecoder(r.Body).Decode(&info)
		if info["os"] == "" {
			t.Error("agent info not sent")
		}
		json.NewEncoder(w).Encode(map[string]any{
			"device_code": strings.Repeat("d", 43), "user_code": "ABCD-2345",
			"expires_at":                time.Now().Add(time.Minute).Format(time.RFC3339),
			"verification_uri_complete": "https://app.example/machines/connect?code=ABCD-2345", "interval": 1,
		})
	})
	mux.HandleFunc("/agent/enroll/poll", func(w http.ResponseWriter, r *http.Request) {
		n := polls.Add(1)
		if n < approveAfter {
			json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
			return
		}
		if final == "approved" {
			json.NewEncoder(w).Encode(map[string]string{"status": "approved", "node_id": "node-1", "node_token": "ndvn_secret"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"status": final})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &polls
}

func TestEnrollApproved(t *testing.T) {
	srv, polls := fakeRelay(t, 3, "approved")
	api, err := ValidateAPIURL(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := &Client{API: api, Out: &out, Poll: 10 * time.Millisecond}
	creds, err := c.Enroll(context.Background(), map[string]string{"os": "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if creds.NodeID != "node-1" || creds.NodeToken != "ndvn_secret" || polls.Load() != 3 {
		t.Fatalf("creds %+v polls %d", creds, polls.Load())
	}
	if !strings.Contains(out.String(), "ABCD-2345") || !strings.Contains(out.String(), "machines/connect?code=") {
		t.Fatalf("instructions missing: %q", out.String())
	}
	if strings.Contains(out.String(), "dddd") {
		t.Fatal("device code (secret) printed")
	}
}

func TestEnrollExpired(t *testing.T) {
	srv, _ := fakeRelay(t, 1, "expired")
	api, _ := ValidateAPIURL(srv.URL)
	c := &Client{API: api, Out: &bytes.Buffer{}, Poll: 10 * time.Millisecond}
	if _, err := c.Enroll(context.Background(), map[string]string{"os": "linux"}); !errors.Is(err, ErrExpired) {
		t.Fatalf("got %v", err)
	}
}

func TestCredentialsFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "credentials.json")
	if _, err := Load(p); !errors.Is(err, ErrNoCredentials) {
		t.Fatal(err)
	}
	in := &Credentials{APIURL: "https://api.example", NodeID: "n", NodeToken: "ndvn_x"}
	if err := Save(p, in); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(p)
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	got, err := Load(p)
	if err != nil || got.NodeToken != "ndvn_x" {
		t.Fatalf("%v %+v", err, got)
	}
	if err := Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); !errors.Is(err, ErrNoCredentials) {
		t.Fatal("not removed")
	}
}

func TestURLs(t *testing.T) {
	for _, bad := range []string{"http://api.example.com", "ftp://x", "https://u:p@x"} {
		if _, err := ValidateAPIURL(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	u, _ := ValidateAPIURL("https://api.nodovi.com/")
	if got := RelayURL(u); got != "wss://api.nodovi.com/agent/connect" {
		t.Errorf("relay url %s", got)
	}
	u, _ = ValidateAPIURL("http://127.0.0.1:8787")
	if got := RelayURL(u); got != "ws://127.0.0.1:8787/agent/connect" {
		t.Errorf("relay url %s", got)
	}
}
