package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/stark-shark/nodovi-agent/internal/llama"
	"github.com/stark-shark/nodovi-agent/internal/policy"
)

// llamaCmd shows or changes which llama-server the agent runs:
//
//	nodovi llama                 show the choice and what's installed
//	nodovi llama use <path>      use your own llama-server (file or folder)
//	nodovi llama use bundled     use the copy the installer put in the data folder
//
// The choice is saved as "llama_server" in the local policy file, so only
// someone on this machine can change it.
func llamaCmd(args []string) int {
	fs := flag.NewFlagSet("llama", flag.ExitOnError)
	pol := fs.String("policy", envOr("NODOVI_POLICY", defaultPolicyPath()), "owner policy file (JSON)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `Usage:
  nodovi llama                  Show which llama-server the agent runs
  nodovi llama use <path>       Use your own llama-server (the file or its folder)
  nodovi llama use bundled      Use the copy the Nodovi installer put in place

Restart the agent afterwards (or: nodovi service restart).`)
	}
	_ = fs.Parse(args)
	rest := fs.Args()
	if len(rest) == 0 {
		return llamaShow(*pol)
	}
	if rest[0] != "use" || len(rest) != 2 {
		fs.Usage()
		return 2
	}
	choice := rest[1]
	if strings.EqualFold(choice, "bundled") || strings.EqualFold(choice, "default") {
		if err := setPolicyField(*pol, "llama_server", ""); err != nil {
			fmt.Fprintln(os.Stderr, "nodovi llama:", err)
			return 1
		}
		if b := llama.Bundled(llama.DataDir()); b != "" {
			fmt.Println("The agent will use the llama-server the installer put in place:", b)
		} else {
			fmt.Println("Cleared your choice. The installer's llama-server isn't present, so the agent uses the one on PATH; run the installer again to get it.")
		}
		fmt.Println("Restart the agent to switch (or: nodovi service restart).")
		return 0
	}
	abs, err := filepath.Abs(choice)
	if err == nil {
		abs, err = llama.Resolve(abs)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "nodovi llama:", err)
		return 1
	}
	if err := setPolicyField(*pol, "llama_server", abs); err != nil {
		fmt.Fprintln(os.Stderr, "nodovi llama:", err)
		return 1
	}
	fmt.Println("The agent will use", abs)
	fmt.Println("Restart the agent to switch (or: nodovi service restart).")
	return 0
}

func llamaShow(polPath string) int {
	var chosen string
	if st, err := policy.NewStore(polPath, nil); err == nil {
		chosen = st.Get().LlamaServer
	} else {
		fmt.Fprintln(os.Stderr, "policy file:", err)
	}
	bundled := llama.Bundled(llama.DataDir())
	onPath := llama.OnPath()
	cur, err := llama.FindServer(llama.DataDir(), chosen)
	switch {
	case os.Getenv("NODOVI_LLAMA_SERVER") != "":
		fmt.Println("Using (from NODOVI_LLAMA_SERVER):", os.Getenv("NODOVI_LLAMA_SERVER"))
	case err != nil && chosen != "":
		fmt.Println("Your choice can't be run:", err)
	case err != nil:
		fmt.Println("No llama-server found. Run the installer again, or: nodovi llama use <path>")
	case chosen != "":
		fmt.Println("Using (your choice):", cur)
	case cur == bundled:
		fmt.Println("Using (installed by Nodovi):", cur)
	default:
		fmt.Println("Using (from PATH):", cur)
	}
	fmt.Println()
	if bundled != "" {
		fmt.Println("  installed by Nodovi:", bundled, "   -> nodovi llama use bundled")
	} else {
		fmt.Println("  installed by Nodovi: not installed (run the installer again)")
	}
	if onPath != "" {
		fmt.Printf("  on PATH:             %s   -> nodovi llama use %q\n", onPath, onPath)
	}
	if chosen != "" && chosen != onPath {
		fmt.Println("  your choice:        ", chosen)
	}
	return 0
}

// setPolicyField sets (or, with an empty value, removes) one top-level field
// of the policy file, keeping the rest. The result must still be a valid policy.
func setPolicyField(path, key, value string) error {
	if path == "" {
		return errors.New("no policy file path")
	}
	m := map[string]json.RawMessage{}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if len(strings.TrimSpace(string(b))) > 0 {
			if err := json.Unmarshal(b, &m); err != nil {
				return fmt.Errorf("%s isn't valid JSON: %w", path, err)
			}
		}
	}
	if value == "" {
		if _, ok := m[key]; !ok {
			return nil
		}
		delete(m, key)
	} else {
		v, _ := json.Marshal(value)
		m[key] = v
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	var v policy.Veto
	dec := json.NewDecoder(strings.NewReader(string(out)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := v.Validate(); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
