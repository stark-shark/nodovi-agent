// Package relay maintains the agent's outbound WebSocket session to the relay
// and executes allowlisted requests against the local backend.
package relay

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/stark-shark/nodovi-agent/internal/backend"
	"github.com/stark-shark/nodovi-agent/internal/bot"
	"github.com/stark-shark/nodovi-agent/internal/harness"
	"github.com/stark-shark/nodovi-agent/internal/keybox"
	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/mcp"
	"github.com/stark-shark/nodovi-agent/internal/notice"
	"github.com/stark-shark/nodovi-agent/internal/policy"
	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// Backend is the subset of a backend adapter the relay client needs.
type Backend interface {
	Kind() string
	Do(ctx context.Context, op string, body json.RawMessage, stream bool) (*http.Response, error)
	Models(ctx context.Context) ([]proto.Model, error)
}

type Config struct {
	RelayURL       string // ws(s)://host/agent/connect
	NodeID         string
	Token          string
	AgentVersion   string
	MaxConcurrency int
	HW             *proto.HW // optional, display-only

	PingInterval  time.Duration // protocol ping cadence (default 20s)
	AdvertPoll    time.Duration // backend model poll (default 15s)
	AdvertRefresh time.Duration // forced re-advert (default 10m)
	FlushInterval time.Duration // chunk batching window (default 50ms)
	FlushBytes    int           // flush early at this size (default 32KiB)
	BackoffMin    time.Duration // default 500ms
	BackoffMax    time.Duration // default 30s
	MaxDeadline   time.Duration // cap on relay-provided deadline (default 300s)
	BotDeadline   time.Duration // max length of one bot turn incl. approvals (default 30m)
	BotKeepalive  time.Duration // SSE keepalive interval while a bot turn is quiet (default 5s)
	DrainTimeout  time.Duration // default 30s

	// EncKey is this machine's key pair for provider-key delivery. Nil turns
	// delivery off (no public key is sent, no keys are asked for).
	EncKey *ecdh.PrivateKey
	// Keys receives delivered provider keys (default keybox.Default).
	Keys *keybox.Store
	// KeysRefresh is how often assigned keys are re-fetched (default 5m), so
	// unassigning a key reaches the machine within that time.
	KeysRefresh time.Duration

	// Policy is the owner's local veto. Nil means the permissive default.
	Policy *policy.Store

	// Manager holds this machine's model setup. Nil turns remote setup off
	// (no config.get is sent).
	Manager *manage.Manager

	// NoticePath is where a "deprovisioned" notice is kept for `nodovi
	// status` and the local panel (empty: not saved).
	NoticePath string
	// DeprovisionRetry is how often the agent checks again after its
	// organization was suspended or scheduled for deletion (default 15m).
	// A removed machine never reconnects until restarted.
	DeprovisionRetry time.Duration
	// OnDeleted runs once when the relay says this machine was deleted in
	// the dashboard (after the notice is saved). The agent's main uses it to
	// hand off to `nodovi uninstall` and exit. Nil: just stop.
	OnDeleted func()
	// OnUpdate runs when the relay asks for a released agent version.
	OnUpdate func(version string)
	// OnConnected runs after each successful handshake with the relay.
	OnConnected func()
}

func (c *Config) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	set(&c.PingInterval, 20*time.Second)
	set(&c.AdvertPoll, 15*time.Second)
	set(&c.KeysRefresh, 5*time.Minute)
	set(&c.AdvertRefresh, 10*time.Minute)
	set(&c.FlushInterval, 50*time.Millisecond)
	set(&c.BackoffMin, 500*time.Millisecond)
	set(&c.BackoffMax, 30*time.Second)
	set(&c.MaxDeadline, 300*time.Second)
	set(&c.BotDeadline, 30*time.Minute)
	set(&c.BotKeepalive, 5*time.Second)
	set(&c.DrainTimeout, 30*time.Second)
	set(&c.DeprovisionRetry, 15*time.Minute)
	if c.FlushBytes == 0 {
		c.FlushBytes = 32 << 10
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = 1
	}
}

// ValidateRelayURL requires wss://, except ws:// to a loopback host (local dev).
func ValidateRelayURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	switch u.Scheme {
	case "wss":
		return nil
	case "ws":
		ip := net.ParseIP(u.Hostname())
		if u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
		return fmt.Errorf("relay url: ws:// only allowed to loopback; use wss://")
	default:
		return fmt.Errorf("relay url: scheme must be wss")
	}
}

type Client struct {
	cfg     Config
	backend Backend
	log     *slog.Logger

	draining atomic.Bool
	inflight sync.WaitGroup
	// Connections to exposed MCP servers, shared across sessions.
	mcpPool *mcp.Pool

	// Stats (exposed for tests / status).
	Connects     atomic.Int64
	keysLogged   atomic.Bool
	deprovLogged atomic.Bool

	// statusKick asks the connected session to send a config.status.
	statusKick chan struct{}
}

// StatusChanged makes the connected session report the machine setup
// (wire it to manage.Manager.OnChange).
func (c *Client) StatusChanged() {
	select {
	case c.statusKick <- struct{}{}:
	default:
	}
}

func New(cfg Config, b Backend, log *slog.Logger) *Client {
	cfg.defaults()
	if cfg.Policy == nil {
		cfg.Policy, _ = policy.NewStore("", log)
	}
	return &Client{cfg: cfg, backend: b, log: log, mcpPool: mcp.NewPool(5 * time.Minute), statusKick: make(chan struct{}, 1)}
}

// Run connects and reconnects until ctx is cancelled. On cancellation it sends
// `drain`, waits for in-flight requests (up to DrainTimeout) and returns.
func (c *Client) Run(ctx context.Context) error {
	defer c.mcpPool.Close()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.mcpPool.Reap()
			}
		}
	}()
	backoff := c.cfg.BackoffMin
	for {
		start := time.Now()
		err := c.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		var dep *DeprovisionedError
		if errors.As(err, &dep) {
			// Not a network problem: don't hammer the relay.
			c.deprovisioned(dep)
			if dep.Reason == notice.Deleted && c.cfg.OnDeleted != nil {
				c.cfg.OnDeleted()
			}
			if dep.Reason == notice.Removed || dep.Reason == notice.Deleted {
				<-ctx.Done()
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(c.cfg.DeprovisionRetry):
			}
			backoff = c.cfg.BackoffMin
			continue
		}
		if time.Since(start) > time.Minute {
			backoff = c.cfg.BackoffMin // connection was healthy; reset
		}
		// Full jitter.
		sleep := time.Duration(rand.Int64N(int64(backoff))) + c.cfg.BackoffMin/2
		c.log.Warn("relay session ended; reconnecting", "err", errString(err), "in", sleep.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(sleep):
		}
		backoff = min(backoff*2, c.cfg.BackoffMax)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// session is one WebSocket connection lifetime.
func (c *Client) session(ctx context.Context) error {
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	defer cancelDial()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+c.cfg.Token)
	h.Set("X-Nodovi-Node", c.cfg.NodeID)
	h.Set("X-Nodovi-Proto", fmt.Sprint(proto.Version))
	conn, resp, err := websocket.Dial(dialCtx, c.cfg.RelayURL, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		if resp != nil {
			if dep := refusal(resp); dep != nil {
				return dep
			}
			if resp.StatusCode == http.StatusUnauthorized {
				return fmt.Errorf("relay rejected this machine's credential (revoked or unknown); run `nodovi logout` then `nodovi up` to reconnect")
			}
			return fmt.Errorf("dial: %w (status %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("dial: %w", err)
	}
	conn.SetReadLimit(2 << 20)
	defer conn.CloseNow()
	c.Connects.Add(1)

	s := &session{c: c, conn: conn, reqs: map[string]context.CancelFunc{}, approvals: map[string]chan bot.Decision{}, kick: make(chan struct{}, 1)}
	// The session context is deliberately NOT derived from ctx: on shutdown we
	// keep the connection (and in-flight requests) alive while draining.
	sctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := s.send(ctx, proto.Hello{Type: proto.THello, V: proto.Version, AgentVersion: c.cfg.AgentVersion,
		Backend: proto.Backend{Kind: c.backend.Kind()}, MaxConcurrency: c.cfg.MaxConcurrency, HW: c.cfg.HW, EncKey: c.encPub()}); err != nil {
		return err
	}
	var w proto.Welcome
	if err := s.readJSON(ctx, &w, proto.TWelcome); err != nil {
		return fmt.Errorf("welcome: %w", err)
	}
	s.maxConc = c.cfg.MaxConcurrency
	if w.MaxConcurrency > 0 && w.MaxConcurrency < s.maxConc {
		s.maxConc = w.MaxConcurrency // relay may only narrow, never widen
	}
	c.log.Info("relay connected", "session", w.SessionID, "max_concurrency", s.maxConc)
	notice.Clear(c.cfg.NoticePath) // connected again: any earlier notice is over
	if c.cfg.OnConnected != nil {
		c.cfg.OnConnected()
	}

	errc := make(chan error, 6)
	if c.cfg.EncKey != nil {
		go func() { errc <- s.keysLoop(sctx) }()
	}
	if c.cfg.Manager != nil {
		go func() { errc <- s.configLoop(sctx) }()
	}
	go func() { errc <- s.pingLoop(sctx) }()
	go func() { errc <- s.advertLoop(sctx) }()
	go func() { errc <- s.readLoop(sctx) }()

	select {
	case err := <-errc:
		cancel()
		s.cancelAll()
		return err
	case <-ctx.Done():
		// Graceful drain on the still-open connection.
		c.draining.Store(true)
		dctx, dcancel := context.WithTimeout(context.Background(), c.cfg.DrainTimeout)
		defer dcancel()
		_ = s.send(dctx, proto.Drain{Type: proto.TDrain})
		done := make(chan struct{})
		go func() { s.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-dctx.Done():
			s.cancelAll()
		}
		conn.Close(websocket.StatusGoingAway, "agent shutting down")
		return nil
	}
}

type session struct {
	c       *Client
	conn    *websocket.Conn
	wmu     sync.Mutex
	maxConc int

	mu        sync.Mutex
	reqs      map[string]context.CancelFunc
	mcpReqs   int                          // in-flight mcp.rpc calls (not counted against model slots)
	ctlReqs   int                          // in-flight model.load/unload (not counted against model slots)
	kick      chan struct{}                // asks the advert loop to poll the backend now
	fastUntil atomic.Int64                 // unix ms: poll models every 2s until then (after a load/unload)
	approvals map[string]chan bot.Decision // rid -> decisions for a running bot turn
	wg        sync.WaitGroup
}

func (s *session) send(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return s.conn.Write(wctx, websocket.MessageText, b)
}

func (s *session) readJSON(ctx context.Context, v any, want string) error {
	_, b, err := s.conn.Read(ctx)
	if err != nil {
		return err
	}
	var env proto.Envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return err
	}
	if env.Type != want {
		return fmt.Errorf("expected %q, got %q", want, env.Type)
	}
	return json.Unmarshal(b, v)
}

func (s *session) pingLoop(ctx context.Context) error {
	t := time.NewTicker(s.c.cfg.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := s.conn.Ping(pctx)
			cancel()
			if err != nil {
				return fmt.Errorf("ping: %w", err)
			}
		}
	}
}

func (s *session) advertLoop(ctx context.Context) error {
	var last []proto.Model
	var lastHarnesses, lastBots, lastMCP, lastControl []string
	var lastBrains map[string]string
	var lastSent time.Time
	first := true
	t := time.NewTicker(s.c.cfg.AdvertPoll)
	defer t.Stop()
	for {
		mctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		models, err := s.c.backend.Models(mctx)
		cancel()
		if err != nil {
			s.c.log.Warn("backend model list failed", "err", err)
			models = []proto.Model{} // advertise nothing while backend is down
		}
		models = filterModels(s.c.cfg.Policy.Get(), models)
		harnesses := s.c.cfg.Policy.Get().HarnessNames()
		bots := s.c.cfg.Policy.Get().BotNames()
		brains := s.c.cfg.Policy.Get().BotBrains()
		exposed := s.c.cfg.Policy.Get().ExposedMCP()
		control := s.controls()
		if first || !reflect.DeepEqual(control, lastControl) || !reflect.DeepEqual(models, last) || !reflect.DeepEqual(harnesses, lastHarnesses) || !reflect.DeepEqual(bots, lastBots) ||
			!reflect.DeepEqual(brains, lastBrains) || !reflect.DeepEqual(exposed, lastMCP) || time.Since(lastSent) > s.c.cfg.AdvertRefresh {
			if err := s.send(ctx, proto.Advert{Type: proto.TAdvert, Models: models, Harnesses: harnesses, Bots: bots, BotBrains: brains, MCP: exposed, Control: control}); err != nil {
				return err
			}
			last, lastHarnesses, lastBots, lastBrains, lastMCP, lastControl, lastSent, first = models, harnesses, bots, brains, exposed, control, time.Now(), false
		}
		var fast <-chan time.Time
		if time.Now().UnixMilli() < s.fastUntil.Load() {
			fast = time.After(2 * time.Second)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		case <-s.kick:
		case <-fast:
		}
	}
}

// filterModels applies the local veto to what the node advertises: nothing
// while paused or in quiet hours, and only allowlisted models otherwise.
func filterModels(v *policy.Veto, models []proto.Model) []proto.Model {
	if ok, _ := v.Serving(time.Now()); !ok {
		return []proto.Model{}
	}
	out := make([]proto.Model, 0, len(models))
	for _, m := range models {
		if v.ModelAllowed(m.ID) {
			out = append(out, m)
		}
	}
	return out
}

func (s *session) readLoop(ctx context.Context) error {
	for {
		_, b, err := s.conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		var env proto.Envelope
		if err := json.Unmarshal(b, &env); err != nil {
			s.c.log.Warn("bad frame", "err", err)
			continue
		}
		switch env.Type {
		case proto.TReq:
			var r proto.Req
			if err := json.Unmarshal(b, &r); err != nil || r.RID == "" {
				s.c.log.Warn("bad req frame")
				continue
			}
			s.accept(ctx, r)
		case proto.TApprove:
			var a proto.Approve
			if json.Unmarshal(b, &a) == nil {
				s.mu.Lock()
				ch := s.approvals[a.RID]
				s.mu.Unlock()
				if ch != nil {
					select {
					case ch <- bot.Decision{CallID: a.CallID, Allow: a.Allow}:
					default: // a decision nobody is waiting for
					}
				}
			}
		case proto.TKeys:
			var k proto.Keys
			if json.Unmarshal(b, &k) == nil {
				s.c.storeKeys(k.Keys)
			}
		case proto.TConfig:
			var cf proto.Config
			if json.Unmarshal(b, &cf) == nil {
				s.c.applyConfig(cf.Config)
			}
		case proto.TCancel:
			var cf proto.Cancel
			if json.Unmarshal(b, &cf) == nil {
				s.cancel(cf.RID)
			}
		case proto.TUpdate:
			var u proto.Update
			if json.Unmarshal(b, &u) == nil && u.Version != "" && s.c.cfg.OnUpdate != nil {
				go s.c.cfg.OnUpdate(u.Version)
			}
		case proto.TDeprovisioned:
			var d proto.Deprovisioned
			if json.Unmarshal(b, &d) == nil {
				return newDeprovisioned(d.Reason)
			}
		default:
			s.c.log.Debug("ignoring frame", "type", env.Type)
		}
	}
}

func (s *session) accept(ctx context.Context, r proto.Req) {
	reject := func(code, msg string, status int, retryable bool) {
		_ = s.send(ctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: msg, Status: status, Retryable: retryable})
	}
	if s.c.draining.Load() {
		reject(proto.ErrBackendUnavailable, "node draining", 503, true)
		return
	}
	if r.Op == proto.OpMCP {
		s.acceptMCP(ctx, r)
		return
	}
	if r.Op == proto.OpModelLoad || r.Op == proto.OpModelUnload || r.Op == proto.OpModelDelete {
		s.acceptModelCtl(ctx, r)
		return
	}
	if r.Op != proto.OpChatCompletions && r.Op != proto.OpAgentRun && r.Op != proto.OpBotChat {
		reject(proto.ErrOpNotAllowed, "operation not allowed by agent", 400, false)
		return
	}
	veto := s.c.cfg.Policy.Get()
	if ok, why := veto.Serving(time.Now()); !ok {
		reject(proto.ErrBackendUnavailable, "node unavailable: "+why, 503, true)
		return
	}
	deadline := time.Duration(r.DeadlineMS) * time.Millisecond
	if r.Op == proto.OpBotChat {
		var bc proto.BotChat
		if err := json.Unmarshal(r.Body, &bc); err != nil || bc.Bot == "" {
			reject(proto.ErrBadRequest, "invalid bot.chat request", 400, false)
			return
		}
		if _, ok := veto.Bots[bc.Bot]; !ok {
			reject(proto.ErrBotNotFound, "no bot named "+strconv.Quote(bc.Bot)+" is configured on this machine", 404, false)
			return
		}
		if deadline <= 0 || deadline > s.c.cfg.BotDeadline {
			deadline = s.c.cfg.BotDeadline
		}
	} else if r.Op == proto.OpAgentRun {
		var run proto.AgentRun
		if err := json.Unmarshal(r.Body, &run); err != nil || run.Harness == "" {
			reject(proto.ErrBadRequest, "invalid agent.run request", 400, false)
			return
		}
		spec, ok := veto.Harnesses[run.Harness]
		if !ok {
			reject(proto.ErrHarnessNotFound, "no harness named "+strconv.Quote(run.Harness)+" is configured on this machine", 404, false)
			return
		}
		// The owner's harness timeout wins, bounded by the relay's job deadline.
		if t := spec.Timeout(); deadline <= 0 || t < deadline {
			deadline = t
		}
	} else {
		body, err := veto.Apply(r.Body)
		if err != nil {
			reject(proto.ErrPolicyDenied, err.Error(), 403, false)
			return
		}
		r.Body = body
		if deadline <= 0 || deadline > s.c.cfg.MaxDeadline {
			deadline = s.c.cfg.MaxDeadline
		}
	}

	s.mu.Lock()
	if len(s.reqs)-s.mcpReqs-s.ctlReqs >= s.maxConc {
		s.mu.Unlock()
		// Local veto: the relay should not have sent this; enforce anyway.
		reject(proto.ErrOverloaded, "node at max concurrency", 429, true)
		return
	}
	if _, dup := s.reqs[r.RID]; dup {
		s.mu.Unlock()
		return
	}
	rctx, cancel := context.WithTimeout(ctx, deadline)
	s.reqs[r.RID] = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer s.finish(r.RID)
		s.handle(ctx, rctx, r)
	}()
}

func (s *session) cancel(rid string) {
	s.mu.Lock()
	cancel := s.reqs[rid]
	s.mu.Unlock()
	if cancel != nil {
		s.c.log.Info("request cancelled by relay", "rid", rid)
		cancel()
	}
}

func (s *session) finish(rid string) {
	s.mu.Lock()
	if cancel, ok := s.reqs[rid]; ok {
		cancel()
		delete(s.reqs, rid)
	}
	s.mu.Unlock()
}

func (s *session) cancelAll() {
	s.mu.Lock()
	for _, cancel := range s.reqs {
		cancel()
	}
	s.mu.Unlock()
}

// handle runs one request. sctx is the session context (for sending frames),
// rctx the request context (deadline + cancel).
// handleAgentRun runs an owner-configured harness and returns its result as JSON.
func (s *session) handleAgentRun(sctx, rctx context.Context, r proto.Req) {
	log := s.c.log.With("rid", r.RID)
	var run proto.AgentRun
	_ = json.Unmarshal(r.Body, &run)
	spec := s.c.cfg.Policy.Get().Harnesses[run.Harness]
	log.Info("harness starting", "harness", run.Harness)
	res, err := harness.Run(rctx, run.Harness, spec, run.Input, r.RID)
	if err != nil {
		if errors.Is(rctx.Err(), context.Canceled) && sctx.Err() == nil {
			log.Info("harness cancelled", "harness", run.Harness)
			return
		}
		code, status, retryable, msg := proto.ErrBackend, 502, false, "harness failed"
		var he *harness.Error
		if errors.As(err, &he) {
			code, msg = he.Code, he.Message
			switch he.Code {
			case "timeout":
				status = 504
			case "harness_unavailable":
				status, retryable = 503, true
			}
		}
		log.Warn("harness failed", "harness", run.Harness, "code", code)
		_ = s.send(sctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: truncate(msg, 1000), Status: status, Retryable: retryable})
		return
	}
	out, _ := json.Marshal(res)
	if err := s.send(sctx, proto.Start{Type: proto.TStart, RID: r.RID, Status: 200, ContentType: "application/json"}); err != nil {
		return
	}
	const part = 256 << 10
	for i, seq := 0, 1; i < len(out); i, seq = i+part, seq+1 {
		if err := s.send(sctx, proto.Chunk{Type: proto.TChunk, RID: r.RID, Seq: seq, Data: string(out[i:min(i+part, len(out))])}); err != nil {
			return
		}
	}
	_ = s.send(sctx, proto.End{Type: proto.TEnd, RID: r.RID, Timings: proto.Timings{TotalMS: res.DurationMS}})
	log.Info("harness done", "harness", run.Harness, "ms", res.DurationMS)
}

// vetoedModel applies the owner's local limits to every model call a bot makes.
type vetoedModel struct {
	b      Backend
	policy func() *policy.Veto
}

func (m vetoedModel) Stream(ctx context.Context, body json.RawMessage) (*http.Response, error) {
	body, err := m.policy().Apply(body)
	if err != nil {
		return nil, err
	}
	return m.b.Do(ctx, proto.OpChatCompletions, body, true)
}

// handleBotChat runs one bot turn and streams its events as SSE lines.
func (s *session) handleBotChat(sctx, rctx context.Context, r proto.Req) {
	log := s.c.log.With("rid", r.RID)
	var bc proto.BotChat
	_ = json.Unmarshal(r.Body, &bc)
	veto := s.c.cfg.Policy.Get()
	spec := veto.Bots[bc.Bot]
	msgs := make([]bot.Message, 0, len(bc.Messages))
	for _, m := range bc.Messages {
		msgs = append(msgs, bot.Message{Role: m.Role, Content: m.Content})
	}
	decisions := make(chan bot.Decision, 4)
	s.mu.Lock()
	s.approvals[r.RID] = decisions
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.approvals, r.RID)
		s.mu.Unlock()
	}()

	if err := s.send(sctx, proto.Start{Type: proto.TStart, RID: r.RID, Status: 200, ContentType: "text/event-stream"}); err != nil {
		return
	}
	var (
		outMu sync.Mutex
		seq   int
		usage *proto.Usage
	)
	write := func(data string) {
		outMu.Lock()
		defer outMu.Unlock()
		seq++
		_ = s.send(sctx, proto.Chunk{Type: proto.TChunk, RID: r.RID, Seq: seq, Data: data})
	}
	emit := func(ev bot.Event) {
		if ev.Type == "done" && ev.Usage != nil {
			outMu.Lock()
			usage = &proto.Usage{PromptTokens: ev.Usage.PromptTokens, CompletionTokens: ev.Usage.CompletionTokens}
			outMu.Unlock()
		}
		b, _ := json.Marshal(ev)
		write("data: " + string(b) + "\n\n")
	}
	// A turn can sit quietly for minutes (waiting for an approval, or a slow
	// tool). An SSE comment every few seconds keeps proxies from closing the
	// stream and lets the relay notice when the person has gone away, which
	// cancels the turn here.
	keepDone := make(chan struct{})
	var keepOnce sync.Once
	stopKeepalive := func() { keepOnce.Do(func() { close(keepDone) }) }
	defer stopKeepalive()
	go func() {
		t := time.NewTicker(s.c.cfg.BotKeepalive)
		defer t.Stop()
		for {
			select {
			case <-keepDone:
				return
			case <-rctx.Done():
				return
			case <-t.C:
				write(": keepalive\n\n")
			}
		}
	}()
	t0 := time.Now()
	model, err := bot.NewModel(spec, veto.Providers, vetoedModel{b: s.c.backend, policy: s.c.cfg.Policy.Get}, veto.MaxTokensCap)
	if err == nil {
		log.Info("bot turn starting", "bot", bc.Bot, "brain", spec.Brain())
		err = bot.Run(rctx, bc.Bot, spec, veto.MCPServers, model, msgs, decisions, emit)
	}
	if err != nil {
		if errors.Is(rctx.Err(), context.Canceled) && sctx.Err() == nil {
			log.Info("bot turn stopped", "bot", bc.Bot)
			return
		}
		code := "bot_error"
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			code = "timeout"
		}
		emit(bot.Event{Type: "error", Code: code, Message: truncate(err.Error(), 500)})
		emit(bot.Event{Type: "done"})
	}
	stopKeepalive()
	outMu.Lock()
	defer outMu.Unlock()
	_ = s.send(sctx, proto.End{Type: proto.TEnd, RID: r.RID, Usage: usage, Timings: proto.Timings{TotalMS: time.Since(t0).Milliseconds()}})
	log.Info("bot turn done", "bot", bc.Bot, "ms", time.Since(t0).Milliseconds())
}

func (s *session) handle(sctx, rctx context.Context, r proto.Req) {
	if r.Op == proto.OpBotChat {
		s.handleBotChat(sctx, rctx, r)
		return
	}
	if r.Op == proto.OpAgentRun {
		s.handleAgentRun(sctx, rctx, r)
		return
	}
	t0 := time.Now()
	log := s.c.log.With("rid", r.RID)
	started := false
	fail := func(code, msg string, status int, retryable bool) {
		if errors.Is(rctx.Err(), context.Canceled) && sctx.Err() == nil {
			return // relay asked us to cancel; it no longer wants frames
		}
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			code, msg, status, retryable = proto.ErrTimeout, "deadline exceeded", 504, false
		}
		log.Warn("request failed", "code", code, "status", status, "started", started)
		_ = s.send(sctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: msg,
			Status: status, Retryable: retryable && !started, Started: started})
	}

	resp, err := s.c.backend.Do(rctx, r.Op, r.Body, r.Stream)
	if err != nil {
		fail(proto.ErrBackendUnavailable, "local model server unavailable", 503, true)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Pass a bounded upstream message back to the caller (their own request);
		// never log it.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		code, status := proto.ErrBackend, 502
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			code, status = proto.ErrBadRequest, resp.StatusCode
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			code, status = proto.ErrBackendUnavailable, 503
		}
		fail(code, upstreamMessage(msg), status, status == 503)
		return
	}

	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	if strings.HasPrefix(strings.ToLower(ct), "text/html") {
		fail(proto.ErrBackend, "backend returned html", 502, false) // API-only (anti-phishing)
		return
	}
	if err := s.send(sctx, proto.Start{Type: proto.TStart, RID: r.RID, Status: resp.StatusCode, ContentType: ct}); err != nil {
		return
	}
	started = true

	usage, ttft, err := s.pump(sctx, rctx, r.RID, r.Alias, resp.Body)
	if err != nil {
		fail(proto.ErrBackend, "stream interrupted", 502, false)
		return
	}
	end := proto.End{Type: proto.TEnd, RID: r.RID, Usage: usage, Timings: proto.Timings{TotalMS: time.Since(t0).Milliseconds()}}
	if ttft >= 0 {
		ms := ttft.Milliseconds()
		end.Timings.TTFTMS = &ms
	}
	_ = s.send(sctx, end)
	log.Info("request done", "total_ms", end.Timings.TotalMS, "stream", r.Stream)
}

// pump reads the backend body and forwards it in batched chunk frames.
func (s *session) pump(sctx, rctx context.Context, rid, alias string, body io.Reader) (*proto.Usage, time.Duration, error) {
	type piece struct {
		b   []byte
		err error
	}
	pieces := make(chan piece, 64)
	go func() {
		defer close(pieces)
		buf := make([]byte, 16<<10)
		for {
			n, err := body.Read(buf)
			if n > 0 {
				select {
				case pieces <- piece{b: append([]byte(nil), buf[:n]...)}:
				case <-rctx.Done():
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					select {
					case pieces <- piece{err: err}:
					case <-rctx.Done():
					}
				}
				return
			}
		}
	}()

	var (
		us      backend.UsageScanner
		rw      = backend.NewModelRewriter(alias)
		pending []byte
		seq     int
		t0      = time.Now()
		ttft    = time.Duration(-1)
		timer   *time.Timer
		timerC  <-chan time.Time
	)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		seq++
		err := s.send(sctx, proto.Chunk{Type: proto.TChunk, RID: rid, Seq: seq, Data: string(pending)})
		pending = pending[:0]
		return err
	}
	for {
		select {
		case <-rctx.Done():
			return nil, ttft, rctx.Err()
		case <-timerC:
			timerC = nil
			if err := flush(); err != nil {
				return nil, ttft, err
			}
		case p, ok := <-pieces:
			if !ok {
				pending = append(pending, rw.Flush()...)
				if err := flush(); err != nil {
					return nil, ttft, err
				}
				us.Flush()
				return us.Usage, ttft, nil
			}
			if p.err != nil {
				_ = flush()
				return nil, ttft, p.err
			}
			if ttft < 0 {
				ttft = time.Since(t0)
			}
			us.Write(p.b)
			pending = append(pending, rw.Write(p.b)...)
			if len(pending) >= s.c.cfg.FlushBytes {
				if err := flush(); err != nil {
					return nil, ttft, err
				}
			} else if timerC == nil {
				if timer == nil {
					timer = time.NewTimer(s.c.cfg.FlushInterval)
				} else {
					timer.Reset(s.c.cfg.FlushInterval)
				}
				timerC = timer.C
			}
		}
	}
}

func upstreamMessage(b []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		return truncate(e.Error.Message, 512)
	}
	return "backend rejected the request"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (c *Client) encPub() string {
	if c.cfg.EncKey == nil {
		return ""
	}
	return keybox.PublicKey(c.cfg.EncKey)
}

func (c *Client) keyStore() *keybox.Store {
	if c.cfg.Keys != nil {
		return c.cfg.Keys
	}
	return keybox.Default
}

// keysLoop asks for this machine's assigned provider keys now and then
// every KeysRefresh.
func (s *session) keysLoop(ctx context.Context) error {
	t := time.NewTicker(s.c.cfg.KeysRefresh)
	defer t.Stop()
	for {
		if err := s.send(ctx, proto.KeysGet{Type: proto.TKeysGet}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// storeKeys opens each envelope with this machine's private key and replaces
// the in-memory set. Envelopes that don't open are skipped (and logged by
// label only); keys never touch disk or logs.
func (c *Client) storeKeys(in []proto.DeliveredKey) {
	if c.cfg.EncKey == nil {
		return
	}
	if len(in) > 50 {
		in = in[:50]
	}
	out := make([]keybox.Key, 0, len(in))
	for _, d := range in {
		secret, err := keybox.Open(c.cfg.EncKey, c.cfg.NodeID, d.ID, d.Envelope)
		if err != nil {
			c.log.Warn("provider key didn't open on this machine", "label", d.Label, "err", err)
			continue
		}
		out = append(out, keybox.NewKey(d.ID, d.Provider, d.Label, d.BaseURL, secret))
	}
	st := c.keyStore()
	before := strings.Join(st.Labels(), ",")
	st.Replace(out)
	if after := strings.Join(st.Labels(), ","); after != before || !c.keysLogged.Swap(true) {
		c.log.Info("provider keys assigned to this machine", "count", len(out), "labels", after)
	}
}
