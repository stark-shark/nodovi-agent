package keybox

import (
	"fmt"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	priv, err := NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParsePrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	env, err := Seal(PublicKey(k), "node-1", "key-1", "sk-test-1234567890")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(env, "sk-test") || !strings.HasPrefix(env, "x1.") {
		t.Fatalf("bad envelope %q", env)
	}
	got, err := Open(k, "node-1", "key-1", env)
	if err != nil || got != "sk-test-1234567890" {
		t.Fatalf("open: %q %v", got, err)
	}
	// Bound to the machine and key it was made for.
	if _, err := Open(k, "node-2", "key-1", env); err == nil {
		t.Fatal("opened for another machine id")
	}
	if _, err := Open(k, "node-1", "key-2", env); err == nil {
		t.Fatal("opened for another key id")
	}
	other, _ := NewPrivateKey()
	ok, _ := ParsePrivateKey(other)
	if _, err := Open(ok, "node-1", "key-1", env); err == nil {
		t.Fatal("opened with another machine's private key")
	}
	if _, err := Open(k, "node-1", "key-1", env[:len(env)-2]+"AA"); err == nil {
		t.Fatal("opened a tampered envelope")
	}
}

func TestKeyNeverPrintsSecret(t *testing.T) {
	k := NewKey("1", "openai", "Default", "", "sk-supersecret-abcd")
	for _, s := range []string{fmt.Sprint(k), fmt.Sprintf("%v %+v", k, k)} {
		if strings.Contains(s, "supersecret") {
			t.Fatalf("secret printed: %s", s)
		}
	}
}

func TestStoreReplace(t *testing.T) {
	s := &Store{}
	s.Replace([]Key{NewKey("1", "openai", "A", "", "x"), NewKey("2", "anthropic", "B", "", "y")})
	s.Replace([]Key{NewKey("2", "anthropic", "B", "", "y")})
	if _, ok := s.Lookup("A"); ok {
		t.Fatal("unassigned key kept")
	}
	if k, ok := s.Lookup("B"); !ok || k.Secret() != "y" {
		t.Fatal("assigned key missing")
	}
}

// An envelope made by the dashboard (web/lib/node-seal.ts) opens here.
func TestOpensDashboardEnvelope(t *testing.T) {
	const (
		priv = "gA54-rRzBEy7A0HHdfCanH1ssmCgTT7iqkaKjEIwDE8"
		pub  = "hqWlXWqqoUJEi-C7f9rJixlBeJgYyV2J2SHvDHvX0Qw"
		env  = "x1.QqyrNAbTksim9jcQsjIJUXtJUORcWkh2WvBwgpcDAQU.gyZUSGb0wM_9Tquw.C268kzncecTMB3vCMIFxEWlvHj7wFkPPiaNNGst0eq4IRzWJ"
	)
	k, err := ParsePrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if PublicKey(k) != pub {
		t.Fatalf("public key %s", PublicKey(k))
	}
	got, err := Open(k, "node-parity", "key-parity", env)
	if err != nil || got != "sk-parity-0123456789" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestFindByProviderAndLabel(t *testing.T) {
	s := &Store{}
	s.Replace([]Key{NewKey("1", "openai", "Default", "", "a"), NewKey("2", "anthropic", "Default", "", "b"), NewKey("3", "groq", "Fast", "", "c")})
	if _, err := s.Find("Default", nil); err != ErrAmbiguous {
		t.Fatalf("want ambiguous, got %v", err)
	}
	if k, err := s.Find("Default", func(p string) bool { return p == "anthropic" }); err != nil || k.Secret() != "b" {
		t.Fatalf("filtered find: %v", err)
	}
	if k, err := s.Find("openai/Default", nil); err != nil || k.Secret() != "a" {
		t.Fatalf("qualified find: %v", err)
	}
	if k, err := s.Find("Fast", nil); err != nil || k.Secret() != "c" {
		t.Fatalf("unique label: %v", err)
	}
	if _, err := s.Find("Nope", nil); err != ErrNotFound {
		t.Fatalf("want not found, got %v", err)
	}
}
