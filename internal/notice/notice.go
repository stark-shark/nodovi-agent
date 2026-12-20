// Package notice keeps the last "deprovisioned" notice from the relay: this
// machine was removed from its organization, or the organization was
// suspended or scheduled for deletion. The agent writes it when the relay
// says so, and `nodovi status` and the local panel read it. It's a notice
// only: nothing on the machine runs because of it.
package notice

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/home"
)

// Reasons the relay sends.
const (
	Removed      = "removed"
	OrgSuspended = "org_suspended"
	OrgDeleted   = "org_deleted"
	Deleted      = "deleted" // deleted in the dashboard: the agent uninstalls itself (policy may veto)
)

// Notice is what the relay said, and when.
type Notice struct {
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// Valid reports whether r is a reason the relay sends.
func Valid(r string) bool {
	return r == Removed || r == OrgSuspended || r == OrgDeleted || r == Deleted
}

// Human is a plain explanation and what to do next. It never uses the
// relay's free text, so a notice can't put arbitrary words in the terminal.
func Human(reason string) string {
	switch reason {
	case OrgSuspended:
		return "This machine's organization was suspended, so Nodovi disconnected it. Contact the organization's owner or Nodovi support. The agent checks again every 15 minutes."
	case OrgDeleted:
		return "This machine's organization is scheduled for deletion, so Nodovi disconnected it. An owner can restore the organization in the dashboard (Settings, Danger zone). The agent checks again every 15 minutes."
	case Deleted:
		return "This machine was deleted from its Nodovi organization. Unless this machine's policy file turns off remote_uninstall, the agent uninstalled itself (models were kept). Run the installer again to add it back."
	default:
		return "This machine was removed from its Nodovi organization, so it was disconnected and won't reconnect. To use it again, run `nodovi logout` and then `nodovi up`."
	}
}

// DefaultPath is <config dir>/nodovi/deprovisioned.json (or under NODOVI_HOME).
func DefaultPath() string { return home.Path("deprovisioned.json") }

// Save writes the notice (an empty path does nothing).
func Save(path string, n Notice) error {
	if path == "" {
		return nil
	}
	if !Valid(n.Reason) {
		return errors.New("unknown deprovision reason")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(n)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Load reads the notice; nil when there is none (or it's unreadable).
func Load(path string) *Notice {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var n Notice
	if json.Unmarshal(b, &n) != nil || !Valid(n.Reason) {
		return nil
	}
	return &n
}

// Clear removes the notice (the machine connected again, or was set up anew).
func Clear(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}
