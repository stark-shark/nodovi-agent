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
	"crypto/ecdh"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/stark-shark/nodovi-agent/internal/backend"
	"github.com/stark-shark/nodovi-agent/internal/enroll"
	"github.com/stark-shark/nodovi-agent/internal/home"
	"github.com/stark-shark/nodovi-agent/internal/keybox"
	"github.com/stark-shark/nodovi-agent/internal/llama"
	"github.com/stark-shark/nodovi-agent/internal/local"
	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/notice"
	"github.com/stark-shark/nodovi-agent/internal/policy"
	"github.com/stark-shark/nodovi-agent/internal/proto"
	"github.com/stark-shark/nodovi-agent/internal/pull"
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
		os.Exit(afterCommand(up(args)))
	case "run":
		os.Exit(afterCommand(run(args)))
	case "update":
		os.Exit(updateCmd(args))
	case "status":
		os.Exit(status(args))
	case "logout":
		os.Exit(logout(args))
	case "service":
		os.Exit(serviceCmd(args))
	case "models":
		os.Exit(modelsCmd(args))
	case "settings":
		os.Exit(settingsCmd(args))
	case "open":
		os.Exit(openCmd(args))
	case "machine-key":
		os.Exit(machineKey())
	case "llama":
		os.Exit(llamaCmd(args))
	case "uninstall":
		os.Exit(uninstallCmd(args))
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
                     Set NODOVI_MACHINE_KEY (from "nodovi machine-key")
                     to receive provider keys assigned in the dashboard.
  nodovi status   Show which machine this agent is linked to.
  nodovi logout   Forget this machine's credentials.
  nodovi open     Open this machine's control panel in your browser
                     (models, downloads, llama.cpp settings).
  nodovi models add <file.gguf>
                     Serve a model (also: list, remove <name>, dir).
                     The agent runs llama.cpp for you; models load on
                     first request.
  nodovi models pull <owner/repo> <file.gguf>
                     Download a model from Hugging Face (checksum-verified).
  nodovi settings [set key=value ... | reset]
                     Show or change llama.cpp's settings (context size,
                     GPU layers, parallel requests, ...).
  nodovi llama [use <path> | use bundled]
                     Show which llama-server the agent runs, or switch
                     between the installer's copy and your own.
  nodovi service install [--system]
                     Run in the background and start automatically
                     (also: uninstall, start, stop, restart, status).
  nodovi update [version | --rollback]
                     Update this agent (latest version by default), or go
                     back to the version before the last update.
  nodovi uninstall [--keep-models]
                     Remove Nodovi from this computer: service, credentials,
                     llama.cpp, models, settings and the program itself.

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
	llamaMode  *string
	modelsDir  *string
	machine    *string
	panel      *bool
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
		llamaMode:  fs.String("llama", envOr("NODOVI_LLAMA", "auto"), "run llama-server for you: auto (when nothing is listening on --backend), on, or off"),
		modelsDir:  fs.String("models-dir", envOr("NODOVI_MODELS_DIR", llama.DefaultModelsDir()), "folder of .gguf models the managed llama-server serves"),
		machine:    fs.String("machine-config", envOr("NODOVI_MACHINE_CONFIG", manage.DefaultPath()), "where this machine's model setup is saved"),
		panel:      fs.Bool("panel", envOr("NODOVI_PANEL", "1") != "0", "serve the local control panel (nodovi open) on 127.0.0.1"),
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

// withGPU adds the GPU name and memory llama.cpp reports. It asks the
// llama-server the agent runs, or the one it would run, so it also works
// with an external backend as long as llama.cpp is installed.
func withGPU(ctx context.Context, h *proto.HW, sup *llama.Supervisor, preferred string) *proto.HW {
	bin := ""
	if sup != nil {
		bin = sup.Bin
	} else if b, err := llama.FindServer(llama.DataDir(), preferred); err == nil {
		bin = b
	}
	h.GPU, h.VRAMMB = llama.Summary(llama.ListDevices(ctx, bin))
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
	// Machines enrolled before provider-key delivery get a key pair now.
	if creds.EncKey == "" {
		k, err := keybox.NewPrivateKey()
		if err == nil {
			creds.EncKey = k
			if err := enroll.Save(*c.creds, creds); err != nil {
				log.Warn("couldn't save this machine's key pair; provider keys won't be delivered", "err", err)
				creds.EncKey = ""
			}
		}
	}
	var enc *ecdh.PrivateKey
	if creds.EncKey != "" {
		if enc, err = keybox.ParsePrivateKey(creds.EncKey); err != nil {
			log.Warn("saved machine key is invalid; provider keys won't be delivered (run `nodovi up --reenroll` to fix)")
			enc = nil
		}
	}
	return serve(ctx, log, c, enroll.RelayURL(api), creds.NodeID, creds.NodeToken, enc)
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
	// The machine's key pair for provider-key delivery: the public half goes
	// with the enrollment, the private half stays in the credentials file.
	encKey, err := keybox.NewPrivateKey()
	if err != nil {
		fmt.Fprintln(os.Stderr, "making this machine's key pair:", err)
		return 1
	}
	if k, err := keybox.ParsePrivateKey(encKey); err == nil {
		info["enc_key"] = keybox.PublicKey(k)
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
	creds.EncKey = encKey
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
	// Provider-key delivery needs a stable key pair; with explicit
	// credentials it comes from NODOVI_MACHINE_KEY (off when unset).
	var enc *ecdh.PrivateKey
	if mk := os.Getenv("NODOVI_MACHINE_KEY"); mk != "" {
		k, err := keybox.ParsePrivateKey(mk)
		if err != nil {
			log.Error("NODOVI_MACHINE_KEY is invalid (make one with `nodovi machine-key`)")
			return 2
		}
		enc = k
	}
	return serve(ctx, log, c, *relayURL, *nodeID, token, enc)
}

func serve(ctx context.Context, log *slog.Logger, c *common, relayURL, nodeID, token string, enc *ecdh.PrivateKey) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	uninstallAfter := false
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

	upd := &updater{log: log, pol: pol, cancel: cancel}
	if upd.boot() {
		return restartSelf() // rolled back to the previous version
	}

	sup, code := startLlama(ctx, log, c, bu.Hostname(), bu.Port(), pol.Get().LlamaServer)
	if code != 0 {
		return code
	}
	// The machine's model setup (llama.cpp settings, downloads), saved so the
	// agent comes back with it after a restart.
	puller := &pull.Puller{Dir: *c.modelsDir, Log: log, FreeSpace: pull.Free, API: hfEndpoint(log)}
	mgr := &manage.Manager{Path: *c.machine, ModelsDir: *c.modelsDir, Sup: sup, Puller: puller, Log: log,
		Remote: func() bool { return pol.Get().RemoteModels() }}
	if err := mgr.Load(); err != nil {
		log.Warn("saved machine setup ignored", "err", err)
	}
	if sup != nil {
		go sup.Run(ctx)
	}
	go puller.Run(ctx)

	b := backend.NewLlamaCpp(bu, os.Getenv("NODOVI_BACKEND_KEY"))
	cl := relay.New(relay.Config{
		RelayURL:       relayURL,
		NodeID:         nodeID,
		Token:          token,
		AgentVersion:   version,
		MaxConcurrency: *c.maxConc,
		Policy:         pol,
		HW:             withGPU(ctx, hw(*c.noHostname), sup, pol.Get().LlamaServer),
		EncKey:         enc,
		Manager:        mgr,
		NoticePath:     notice.DefaultPath(),
		// Deleted in the dashboard: stop, then hand off to the built-in
		// uninstall (models kept) unless the local policy says no.
		OnDeleted: func() {
			if !pol.Get().AllowsRemoteUninstall() {
				log.Warn("this machine was deleted in the dashboard; remote_uninstall is off in the policy file, so the agent only stops")
				return
			}
			log.Warn("this machine was deleted in the dashboard; uninstalling the agent (models are kept)")
			uninstallAfter = true
			cancel()
		},
		OnUpdate:    upd.request,
		OnConnected: upd.connected,
	}, b, log)
	mgr.OnChange = cl.StatusChanged
	puller.OnChange = cl.StatusChanged
	if *c.panel {
		go func() {
			if err := local.Serve(ctx, local.Options{Manager: mgr, Policy: pol, StatePath: local.DefaultStatePath(), NoticePath: notice.DefaultPath(), Version: version, Log: log}); err != nil {
				log.Warn("local panel not started", "err", err)
			}
		}()
	}

	log.Info("nodovi agent starting", "version", version, "node", nodeID, "backend", bu.String(), "policy", *c.policy)
	err = cl.Run(ctx)
	if upd.restart.Load() {
		return restartSelf()
	}
	if err != nil {
		log.Error("agent stopped", "err", err)
		return 1
	}
	if uninstallAfter {
		// A separate process: it waits for this one to exit, then removes
		// the service, the agent's data (not models), its PATH entry and
		// the program.
		if err := spawnDetached(exePath(), "uninstall", "--remote", "--keep-models", "--yes"); err != nil {
			log.Error("couldn't start the uninstall; run `nodovi uninstall --keep-models`", "err", err)
			return 1
		}
		log.Info("agent stopped; uninstalling")
		return 0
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
	if n := notice.Load(notice.DefaultPath()); n != nil {
		fmt.Printf("\nDisconnected by Nodovi on %s:\n  %s\n", n.At.Local().Format(time.RFC1123), notice.Human(n.Reason))
		return 1
	}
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
	notice.Clear(notice.DefaultPath())
	fmt.Println("Credentials removed. To revoke this machine everywhere, also revoke it in the dashboard.")
	return 0
}

func defaultPolicyPath() string { return home.Path("policy.json") }

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// startLlama runs llama-server in the background when the owner hasn't
// started one: "auto" does so only if nothing listens on the loopback backend
// address, "on" requires it, "off" never does.
func startLlama(ctx context.Context, log *slog.Logger, c *common, host, port, preferred string) (*llama.Supervisor, int) {
	mode := *c.llamaMode
	switch mode {
	case "off":
		return nil, 0
	case "auto", "on":
	default:
		log.Error("--llama must be auto, on or off", "got", mode)
		return nil, 2
	}
	addr := host + ":" + port
	if host != "127.0.0.1" {
		if mode == "on" {
			log.Error("--llama=on needs a loopback --backend", "backend", addr)
			return nil, 2
		}
		return nil, 0
	}
	if llama.Listening(addr) {
		if mode == "on" {
			log.Error("something is already listening on the backend port; stop it or pass --llama=auto", "addr", addr)
			return nil, 2
		}
		log.Info("using the llama-server already running", "addr", addr)
		return nil, 0
	}
	bin, err := llama.FindServer(llama.DataDir(), preferred)
	if err != nil && preferred != "" {
		log.Error("the llama-server chosen with `nodovi llama use` can't be run; pick another (`nodovi llama`)", "err", err)
		if mode == "on" {
			return nil, 1
		}
		return nil, 0
	}
	if err != nil {
		if mode == "on" {
			log.Error("llama-server not found; run the installer again or set NODOVI_LLAMA_SERVER", "err", err)
			return nil, 1
		}
		log.Warn("nothing is listening on the backend and llama-server isn't installed; start your model server, or run the installer again to get llama.cpp", "addr", addr)
		return nil, 0
	}
	log.Info("using llama-server", "path", bin)
	if models, _ := llama.Models(*c.modelsDir); len(models) == 0 {
		log.Warn("no models yet; add one with `nodovi models add <file.gguf>`", "dir", *c.modelsDir)
	}
	return &llama.Supervisor{Bin: bin, ModelsDir: *c.modelsDir, Port: port, Log: log}, 0
}

// ---- models -------------------------------------------------------------------

func modelsCmd(args []string) int {
	fs := flag.NewFlagSet("models", flag.ExitOnError)
	dir := fs.String("models-dir", envOr("NODOVI_MODELS_DIR", llama.DefaultModelsDir()), "models folder")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `Usage:
  nodovi models list                 Models the agent serves
  nodovi models add <file.gguf>      Serve a model file (linked, not copied, when possible)
  nodovi models remove <name>        Stop serving a model (your file is kept;
                                     downloaded models are deleted)
  nodovi models pull <owner/repo> <file.gguf> [--revision main]
                                     Download a model from Hugging Face
  nodovi models dir                  Print the models folder`)
	}
	if len(args) == 0 {
		args = []string{"list"}
	}
	sub, rest := args[0], args[1:]
	_ = fs.Parse(rest)
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "cannot determine a models folder; pass --models-dir")
		return 2
	}
	switch sub {
	case "list", "ls":
		ms, err := llama.Models(*dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if len(ms) == 0 {
			fmt.Printf("No models yet. Add one:\n  nodovi models add <your-model.gguf>\n")
			return 0
		}
		for _, m := range ms {
			fmt.Println(strings.TrimSuffix(m, filepath.Ext(m)))
		}
	case "add":
		if fs.NArg() != 1 {
			fs.Usage()
			return 2
		}
		dst, err := llama.Add(*dir, fs.Arg(0))
		if err != nil {
			fmt.Fprintln(os.Stderr, "nodovi models add:", err)
			return 1
		}
		name := strings.TrimSuffix(filepath.Base(dst), filepath.Ext(dst))
		fmt.Printf("Added %s. It appears in your dashboard within a minute; give it a public name on the Models page.\n", name)
	case "pull":
		return pullCmd(rest)
	case "remove", "rm":
		if fs.NArg() != 1 {
			fs.Usage()
			return 2
		}
		if cl, err := local.Dial(local.DefaultStatePath()); err == nil {
			id := strings.TrimSuffix(fs.Arg(0), ".gguf")
			if err := cl.Do("DELETE", "/api/models/"+url.PathEscape(id), nil, nil); err != nil {
				fmt.Fprintln(os.Stderr, "nodovi models remove:", err)
				return 1
			}
			fmt.Println("Removed.")
			return 0
		}
		if err := llama.Remove(*dir, fs.Arg(0)); err != nil {
			fmt.Fprintln(os.Stderr, "nodovi models remove:", err)
			return 1
		}
		fmt.Println("Removed. Your model file was not deleted.")
	case "dir":
		fmt.Println(*dir)
	default:
		fs.Usage()
		return 2
	}
	return 0
}

// machineKey prints a new private key for NODOVI_MACHINE_KEY (scripted
// installs; `nodovi up` makes and keeps one itself). Store it like a token.
func machineKey() int {
	k, err := keybox.NewPrivateKey()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(k)
	return 0
}

// hfEndpoint honours HF_ENDPOINT (Hugging Face's own variable, for mirrors):
// https only, or http to loopback for tests.
func hfEndpoint(log *slog.Logger) string {
	v := os.Getenv("HF_ENDPOINT")
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err == nil && (u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) && u.Host != "" {
		return strings.TrimRight(v, "/")
	}
	log.Warn("ignoring HF_ENDPOINT: use an https:// address", "value", v)
	return ""
}
