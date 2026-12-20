package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kardianos/service"

	"github.com/stark-shark/nodovi-agent/internal/enroll"
	"github.com/stark-shark/nodovi-agent/internal/home"
)

// Background service management:
//
//	nodovi service install [--system] [flags]   enroll if needed, install and start
//	nodovi service uninstall|start|stop|restart|status [--system]
//
// By default macOS and Linux install a per-user service (LaunchAgent /
// systemd --user, no sudo). --system installs a machine-wide service that
// starts at boot and runs as the invoking user (via sudo). Windows always uses
// a machine service (LocalSystem) that uses the installing user's data folder.

const serviceName = "nodovi"

func serviceConfig(system bool, args []string) *service.Config {
	cfg := &service.Config{
		Name:        serviceName,
		DisplayName: "Nodovi agent",
		Description: "Connects this machine's local AI models to Nodovi (outbound only).",
		Arguments:   args,
		Option: service.KeyValue{
			"Restart":   "always", // systemd
			"KeepAlive": true,     // launchd
			"RunAtLoad": true,     // launchd
			// Windows: restart after a crash, and after an agent update
			// (the agent exits so the new program starts).
			"OnFailure":              "restart",
			"OnFailureDelayDuration": "5s",
		},
	}
	if runtime.GOOS == "windows" {
		// The Windows service runs as LocalSystem, whose config dir is the
		// system profile. Point it at the installing user's data folder so it
		// finds the same llama.cpp, models, machine setup and local panel state.
		if d := home.Dir(); d != "" {
			cfg.EnvVars = map[string]string{home.Env: d}
		}
	} else {
		if system {
			if u := os.Getenv("SUDO_USER"); u != "" && u != "root" {
				cfg.UserName = u // don't run inference plumbing as root
			}
		} else {
			cfg.Option["UserService"] = true
		}
	}
	return cfg
}

// defaultLogFile is where the service logs on platforms without a journal.
func defaultLogFile() string {
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "Nodovi", "agent.log")
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, "Library", "Logs", "Nodovi", "agent.log")
		}
	}
	return "" // Linux: stderr goes to the systemd journal
}

func abs(p string) string {
	if p == "" {
		return p
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// serviceArgs are the arguments the service manager will run us with.
func serviceArgs(c *common, logFile string) []string {
	args := []string{
		"up", "--service",
		"--api", *c.apiURL,
		"--credentials", abs(*c.creds),
		"--backend", *c.backend,
		"--max-concurrency", strconv.Itoa(*c.maxConc),
	}
	if *c.policy != "" {
		args = append(args, "--policy", abs(*c.policy))
	}
	if *c.allowLAN {
		args = append(args, "--allow-lan")
	}
	if *c.noHostname {
		args = append(args, "--no-hostname")
	}
	if logFile != "" {
		args = append(args, "--log-file", logFile)
	}
	return args
}

func serviceCmd(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: nodovi service install|uninstall|start|stop|restart|status [--system]")
		return 2
	}
	action, rest := args[0], args[1:]
	fs := flag.NewFlagSet("service "+action, flag.ExitOnError)
	c := commonFlags(fs)
	system := fs.Bool("system", false, "machine-wide service that starts at boot (needs sudo on macOS/Linux)")
	logFile := fs.String("log-file", defaultLogFile(), "log file for the service (empty = stderr/journal)")
	dryRun := fs.Bool("dry-run", false, "print what would be installed and exit")
	_ = fs.Parse(rest)

	cfg := serviceConfig(*system, serviceArgs(c, *logFile))
	s, err := service.New(noopProgram{}, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "service:", err)
		return 1
	}

	switch action {
	case "install":
		if *dryRun {
			fmt.Printf("platform: %s\nname: %s\nuser service: %v\nuser: %q\nenv: %v\ncommand: %s %s\n",
				s.Platform(), cfg.Name, cfg.Option["UserService"] == true, cfg.UserName, cfg.EnvVars, exePath(), strings.Join(cfg.Arguments, " "))
			return 0
		}
		// Enroll first (interactive) so the service never has to.
		if _, err := enroll.Load(*c.creds); errors.Is(err, enroll.ErrNoCredentials) {
			fmt.Println("This machine isn't connected yet. Let's do that first.")
			if code := enrollInteractive(c); code != 0 {
				return code
			}
		} else if err != nil {
			fmt.Fprintln(os.Stderr, "reading credentials:", err)
			return 1
		}
		if err := s.Install(); err != nil {
			fmt.Fprintln(os.Stderr, "install failed:", err)
			if !*system && runtime.GOOS == "linux" {
				fmt.Fprintln(os.Stderr, "If systemd user services aren't available, try: sudo nodovi service install --system")
			}
			return 1
		}
		if err := s.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "installed, but start failed:", err)
			return 1
		}
		fmt.Println("Nodovi is running in the background and will restart automatically.")
		if !*system && runtime.GOOS == "linux" {
			fmt.Println("To keep it running when you're logged out: sudo loginctl enable-linger " + os.Getenv("USER"))
		}
		if *logFile != "" {
			fmt.Println("Logs:", *logFile)
		} else if runtime.GOOS == "linux" {
			if *system {
				fmt.Println("Logs: journalctl -u nodovi -f")
			} else {
				fmt.Println("Logs: journalctl --user -u nodovi -f")
			}
		}
		return 0
	case "uninstall":
		_ = s.Stop()
		if err := s.Uninstall(); err != nil {
			fmt.Fprintln(os.Stderr, "uninstall failed:", err)
			return 1
		}
		fmt.Println("Service removed. Credentials were kept; run `nodovi logout` to remove them.")
		return 0
	case "start", "stop", "restart":
		if err := service.Control(s, action); err != nil {
			fmt.Fprintln(os.Stderr, action+" failed:", err)
			return 1
		}
		return 0
	case "status":
		st, err := s.Status()
		if errors.Is(err, service.ErrNotInstalled) {
			fmt.Println("not installed")
			return 1
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(map[service.Status]string{service.StatusRunning: "running", service.StatusStopped: "stopped"}[st])
		return 0
	default:
		fmt.Fprintln(os.Stderr, "unknown service action:", action)
		return 2
	}
}

func exePath() string {
	p, err := os.Executable()
	if err != nil {
		return "nodovi"
	}
	return p
}

type noopProgram struct{}

func (noopProgram) Start(service.Service) error { return nil }
func (noopProgram) Stop(service.Service) error  { return nil }

// agentProgram runs the agent under a service manager (Windows SCM needs this;
// systemd/launchd just run it and send SIGTERM).
type agentProgram struct {
	run    func(ctx context.Context) int
	cancel context.CancelFunc
	done   chan int
}

func (p *agentProgram) Start(service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan int, 1)
	go func() { p.done <- p.run(ctx) }()
	return nil
}

func (p *agentProgram) Stop(service.Service) error {
	if p.cancel != nil {
		p.cancel()
		select {
		case <-p.done: // in-flight requests drained
		case <-time.After(40 * time.Second):
		}
	}
	return nil
}

func runAsService(run func(ctx context.Context) int) int {
	prg := &agentProgram{run: run}
	s, err := service.New(prg, &service.Config{Name: serviceName})
	if err != nil {
		fmt.Fprintln(os.Stderr, "service:", err)
		return 1
	}
	if err := s.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "service:", err)
		return 1
	}
	return 0
}

// openLog returns a writer for --log-file, rotating once at 10 MB.
func openLog(path string) (io.Writer, error) {
	if path == "" {
		return os.Stderr, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > 10<<20 {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

func newLogger(verbose bool, w io.Writer) *slog.Logger {
	lvl := slog.LevelInfo
	if verbose {
		lvl = slog.LevelDebug
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl}))
}
