package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kardianos/service"
	"github.com/stark-shark/nodovi-agent/internal/home"
	"github.com/stark-shark/nodovi-agent/internal/policy"
	"github.com/stark-shark/nodovi-agent/internal/selfupdate"
)

const latestAPI = "https://api.github.com/repos/stark-shark/nodovi-agent/releases/latest"

// exitRestart is the exit code under a service manager after an update:
// systemd (Restart=always) and launchd (KeepAlive) start the agent again, and
// Windows treats it as a failure (recovery: restart).
const exitRestart = 75

// relaunch is set when the agent should start again in this terminal after
// the current command returns (it updated or rolled back itself).
var relaunch atomic.Bool

func updateMarker() string { return home.Path("update.json") }

// latestVersion asks GitHub for the newest agent release ("0.1.5").
func latestVersion(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, latestAPI, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub: %s", res.Status)
	}
	var body struct {
		Tag string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return "", err
	}
	v := strings.TrimPrefix(body.Tag, "v")
	if !selfupdate.ValidVersion(v) {
		return "", fmt.Errorf("unexpected release tag %q", body.Tag)
	}
	return v, nil
}

// updater handles update requests from the relay while the agent runs.
type updater struct {
	log     *slog.Logger
	pol     *policy.Store
	cancel  context.CancelFunc
	mu      sync.Mutex
	busy    bool
	restart atomic.Bool
	pending atomic.Bool
	timer   *time.Timer
}

// boot runs at start: counts starts of an unconfirmed update, rolls back if
// it keeps failing, and arms the "must reconnect within" timer.
func (u *updater) boot() (rolledBack bool) {
	pending, rollback := selfupdate.Boot(updateMarker(), version)
	if rollback {
		u.rollback("version " + version + " kept failing to start")
		return true
	}
	if pending {
		u.pending.Store(true)
		u.log.Info("running a new agent version; waiting for it to reach the relay", "version", version)
		u.timer = time.AfterFunc(selfupdate.ConfirmWithin, func() {
			if u.pending.Load() {
				u.rollback("version " + version + " couldn't reach the relay within " + selfupdate.ConfirmWithin.String())
				u.cancel()
			}
		})
	}
	return false
}

// connected confirms a pending update.
func (u *updater) connected() {
	if u.pending.CompareAndSwap(true, false) {
		if u.timer != nil {
			u.timer.Stop()
		}
		selfupdate.Confirm(updateMarker())
		u.log.Info("agent update confirmed", "version", version)
	}
}

func (u *updater) rollback(why string) {
	m := selfupdate.Pending(updateMarker())
	if err := selfupdate.Rollback(exePath()); err != nil {
		u.log.Error("couldn't roll back the agent update", "why", why, "err", err)
		selfupdate.Confirm(updateMarker()) // stop counting; stay on this version
		return
	}
	from := ""
	if m != nil {
		from = m.From
	}
	u.log.Warn("rolled back the agent update", "why", why, "to", from)
	selfupdate.Confirm(updateMarker())
	u.restart.Store(true)
}

// request installs version and stops the agent so it can restart on it.
func (u *updater) request(v string) {
	if !u.pol.Get().AllowsRemoteUpdate() {
		u.log.Warn("the dashboard asked to update the agent; remote_update is off in the policy file", "version", v)
		return
	}
	if v == version || !selfupdate.ValidVersion(v) {
		return
	}
	u.mu.Lock()
	if u.busy {
		u.mu.Unlock()
		return
	}
	u.busy = true
	u.mu.Unlock()
	defer func() { u.mu.Lock(); u.busy = false; u.mu.Unlock() }()

	u.log.Info("updating the agent", "from", version, "to", v)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	exe := exePath()
	nb, err := selfupdate.Download(ctx, v, exe)
	if err != nil {
		u.log.Error("agent update failed; staying on this version", "to", v, "err", err)
		return
	}
	if err := selfupdate.MarkPending(updateMarker(), version, v); err != nil {
		u.log.Error("agent update failed; staying on this version", "to", v, "err", err)
		_ = os.Remove(nb)
		return
	}
	if err := selfupdate.Install(exe, nb); err != nil {
		u.log.Error("agent update failed; staying on this version", "to", v, "err", err)
		selfupdate.Confirm(updateMarker())
		_ = os.Remove(nb)
		return
	}
	u.log.Info("agent updated; restarting", "version", v)
	u.restart.Store(true)
	u.cancel()
}

// restartSelf starts the (new) program again. In a terminal, main relaunches
// it after the command returns; under a service manager the process exits
// so the manager starts it again.
func restartSelf() int {
	if service.Interactive() {
		relaunch.Store(true)
		return 0
	}
	if runtime.GOOS == "windows" {
		// Services installed by older agents have no recovery action; start
		// the service again from a helper once this process is gone.
		_ = spawnDetached("cmd.exe", "/c", "ping -n 6 127.0.0.1 >nul & sc start "+serviceName)
	}
	os.Exit(exitRestart)
	return exitRestart
}

// afterCommand relaunches the agent in this terminal when it updated itself,
// and waits for it, so the terminal session carries on as before.
func afterCommand(code int) int {
	if !relaunch.Load() {
		return code
	}
	signal.Ignore(os.Interrupt) // Ctrl+C reaches the new process too; let it decide
	cmd := exec.Command(exePath(), os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "couldn't start the updated agent:", err)
		return 1
	}
	return 0
}

// updateCmd: `nodovi update [version]` and `nodovi update --rollback`.
func updateCmd(args []string) int {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	back := fs.Bool("rollback", false, "go back to the version before the last update")
	_ = fs.Parse(args)
	if *back {
		if err := selfupdate.Rollback(exePath()); err != nil {
			fmt.Fprintln(os.Stderr, "Couldn't roll back:", err)
			return 1
		}
		selfupdate.Confirm(updateMarker())
		fmt.Println("Rolled back. Restart the agent (or `nodovi service restart`) to run the previous version.")
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	v := strings.TrimPrefix(fs.Arg(0), "v")
	if v == "" {
		var err error
		if v, err = latestVersion(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Couldn't find the latest version:", err)
			return 1
		}
	}
	if v == version {
		fmt.Printf("Already on %s.\n", version)
		return 0
	}
	fmt.Printf("Updating %s -> %s…\n", version, v)
	exe := exePath()
	nb, err := selfupdate.Download(ctx, v, exe)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Update failed:", err)
		return 1
	}
	if err := selfupdate.Install(exe, nb); err != nil {
		_ = os.Remove(nb)
		fmt.Fprintln(os.Stderr, "Update failed:", err)
		return 1
	}
	fmt.Printf("Updated to %s. Restart the agent (or `nodovi service restart`) to run it. `nodovi update --rollback` goes back.\n", v)
	return 0
}
