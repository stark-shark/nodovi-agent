package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// Fleet management: an admin asks this machine to load, unload or delete a
// model. Allowed unless the owner set remote_management to "off"; load and
// unload need llama.cpp in router mode. Load/unload accept only ids from the
// backend's own list, and delete only a plain model name inside the models
// folder, so a request can never name a path or a URL.

const maxCtlConcurrent = 2

// ModelController is implemented by backends that can load/unload models.
type ModelController interface {
	CanControlModels() bool
	LoadModel(ctx context.Context, id string) error
	UnloadModel(ctx context.Context, id string) error
}

// controls lists the remote controls this machine currently allows.
func (s *session) controls() []string {
	mc, ok := s.c.backend.(ModelController)
	if ok && s.c.cfg.Policy.Get().RemoteModels() && mc.CanControlModels() {
		return []string{proto.ControlModels}
	}
	return nil
}

func (s *session) acceptModelCtl(ctx context.Context, r proto.Req) {
	reject := func(code, msg string, status int) {
		_ = s.send(ctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: msg, Status: status})
	}
	var body proto.ModelCtl
	if err := json.Unmarshal(r.Body, &body); err != nil || body.Model == "" || len(body.Model) > 200 {
		reject(proto.ErrBadRequest, "invalid "+r.Op+" request", 400)
		return
	}
	veto := s.c.cfg.Policy.Get()
	mc, ok := s.c.backend.(ModelController)
	if !veto.RemoteModels() {
		reject(proto.ErrPolicyDenied, "this machine's owner has turned off remote management", 403)
		return
	}
	if r.Op == proto.OpModelDelete {
		if s.c.cfg.Manager == nil {
			reject(proto.ErrOpNotAllowed, "this machine's agent doesn't manage a models folder", 400)
			return
		}
	} else if !ok || !mc.CanControlModels() {
		reject(proto.ErrOpNotAllowed, "this machine's model server can't load or unload models (needs llama-server in router mode)", 400)
		return
	}
	if !veto.ModelAllowed(body.Model) {
		reject(proto.ErrPolicyDenied, "the model isn't allowed on this machine", 403)
		return
	}
	if r.Op == proto.OpModelDelete {
		s.runCtl(ctx, r, func(rctx context.Context) { s.handleDelete(ctx, rctx, r, mc, body.Model) })
		return
	}
	if r.Op == proto.OpModelLoad {
		if ok, why := veto.Serving(time.Now()); !ok {
			reject(proto.ErrBackendUnavailable, "node unavailable: "+why, 503)
			return
		}
	}
	s.runCtl(ctx, r, func(rctx context.Context) { s.handleModelCtl(ctx, rctx, r, mc, body.Model) })
}

// runCtl tracks a model action like a request (cancellable, limited to
// maxCtlConcurrent at once) and runs it in the background.
func (s *session) runCtl(ctx context.Context, r proto.Req, fn func(rctx context.Context)) {
	reject := func(code, msg string, status int) {
		_ = s.send(ctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: msg, Status: status})
	}
	deadline := time.Duration(r.DeadlineMS) * time.Millisecond
	if deadline <= 0 || deadline > s.c.cfg.MaxDeadline {
		deadline = s.c.cfg.MaxDeadline
	}

	s.mu.Lock()
	if s.ctlReqs >= maxCtlConcurrent {
		s.mu.Unlock()
		reject(proto.ErrOverloaded, "another model change is in progress on this machine", 429)
		return
	}
	if _, dup := s.reqs[r.RID]; dup {
		s.mu.Unlock()
		return
	}
	rctx, cancel := context.WithTimeout(ctx, deadline)
	s.reqs[r.RID] = cancel
	s.ctlReqs++
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.ctlReqs--
			s.mu.Unlock()
			s.finish(r.RID)
		}()
		fn(rctx)
	}()
}

func (s *session) handleModelCtl(sctx, rctx context.Context, r proto.Req, mc ModelController, id string) {
	t0 := time.Now()
	log := s.c.log.With("rid", r.RID, "op", r.Op, "model", id)
	fail := func(code, msg string, status int, retryable bool) {
		_ = s.send(sctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: msg, Status: status, Retryable: retryable})
		log.Warn("model change failed", "code", code)
	}
	mctx, cancel := context.WithTimeout(rctx, 10*time.Second)
	models, err := s.c.backend.Models(mctx)
	cancel()
	if err != nil {
		fail(proto.ErrBackendUnavailable, "the model server isn't answering", 503, true)
		return
	}
	if !slices.ContainsFunc(models, func(m proto.Model) bool { return m.ID == id }) {
		fail(proto.ErrModelNotFound, "no model named "+strconv.Quote(id)+" on this machine", 404, false)
		return
	}
	if r.Op == proto.OpModelLoad {
		err = mc.LoadModel(rctx, id)
	} else {
		err = mc.UnloadModel(rctx, id)
	}
	// Watch the model list closely for a while: loading can finish later.
	s.fastUntil.Store(time.Now().Add(2 * time.Minute).UnixMilli())
	select {
	case s.kick <- struct{}{}:
	default:
	}
	switch {
	case errors.Is(rctx.Err(), context.DeadlineExceeded):
		fail(proto.ErrTimeout, "the model server didn't answer in time", 504, true)
		return
	case errors.Is(rctx.Err(), context.Canceled):
		return
	case err != nil:
		msg := err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
		fail(proto.ErrBackend, msg, 502, false)
		return
	}
	if err := s.send(sctx, proto.Start{Type: proto.TStart, RID: r.RID, Status: 200, ContentType: "application/json"}); err != nil {
		return
	}
	_ = s.send(sctx, proto.Chunk{Type: proto.TChunk, RID: r.RID, Seq: 1, Data: `{"ok":true}`})
	_ = s.send(sctx, proto.End{Type: proto.TEnd, RID: r.RID, Timings: proto.Timings{TotalMS: time.Since(t0).Milliseconds()}})
	log.Info("model change requested", "ms", time.Since(t0).Milliseconds())
}

// handleDelete unloads the model if it's loaded, then removes its files.
func (s *session) handleDelete(sctx, rctx context.Context, r proto.Req, mc ModelController, id string) {
	t0 := time.Now()
	if mc != nil && mc.CanControlModels() {
		uctx, cancel := context.WithTimeout(rctx, 30*time.Second)
		_ = mc.UnloadModel(uctx, id) // fine if it wasn't loaded
		cancel()
	}
	if err := s.c.cfg.Manager.Delete(id, manage.FromDashboard); err != nil {
		code, status := proto.ErrBackend, 400
		if strings.HasPrefix(err.Error(), "no model named") {
			code, status = proto.ErrModelNotFound, 404
		}
		_ = s.send(sctx, proto.Error{Type: proto.TError, RID: r.RID, Code: code, Message: err.Error(), Status: status})
		return
	}
	s.fastUntil.Store(time.Now().Add(time.Minute).UnixMilli())
	select {
	case s.kick <- struct{}{}:
	default:
	}
	if err := s.send(sctx, proto.Start{Type: proto.TStart, RID: r.RID, Status: 200, ContentType: "application/json"}); err != nil {
		return
	}
	_ = s.send(sctx, proto.Chunk{Type: proto.TChunk, RID: r.RID, Seq: 1, Data: `{"ok":true}`})
	_ = s.send(sctx, proto.End{Type: proto.TEnd, RID: r.RID, Timings: proto.Timings{TotalMS: time.Since(t0).Milliseconds()}})
}
