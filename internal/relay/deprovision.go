package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/notice"
)

// DeprovisionedError ends the reconnect loop: the relay said this machine
// was removed, or its organization suspended or scheduled for deletion.
type DeprovisionedError struct {
	Reason string
}

func (e *DeprovisionedError) Error() string {
	return "machine deprovisioned (" + e.Reason + "): " + notice.Human(e.Reason)
}

func newDeprovisioned(reason string) *DeprovisionedError {
	if !notice.Valid(reason) {
		reason = notice.Removed
	}
	return &DeprovisionedError{Reason: reason}
}

// refusal reads a refused WebSocket handshake ({"error":{"code":
// "machine_deprovisioned","reason":...}}); nil for any other failure.
func refusal(resp *http.Response) *DeprovisionedError {
	if resp == nil || resp.Body == nil || (resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden) {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	var body struct {
		Error struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &body) != nil || body.Error.Code != "machine_deprovisioned" {
		return nil
	}
	return newDeprovisioned(body.Error.Reason)
}

// deprovisioned logs the notice once per reason and saves it for `nodovi
// status` and the local panel.
func (c *Client) deprovisioned(e *DeprovisionedError) {
	if prev := notice.Load(c.cfg.NoticePath); prev != nil && prev.Reason == e.Reason && c.deprovLogged.Load() {
		return
	}
	c.deprovLogged.Store(true)
	c.log.Error(notice.Human(e.Reason), "reason", e.Reason)
	if err := notice.Save(c.cfg.NoticePath, notice.Notice{Reason: e.Reason, Message: notice.Human(e.Reason), At: time.Now().UTC()}); err != nil {
		c.log.Warn("couldn't save the disconnect notice", "err", err)
	}
}
