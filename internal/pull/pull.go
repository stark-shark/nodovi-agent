// Package pull downloads models into the models folder from Hugging Face.
//
// A download names a repository, a revision and a .gguf file; nothing else
// (no URLs) is accepted, so a config pushed from the dashboard can only fetch
// model files from Hugging Face. Every file is checked against the SHA-256
// Hugging Face publishes for it before it is moved into the models folder.
// Partial downloads resume. Split models (name-00001-of-00003.gguf) fetch
// every part.
package pull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source is one model to have in the models folder.
type Source struct {
	Repo     string `json:"repo"`               // owner/name on Hugging Face
	File     string `json:"file"`               // path of the .gguf in the repo
	Revision string `json:"revision,omitempty"` // branch, tag or commit (default main)
}

var (
	repoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	revRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
	partRE = regexp.MustCompile(`^(.*)-00001-of-(\d{5})\.gguf$`)
	segRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,199}$`)
)

func (s Source) rev() string {
	if s.Revision == "" {
		return "main"
	}
	return s.Revision
}

// Validate rejects anything but a plain repo, revision and .gguf path.
func (s Source) Validate() error {
	if !repoRE.MatchString(s.Repo) || strings.Contains(s.Repo, "..") {
		return fmt.Errorf("invalid Hugging Face repository %q", s.Repo)
	}
	if !revRE.MatchString(s.rev()) || strings.Contains(s.rev(), "..") {
		return fmt.Errorf("invalid revision %q", s.Revision)
	}
	if !strings.EqualFold(path.Ext(s.File), ".gguf") {
		return fmt.Errorf("%q is not a .gguf file", s.File)
	}
	segs := strings.Split(s.File, "/")
	if len(segs) > 3 {
		return fmt.Errorf("invalid file path %q", s.File)
	}
	for _, seg := range segs {
		if !segRE.MatchString(seg) || seg == "." || seg == ".." {
			return fmt.Errorf("invalid file path %q", s.File)
		}
	}
	return nil
}

// Name is the file name the model gets in the models folder.
func (s Source) Name() string { return path.Base(s.File) }

// Key identifies a download.
func (s Source) Key() string { return s.Repo + "@" + s.rev() + ":" + s.File }

// files expands a split model into all its parts.
func (s Source) files() []string {
	m := partRE.FindStringSubmatch(s.File)
	if m == nil {
		return []string{s.File}
	}
	n, _ := strconv.Atoi(m[2])
	if n < 1 || n > 200 {
		return []string{s.File}
	}
	out := make([]string, n)
	for i := range n {
		out[i] = fmt.Sprintf("%s-%05d-of-%s.gguf", m[1], i+1, m[2])
	}
	return out
}

// States of a download.
const (
	Queued      = "queued"
	Downloading = "downloading"
	Verifying   = "verifying"
	Done        = "done"
	Failed      = "error"
)

// Progress is one download's state, as reported to the dashboard.
type Progress struct {
	Repo     string `json:"repo"`
	File     string `json:"file"`
	Revision string `json:"revision,omitempty"`
	State    string `json:"state"`
	Bytes    int64  `json:"bytes"`
	Total    int64  `json:"total"`
	Error    string `json:"error,omitempty"`
}

// Puller runs downloads one at a time.
type Puller struct {
	Dir      string       // models folder
	API      string       // default https://huggingface.co
	HTTP     *http.Client // default: 30s connect, no overall timeout
	Log      *slog.Logger
	OnChange func() // called (throttled) when progress changes
	// FreeSpace reports free bytes on the models folder's disk (optional).
	FreeSpace func(dir string) (uint64, error)

	mu     sync.Mutex
	jobs   map[string]*Progress
	order  []string
	queue  chan Source
	start  sync.Once
	lastCB time.Time
}

func (p *Puller) api() string {
	if p.API != "" {
		return strings.TrimRight(p.API, "/")
	}
	return "https://huggingface.co"
}

func (p *Puller) client() *http.Client {
	if p.HTTP != nil {
		return p.HTTP
	}
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "https" && !strings.HasPrefix(p.api(), "http://127.0.0.1") {
				return errors.New("refusing a non-HTTPS redirect")
			}
			return nil
		},
	}
}

// Run processes the queue until ctx ends.
func (p *Puller) Run(ctx context.Context) {
	p.init()
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-p.queue:
			p.download(ctx, s)
		}
	}
}

func (p *Puller) init() {
	p.start.Do(func() {
		p.mu.Lock()
		if p.jobs == nil {
			p.jobs = map[string]*Progress{}
		}
		p.queue = make(chan Source, 256)
		p.mu.Unlock()
	})
}

// Ensure queues every source that isn't already in the models folder or
// being downloaded. Sources that fail validation are reported as errors.
func (p *Puller) Ensure(srcs []Source) {
	p.init()
	for _, s := range srcs {
		k := s.Key()
		p.mu.Lock()
		j := p.jobs[k]
		if j != nil && j.State != Failed {
			p.mu.Unlock()
			continue
		}
		pr := &Progress{Repo: s.Repo, File: s.File, Revision: s.Revision, State: Queued}
		if err := s.Validate(); err != nil {
			pr.State, pr.Error = Failed, err.Error()
		} else if p.present(s) {
			pr.State = Done
		}
		if j == nil {
			p.order = append(p.order, k)
		}
		p.jobs[k] = pr
		p.mu.Unlock()
		if pr.State == Queued {
			select {
			case p.queue <- s:
			default:
				p.set(k, func(x *Progress) { x.State, x.Error = Failed, "too many downloads queued" })
			}
		}
	}
	p.changed(true)
}

// Forget drops finished or failed entries for models no longer wanted.
func (p *Puller) Forget(keep map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.order[:0]
	for _, k := range p.order {
		j := p.jobs[k]
		if keep[k] || (j.State != Done && j.State != Failed) {
			out = append(out, k)
			continue
		}
		delete(p.jobs, k)
	}
	p.order = out
}

// Status lists downloads in the order they were asked for.
func (p *Puller) Status() []Progress {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Progress, 0, len(p.order))
	for _, k := range p.order {
		out = append(out, *p.jobs[k])
	}
	return out
}

func (p *Puller) present(s Source) bool {
	for _, f := range s.files() {
		if _, err := os.Stat(filepath.Join(p.Dir, path.Base(f))); err != nil {
			return false
		}
	}
	return true
}

func (p *Puller) set(k string, f func(*Progress)) {
	p.mu.Lock()
	if j := p.jobs[k]; j != nil {
		f(j)
	}
	p.mu.Unlock()
}

// changed calls OnChange at most every 2s unless forced.
func (p *Puller) changed(force bool) {
	if p.OnChange == nil {
		return
	}
	p.mu.Lock()
	if !force && time.Since(p.lastCB) < 2*time.Second {
		p.mu.Unlock()
		return
	}
	p.lastCB = time.Now()
	p.mu.Unlock()
	p.OnChange()
}

type fileInfo struct {
	name   string
	size   int64
	sha256 string
}

func (p *Puller) download(ctx context.Context, s Source) {
	k := s.Key()
	fail := func(err error) {
		msg := err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
		p.set(k, func(x *Progress) { x.State, x.Error = Failed, msg })
		if p.Log != nil {
			p.Log.Warn("model download failed", "repo", s.Repo, "file", s.File, "err", msg)
		}
		p.changed(true)
	}
	infos, err := p.info(ctx, s)
	if err != nil {
		fail(err)
		return
	}
	var total int64
	for _, f := range infos {
		total += f.size
	}
	p.set(k, func(x *Progress) { x.State, x.Total, x.Bytes = Downloading, total, 0 })
	p.changed(true)
	if p.FreeSpace != nil {
		if free, err := p.FreeSpace(p.Dir); err == nil && uint64(total) > free {
			fail(fmt.Errorf("not enough disk space: needs %s, %s free", human(total), human(int64(free))))
			return
		}
	}
	if p.Log != nil {
		p.Log.Info("downloading model", "repo", s.Repo, "file", s.File, "size", human(total))
	}
	var done int64
	for _, f := range infos {
		var err error
		for attempt := range 4 {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(attempt*attempt) * 2 * time.Second):
				}
			}
			err = p.fetch(ctx, s, f, func(n int64) {
				p.set(k, func(x *Progress) { x.Bytes = done + n })
				p.changed(false)
			}, func() { p.set(k, func(x *Progress) { x.State = Verifying }); p.changed(true) })
			if err == nil || ctx.Err() != nil || errors.Is(err, errChecksum) {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fail(err)
			return
		}
		done += f.size
		p.set(k, func(x *Progress) { x.State, x.Bytes = Downloading, done })
	}
	p.set(k, func(x *Progress) { x.State, x.Bytes, x.Error = Done, total, "" })
	if p.Log != nil {
		p.Log.Info("model downloaded", "repo", s.Repo, "file", s.File)
	}
	p.changed(true)
}

// info asks Hugging Face for each file's size and SHA-256.
func (p *Puller) info(ctx context.Context, s Source) ([]fileInfo, error) {
	files := s.files()
	form := url.Values{}
	for _, f := range files {
		form.Add("paths", f)
	}
	u := fmt.Sprintf("%s/api/models/%s/paths-info/%s", p.api(), s.Repo, url.PathEscape(s.rev()))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	res, err := p.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach Hugging Face: %w", plainErr(err))
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 401 || res.StatusCode == 403:
		return nil, errors.New("this model needs a Hugging Face sign-in or licence acceptance, which isn't supported yet")
	case res.StatusCode == 404:
		return nil, fmt.Errorf("%s (revision %s) wasn't found on Hugging Face", s.Repo, s.rev())
	case res.StatusCode != 200:
		return nil, fmt.Errorf("Hugging Face answered HTTP %d", res.StatusCode)
	}
	var entries []struct {
		Type string `json:"type"`
		Path string `json:"path"`
		Size int64  `json:"size"`
		LFS  *struct {
			Oid  string `json:"oid"`
			Size int64  `json:"size"`
		} `json:"lfs"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&entries); err != nil {
		return nil, errors.New("couldn't read the file details from Hugging Face")
	}
	byPath := map[string]fileInfo{}
	for _, e := range entries {
		if e.Type == "file" && e.LFS != nil && len(e.LFS.Oid) == 64 {
			byPath[e.Path] = fileInfo{name: e.Path, size: e.LFS.Size, sha256: strings.ToLower(e.LFS.Oid)}
		}
	}
	out := make([]fileInfo, 0, len(files))
	for _, f := range files {
		fi, ok := byPath[f]
		if !ok {
			return nil, fmt.Errorf("%s isn't in %s", f, s.Repo)
		}
		out = append(out, fi)
	}
	return out, nil
}

var errChecksum = errors.New("the downloaded file doesn't match its published checksum")

// fetch downloads one file into <dir>/.downloads/<name>.part (resuming),
// checks its SHA-256 and moves it into place.
func (p *Puller) fetch(ctx context.Context, s Source, f fileInfo, progress func(int64), verifying func()) error {
	name := path.Base(f.name)
	dst := filepath.Join(p.Dir, name)
	if st, err := os.Stat(dst); err == nil && st.Size() == f.size {
		progress(f.size)
		return nil
	}
	tmpDir := filepath.Join(p.Dir, ".downloads")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return err
	}
	part := filepath.Join(tmpDir, name+".part")
	out, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	h := sha256.New()
	have, err := io.Copy(h, out) // hash what's already there
	if err != nil {
		return err
	}
	if have > f.size {
		if err := out.Truncate(0); err != nil {
			return err
		}
		if _, err := out.Seek(0, 0); err != nil {
			return err
		}
		h.Reset()
		have = 0
	}
	if have < f.size {
		u := fmt.Sprintf("%s/%s/resolve/%s/%s", p.api(), s.Repo, url.PathEscape(s.rev()), f.name)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		if have > 0 {
			req.Header.Set("range", fmt.Sprintf("bytes=%d-", have))
		}
		res, err := p.client().Do(req)
		if err != nil {
			return plainErr(err)
		}
		defer res.Body.Close()
		switch res.StatusCode {
		case http.StatusPartialContent:
		case http.StatusOK:
			if have > 0 { // server ignored the range: start over
				if err := out.Truncate(0); err != nil {
					return err
				}
				if _, err := out.Seek(0, 0); err != nil {
					return err
				}
				h.Reset()
				have = 0
			}
		default:
			return fmt.Errorf("download answered HTTP %d", res.StatusCode)
		}
		buf := make([]byte, 1<<20)
		for {
			n, rerr := res.Body.Read(buf)
			if n > 0 {
				if have+int64(n) > f.size {
					return errors.New("the download is larger than Hugging Face says it is")
				}
				if _, err := out.Write(buf[:n]); err != nil {
					return err
				}
				h.Write(buf[:n])
				have += int64(n)
				progress(have)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return plainErr(rerr)
			}
		}
	}
	verifying()
	if have != f.size || hex.EncodeToString(h.Sum(nil)) != f.sha256 {
		out.Close()
		os.Remove(part)
		return errChecksum
	}
	if err := out.Sync(); err != nil {
		return err
	}
	out.Close()
	return os.Rename(part, dst)
}

func human(n int64) string {
	const gb = 1 << 30
	if n >= gb {
		return fmt.Sprintf("%.1f GB", float64(n)/gb)
	}
	return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
}

// plainErr drops the URL from a request error: download links carry signed
// query strings that don't belong in logs or the dashboard.
func plainErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		host := ""
		if u, perr := url.Parse(ue.URL); perr == nil {
			host = u.Host
		}
		return fmt.Errorf("download from %s failed: %v", host, ue.Err)
	}
	return err
}
