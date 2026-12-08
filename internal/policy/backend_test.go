package policy

import "testing"

func TestValidateBackendURL(t *testing.T) {
	ok := []string{"http://127.0.0.1:8080", "http://localhost:11434", "http://[::1]:8080/"}
	for _, s := range ok {
		if _, err := ValidateBackendURL(s, false); err != nil {
			t.Errorf("%s: unexpected error %v", s, err)
		}
	}
	if _, err := ValidateBackendURL("http://192.168.1.5:8080", true); err != nil {
		t.Errorf("LAN with allowLAN: %v", err)
	}
	bad := []string{
		"http://169.254.169.254:80",  // cloud metadata (T10)
		"http://192.168.1.5:8080",    // LAN without opt-in
		"http://8.8.8.8:80",          // public
		"http://example.com:80",      // hostname
		"http://127.0.0.1",           // no port
		"http://127.0.0.1:8080/v1",   // path
		"http://u:p@127.0.0.1:8080",  // userinfo
		"file:///etc/passwd",         // scheme
		"http://0.0.0.0:8080",        // unspecified
		"http://127.0.0.1:8080/?x=1", // query
	}
	for _, s := range bad {
		if _, err := ValidateBackendURL(s, false); err == nil {
			t.Errorf("%s: expected rejection", s)
		}
	}
}
