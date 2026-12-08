package relay

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitUTF8(t *testing.T) {
	s := []byte(strings.Repeat("héllo wörld ✓ ", 5000))
	parts := splitUTF8(s, 1000)
	if len(parts) < 2 {
		t.Fatal("expected several parts")
	}
	for _, p := range parts {
		if len(p) > 1000 || !utf8.Valid(p) {
			t.Fatalf("bad part len=%d valid=%v", len(p), utf8.Valid(p))
		}
	}
	if !bytes.Equal(bytes.Join(parts, nil), s) {
		t.Fatal("parts don't rejoin")
	}
	if p := splitUTF8([]byte("{}"), 10); len(p) != 1 || string(p[0]) != "{}" {
		t.Fatalf("%q", p)
	}
}
