package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/proto"
)

// configLoop asks for the machine setup saved in the dashboard on connect and
// every KeysRefresh (the relay also pushes it as soon as it changes), and
// sends config.status whenever the setup or a download changes.
func (s *session) configLoop(ctx context.Context) error {
	if err := s.send(ctx, proto.ConfigGet{Type: proto.TConfigGet}); err != nil {
		return err
	}
	if err := s.sendStatus(ctx); err != nil {
		return err
	}
	t := time.NewTicker(s.c.cfg.KeysRefresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if err := s.send(ctx, proto.ConfigGet{Type: proto.TConfigGet}); err != nil {
				return err
			}
		case <-s.c.statusKick:
			if err := s.sendStatus(ctx); err != nil {
				return err
			}
		}
	}
}

func (s *session) sendStatus(ctx context.Context) error {
	return s.send(ctx, proto.ConfigStatus{Type: proto.TConfigStatus, Status: s.c.cfg.Manager.Status()})
}

// applyConfig applies a setup pushed by the relay. Errors are reported in the
// next config.status, not here.
func (c *Client) applyConfig(raw json.RawMessage) {
	if c.cfg.Manager == nil || len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return
	}
	var cfg manage.Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		c.log.Warn("ignoring an invalid machine setup from the dashboard", "err", err)
		return
	}
	if err := c.cfg.Manager.Apply(cfg, manage.FromDashboard); err != nil {
		c.log.Warn("machine setup from the dashboard not applied", "err", err)
	}
	c.StatusChanged()
}
