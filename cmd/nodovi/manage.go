package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/stark-shark/nodovi-agent/internal/llama"
	"github.com/stark-shark/nodovi-agent/internal/local"
	"github.com/stark-shark/nodovi-agent/internal/manage"
	"github.com/stark-shark/nodovi-agent/internal/pull"
)

// offlineManager edits the saved setup directly when the agent isn't running;
// the agent applies it the next time it starts.
func offlineManager() (*manage.Manager, error) {
	m := &manage.Manager{Path: envOr("NODOVI_MACHINE_CONFIG", manage.DefaultPath()), ModelsDir: envOr("NODOVI_MODELS_DIR", llama.DefaultModelsDir())}
	if m.Path == "" {
		return nil, fmt.Errorf("cannot determine a config directory")
	}
	return m, m.Load()
}

func openCmd(args []string) int {
	fs := flag.NewFlagSet("open", flag.ExitOnError)
	printOnly := fs.Bool("print", false, "print the address instead of opening a browser")
	_ = fs.Parse(args)
	cl, err := local.Dial(local.DefaultStatePath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "The agent isn't running on this computer. Start it with `nodovi up` (or `nodovi service start`), then run `nodovi open` again.")
		return 1
	}
	u := cl.URL()
	if *printOnly || openBrowser(u) != nil {
		fmt.Println("Open this address in a browser on this computer (it includes a one-time key, so don't share it):")
		fmt.Println("  " + u)
		return 0
	}
	fmt.Println("Opened the control panel in your browser.")
	return 0
}

func openBrowser(u string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", u).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return fmt.Errorf("no display")
		}
		return exec.Command("xdg-open", u).Start()
	}
}

func pullCmd(args []string) int {
	fs := flag.NewFlagSet("models pull", flag.ExitOnError)
	rev := fs.String("revision", "", "branch, tag or commit (default main)")
	_ = fs.Parse(args)
	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: nodovi models pull <owner/repo> <file.gguf> [--revision main]")
		return 2
	}
	src := pull.Source{Repo: fs.Arg(0), File: fs.Arg(1), Revision: *rev}
	if err := src.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, "nodovi models pull:", err)
		return 2
	}
	if cl, err := local.Dial(local.DefaultStatePath()); err == nil {
		if err := cl.Do("POST", "/api/pull", src, nil); err != nil {
			fmt.Fprintln(os.Stderr, "nodovi models pull:", err)
			return 1
		}
		fmt.Println("Downloading. Follow progress with `nodovi open` or in your dashboard.")
		return 0
	}
	m, err := offlineManager()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	c := m.Config()
	c.Pull = append(c.Pull, src)
	if err := m.Apply(c, manage.FromLocal); err != nil {
		fmt.Fprintln(os.Stderr, "nodovi models pull:", err)
		return 1
	}
	fmt.Println("Saved. The download starts the next time the agent runs (`nodovi up`).")
	return 0
}

var settingKeys = []string{"ctx_size", "gpu_layers", "parallel", "flash_attn", "cache_type_k", "cache_type_v", "threads", "batch_size", "ubatch_size", "models_max"}

func settingsCmd(args []string) int {
	usage := func() int {
		fmt.Fprintf(os.Stderr, "usage:\n  nodovi settings                   show llama.cpp's settings\n  nodovi settings set key=value ...  change them (keys: %s)\n  nodovi settings reset              back to llama.cpp's defaults\n", strings.Join(settingKeys, ", "))
		return 2
	}
	cl, dialErr := local.Dial(local.DefaultStatePath())
	current := func() (llama.Settings, error) {
		if dialErr == nil {
			var st local.PanelStatus
			err := cl.Do("GET", "/api/status", nil, &st)
			return st.Llama, err
		}
		m, err := offlineManager()
		if err != nil {
			return llama.Settings{}, err
		}
		return m.Config().Llama, nil
	}
	save := func(s llama.Settings) error {
		if dialErr == nil {
			return cl.Do("PUT", "/api/settings", s, nil)
		}
		m, err := offlineManager()
		if err != nil {
			return err
		}
		c := m.Config()
		c.Llama = s
		return m.Apply(c, manage.FromLocal)
	}
	s, err := current()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(args) == 0 {
		b, _ := json.Marshal(s)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if len(m) == 0 {
			fmt.Println("llama.cpp runs with its defaults. Change one with `nodovi settings set ctx_size=16384`.")
			return 0
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("%-14s %v\n", k, m[k])
		}
		return 0
	}
	switch args[0] {
	case "reset":
		s = llama.Settings{}
	case "set":
		if len(args) < 2 {
			return usage()
		}
		b, _ := json.Marshal(s)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		for _, kv := range args[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || !contains(settingKeys, k) {
				return usage()
			}
			switch {
			case v == "" || v == "default":
				delete(m, k)
			case k == "flash_attn" || strings.HasPrefix(k, "cache_type"):
				m[k] = v
			default:
				n, err := strconv.Atoi(v)
				if err != nil {
					fmt.Fprintf(os.Stderr, "%s must be a number\n", k)
					return 2
				}
				m[k] = n
			}
		}
		b, _ = json.Marshal(m)
		s = llama.Settings{}
		if err := json.Unmarshal(b, &s); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	default:
		return usage()
	}
	if err := save(s); err != nil {
		fmt.Fprintln(os.Stderr, "nodovi settings:", err)
		return 1
	}
	if dialErr == nil {
		var st local.PanelStatus
		if cl.Do("GET", "/api/status", nil, &st) == nil && !st.Managed {
			fmt.Println("Saved. They apply when the agent runs llama.cpp for you (it's using a model server you started).")
		} else {
			fmt.Println("Saved. llama.cpp is restarting with the new settings.")
		}
	} else {
		fmt.Println("Saved. The agent uses these the next time it starts.")
	}
	return 0
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
