// Command nodovi is the Nodovi endpoint agent: it dials out to the relay and
// serves allowlisted inference requests from a local llama.cpp server.
//
//	nodovi up        connect this machine (first run: device-code approval in the dashboard)
//	nodovi run       connect with explicit credentials from the environment (scripted installs)
//	nodovi status    show which account/machine this agent is linked to
//	nodovi logout    forget this machine's credentials
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/backend"
	"github.com/stark-shark/nodovi-agent/internal/enroll"
	"github.com/stark-shark/nodovi-agent/internal/policy"
	"github.com/stark-shark/nodovi-agent/internal/proto"
	"github.com/stark-shark/nodovi-agent/internal/relay"
)

var version = "0.0.0-dev"

const defaultAPI = "https://api.nodovi.com"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "up":
		os.Exit(up(args))
	case "run":
		os.Exit(run(args))
	case "status":
		os.Exit(status(args))
	case "logout":
		os.Exit(logout(args))
	case "service":
		os.Exit(serviceCmd(args))
	case "version", "--version", "-v":
		fmt.Println(version)
	case "help", "--help", "-h":
		usage()
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `Nodovi agent `+version+`

Usage:
  nodovi up       Connect this machine. The first run shows a code to approve
                     in your dashboard; later runs reconnect automatically.
  nodovi run      Connect using NODOVI_NODE_TOKEN (scripted installs).
  nodovi status   Show which machine this agent is linked to.
  nodovi logout   Forget this machine's credentials.
  nodovi service install [--system]
                     Run in the background and start automatically
                     (also: uninstall, start, stop, restart, status).

Run "nodovi <command> -h" for flags.`)
}

// ---- shared flags ------------------------------------------------------------

type common struct {
	backend    *string
	allowLAN   *bool
	maxConc    *int
	policy     *string
	verbose    *bool
	creds      *string
	apiURL     *string
	noHostname *bool
}

func commonFlags(fs *flag.FlagSet) *common {
	return &common{
		backend:    fs.String("backend", envOr("NODOVI_BACKEND", "http://127.0.0.1:8080"), "llama-server base URL (loopback by default)"),
		allowLAN:   fs.Bool("allow-lan", false, "allow a private-network backend address"),
		maxConc:    fs.Int("max-concurrency", 1, "max simultaneous requests (local veto; the cloud can only lower it)"),
		policy:     fs.String("policy", envOr("NODOVI_POLICY", defaultPolicyPath()), "owner policy file (JSON); missing file = no extra limits"),
		verbose:    fs.Bool("v", false, "debug logging"),
		creds:      fs.String("credentials", envOr("NODOVI_CREDENTIALS", enroll.DefaultPath()), "where this machine's credentials are stored"),
		apiURL:     fs.String("api", envOr("NODOVI_API", defaultAPI), "Nodovi API base URL"),
		noHostname: fs.Bool("no-hostname", false, "don't show this computer's hostname in the dashboard"),
	}
}

func logger(verbose bool) *slog.Logger { return newLogger(verbose, os.Stderr) }

func hw(noHostname bool) *proto.HW {
	h := &proto.HW{OS: runtime.GOOS, Arch: runtime.GOARCH}
	if !noHostname {
		if name, err := os.Hostname(); err == nil {
			h.Hostname = name
		}
	}
	return h
}

// ---- up ----------------------------------------------------------------------

func up(args []string) int {
	fs := flag.NewFlagSet("up", flag.ExitOnError)
	c := commonFlags(fs)
	reenroll := fs.Bool("reenroll", false, "discard saved credentials and connect again")
	asService := fs.Bool("service", false, "run under a service manager (no interactive enrollment)")
	logFile := fs.String("log-file", "", "write logs to this file instead of stderr")
	_ = fs.Parse(args)

	w, err := openLog(*logFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "log file:", err)
		return 1
	}
	log := newLogger(*c.verbose, w)
	if *c.creds == "" {
		log.Error("cannot determine a config directory; pass --credentials")
		return 2
	}

	if *asService {
		creds, err := enroll.Load(*c.creds)
		if err != nil {
			log.Error("service cannot start without credentials; run `nodovi up` interactively first", "err", err)
			return 1
		}
		return runAsService(func(ctx context.Context) int { return serveCreds(ctx, log, c, creds) })
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	creds, err := enroll.Load(*c.creds)
	if *reenroll || errors.Is(err, enroll.ErrNoCredentials) {
		if code := enrollWith(ctx, c); code != 0 {
			return code
		}
		if creds, err = enroll.Load(*c.creds); err != nil {
			log.Error("reading credentials", "err", err)
			return 1
		}
	} else if err != nil {
		log.Error("reading credentials", "err", err, "hint", "run `nodovi up --reenroll`")
		return 1
	}
	return serveCreds(ctx, log, c, creds)
}

func serveCreds(ctx context.Context, log *slog.Logger, c *common, creds *enroll.Credentials) int {
	api, err := enroll.ValidateAPIURL(creds.APIURL)
	if err != nil {
		log.Error("saved api url invalid", "err", err)
		return 1
	}
	return serve(ctx, log, c, enroll.RelayURL(api), creds.NodeID, creds.NodeToken)
}

// enrollInteractive runs device-code enrollment with Ctrl-C handling.
func enrollInteractive(c *common) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return enrollWith(ctx, c)
}

func enrollWith(ctx context.Context, c *common) int {
	api, err := enroll.ValidateAPIURL(*c.apiURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid api url:", err)
		return 2
	}
	h := hw(*c.noHostname)
	info := map[string]string{"os": h.OS, "arch": h.Arch, "version": version}
	if h.Hostname != "" {
		info["hostname"] = h.Hostname
	}
	ec := &enroll.Client{API: api, Out: os.Stdout}
	creds, err := ec.Enroll(ctx, info)
	if err != nil {
		if ctx.Err() != nil {
			return 130
		}
		fmt.Fprintln(os.Stderr, "Could not connect this machine:", err)
		return 1
	}
	if err := enroll.Save(*c.creds, creds); err != nil {
		fmt.Fprintln(os.Stderr, "saving credentials:", err)
		return 1
	}
	fmt.Printf("  Connected. Credentials saved to %s\n\n", *c.creds)
	return 0
}

// ---- run (explicit credentials) ------------------------------------------------

func run(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	c := commonFlags(fs)
	relayURL := fs.String("relay", envOr("NODOVI_RELAY", ""), "relay URL, e.g. wss://api.nodovi.com/agent/connect")
	nodeID := fs.String("node", envOr("NODOVI_NODE_ID", ""), "node id")
	_ = fs.Parse(args)
	log := logger(*c.verbose)

	token := os.Getenv("NODOVI_NODE_TOKEN")
	if *relayURL == "" || *nodeID == "" || token == "" {
		log.Error("--relay, --node and NODOVI_NODE_TOKEN are required (or use `nodovi up`)")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, log, c, *relayURL, *nodeID, token)
}

func serve(ctx context.Context, log *slog.Logger, c *common, relayURL, nodeID, token string) int {
	if err := relay.ValidateRelayURL(relayURL); err != nil {
		log.Error("invalid relay url", "err", err)
		return 2
	}
	bu, err := policy.ValidateBackendURL(*c.backend, *c.allowLAN)
	if err != nil {
		log.Error("invalid backend", "err", err)
		return 2
	}
	pol, err := policy.NewStore(*c.policy, log)
	if err != nil {
		log.Error("invalid local policy", "err", err)
		return 2
	}
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go pol.Watch(stopWatch, 2*time.Second)

	b := backend.NewLlamaCpp(bu, os.Getenv("NODOVI_BACKEND_KEY"))
	cl := relay.New(relay.Config{
		RelayURL:       relayURL,
		NodeID:         nodeID,
		Token:          token,
		AgentVersion:   version,
		MaxConcurrency: *c.maxConc,
		Policy:         pol,
		HW:             hw(*c.noHostname),
	}, b, log)

	log.Info("nodovi agent starting", "version", version, "node", nodeID, "backend", bu.String(), "policy", *c.policy)
	if err := cl.Run(ctx); err != nil {
		log.Error("agent stopped", "err", err)
		return 1
	}
	log.Info("agent stopped")
	return 0
}

// ---- status / logout -----------------------------------------------------------

func status(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	path := fs.String("credentials", envOr("NODOVI_CREDENTIALS", enroll.DefaultPath()), "credentials file")
	_ = fs.Parse(args)
	creds, err := enroll.Load(*path)
	if errors.Is(err, enroll.ErrNoCredentials) {
		fmt.Println("Not connected. Run `nodovi up`.")
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Machine:   %s\nAPI:       %s\nConnected: %s\nFile:      %s\n", creds.NodeID, creds.APIURL, creds.CreatedAt.Format(time.RFC1123), *path)
	return 0
}

func logout(args []string) int {
	fs := flag.NewFlagSet("logout", flag.ExitOnError)
	path := fs.String("credentials", envOr("NODOVI_CREDENTIALS", enroll.DefaultPath()), "credentials file")
	_ = fs.Parse(args)
	if err := enroll.Remove(*path); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("Credentials removed. To revoke this machine everywhere, also revoke it in the dashboard.")
	return 0
}

func defaultPolicyPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "nodovi", "policy.json")
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
