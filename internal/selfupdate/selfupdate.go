// Package selfupdate replaces the agent's own program with a released
// version: download from the agent repo's GitHub release, check it against
// the release's checksums.txt, swap it in (keeping the old program as
// <exe>.prev), and roll back if the new one can't reconnect.
package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// BaseURL is where release assets live; tests point it at a local server.
var BaseURL = "https://github.com/stark-shark/nodovi-agent/releases/download"

var versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

const maxArchive = 200 << 20

// ValidVersion reports whether v looks like a release version ("0.1.4").
func ValidVersion(v string) bool { return versionRe.MatchString(v) }

// Asset is the release archive name for a platform.
func Asset(goos, arch string) string {
	if goos == "windows" {
		return fmt.Sprintf("nodovi_%s_%s.zip", goos, arch)
	}
	return fmt.Sprintf("nodovi_%s_%s.tar.gz", goos, arch)
}

func binName(goos string) string {
	if goos == "windows" {
		return "nodovi.exe"
	}
	return "nodovi"
}

var client = &http.Client{Timeout: 10 * time.Minute}

func get(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: too large", url)
	}
	return b, nil
}

// checksum finds the sha256 for name in a checksums.txt body.
func checksum(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name && len(f[0]) == 64 {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt has no entry for %s", name)
}

// extract pulls the agent binary out of a release archive.
func extract(archive []byte, goos string) ([]byte, error) {
	want := binName(goos)
	if goos == "windows" {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if filepath.Base(f.Name) == want {
				r, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer r.Close()
				return io.ReadAll(io.LimitReader(r, maxArchive))
			}
		}
		return nil, fmt.Errorf("%s not in archive", want)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s not in archive", want)
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == want {
			return io.ReadAll(io.LimitReader(tr, maxArchive))
		}
	}
}

// Download fetches version for this platform, verifies its checksum, writes
// the program next to exe (same volume, so the swap is a rename) and checks
// that it runs and reports that version. Returns the new program's path.
func Download(ctx context.Context, version, exe string) (string, error) {
	if !ValidVersion(version) {
		return "", fmt.Errorf("invalid version %q", version)
	}
	base := BaseURL + "/v" + version
	name := Asset(runtime.GOOS, runtime.GOARCH)
	sums, err := get(ctx, base+"/checksums.txt", 1<<16)
	if err != nil {
		return "", err
	}
	want, err := checksum(sums, name)
	if err != nil {
		return "", err
	}
	archive, err := get(ctx, base+"/"+name, maxArchive)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != want {
		return "", errors.New("checksum mismatch; not installing")
	}
	bin, err := extract(archive, runtime.GOOS)
	if err != nil {
		return "", err
	}
	out := exe + ".new"
	if err := os.WriteFile(out, bin, 0o755); err != nil {
		return "", err
	}
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(vctx, out, "version")
	hide(cmd)
	got, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(got)) != version {
		_ = os.Remove(out)
		return "", fmt.Errorf("downloaded program didn't report version %s", version)
	}
	return out, nil
}

// Install swaps newBin in at exe, keeping the current program as exe.prev.
// A running program can be renamed on every platform, including Windows.
func Install(exe, newBin string) error {
	prev := exe + ".prev"
	_ = os.Remove(prev) // may be locked by a wrapper process; then the rename below fails cleanly
	if err := os.Rename(exe, prev); err != nil {
		return fmt.Errorf("keep current program: %w", err)
	}
	if err := os.Rename(newBin, exe); err != nil {
		_ = os.Rename(prev, exe)
		return fmt.Errorf("install new program: %w", err)
	}
	return nil
}

// Rollback puts exe.prev back at exe. The failed program is left as exe.bad.
func Rollback(exe string) error {
	prev := exe + ".prev"
	if _, err := os.Stat(prev); err != nil {
		return errors.New("no previous version to roll back to")
	}
	bad := exe + ".bad"
	_ = os.Remove(bad)
	if err := os.Rename(exe, bad); err != nil {
		return err
	}
	if err := os.Rename(prev, exe); err != nil {
		_ = os.Rename(bad, exe)
		return err
	}
	return nil
}

// Marker records an update until the new version has reconnected, so a
// version that keeps crashing or can't connect is rolled back.
type Marker struct {
	From  string    `json:"from"`
	To    string    `json:"to"`
	At    time.Time `json:"at"`
	Boots int       `json:"boots"`
}

// MaxBoots is how many starts an unconfirmed update gets before rollback.
const MaxBoots = 3

// ConfirmWithin is how long a new version has to reach the relay.
const ConfirmWithin = 5 * time.Minute

func readMarker(path string) (*Marker, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Marker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func writeMarker(path string, m *Marker) error {
	b, _ := json.Marshal(m)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

// MarkPending records an update from → to before the restart.
func MarkPending(path, from, to string) error {
	return writeMarker(path, &Marker{From: from, To: to, At: time.Now().UTC()})
}

// Boot is called at start. It counts starts of an unconfirmed update and
// reports whether to roll back now (too many starts). A marker for another
// version (already rolled back, or updated by hand) is cleared.
func Boot(path, current string) (pending bool, rollback bool) {
	m, err := readMarker(path)
	if err != nil {
		return false, false
	}
	if m.To != current {
		_ = os.Remove(path)
		return false, false
	}
	m.Boots++
	_ = writeMarker(path, m)
	return true, m.Boots > MaxBoots
}

// Confirm clears the marker: the new version reached the relay.
func Confirm(path string) { _ = os.Remove(path) }

// Pending returns the recorded update, if any.
func Pending(path string) *Marker {
	m, _ := readMarker(path)
	return m
}
