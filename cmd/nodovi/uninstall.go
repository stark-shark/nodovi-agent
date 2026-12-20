package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kardianos/service"

	"github.com/stark-shark/nodovi-agent/internal/enroll"
	"github.com/stark-shark/nodovi-agent/internal/home"
	"github.com/stark-shark/nodovi-agent/internal/local"
)

// dataFiles are the files and folders the agent keeps in its data folder.
// Uninstall removes only these, then the folder if it's left empty, so a
// mistaken NODOVI_HOME can't take anything else with it.
var dataFiles = []string{"credentials.json", "policy.json", "machine.json", "panel.json", "deprovisioned.json", "llama"}

// uninstallCmd removes the agent from this computer:
//
//	nodovi uninstall [--keep-models] [--keep-binary] [--system] [--yes]
func uninstallCmd(args []string) int {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	keepModels := fs.Bool("keep-models", false, "keep the models folder (your .gguf files)")
	keepBinary := fs.Bool("keep-binary", false, "keep the nodovi program itself")
	system := fs.Bool("system", false, "the background service was installed with --system (macOS/Linux)")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	// --remote: started by the agent itself after the machine was deleted in
	// the dashboard. Waits for the agent to exit, finds the service whether
	// it was installed per user or with --system, and doesn't stop it (the
	// agent already exited; under systemd stopping it would end this process).
	remote := fs.Bool("remote", false, "")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, `Usage: nodovi uninstall [--keep-models] [--keep-binary] [--system] [--yes]

Stops and removes the background service, forgets this machine's credentials,
and deletes the agent's data (llama.cpp it installed, models, settings, policy),
its service log, its PATH entry (Windows) and the nodovi program.
On Windows, run it from an Administrator terminal if the service is installed.`)
	}
	_ = fs.Parse(args)

	if *remote {
		*yes = true
		for i := 0; i < 60; i++ {
			if _, err := local.Dial(local.DefaultStatePath()); err != nil {
				break
			}
			time.Sleep(time.Second)
		}
		if !*system {
			if s, err := service.New(noopProgram{}, serviceConfig(false, nil)); err == nil {
				if _, err := s.Status(); errors.Is(err, service.ErrNotInstalled) {
					*system = runtime.GOOS != "windows"
				}
			}
		}
	}
	dir := home.Dir()
	exe := exePath()
	creds, _ := enroll.Load(enroll.DefaultPath())

	svc, svcErr := service.New(noopProgram{}, serviceConfig(*system, nil))
	svcInstalled := false
	if svcErr == nil {
		_, err := svc.Status()
		switch {
		case err == nil:
			svcInstalled = true
		case errors.Is(err, service.ErrNotInstalled):
		case runtime.GOOS == "windows":
			// Don't delete files a service might still be running from.
			fmt.Fprintln(os.Stderr, "Couldn't check for the background service:", err)
			fmt.Fprintln(os.Stderr, "Run `nodovi uninstall` again from an Administrator terminal. Nothing was removed.")
			return 1
		}
	}

	fmt.Println("This removes Nodovi from this computer:")
	if svcInstalled {
		fmt.Println("  - the background service")
	}
	if dir != "" {
		what := "credentials, settings, policy, llama.cpp and models"
		if *keepModels {
			what = "credentials, settings, policy and llama.cpp (models are kept)"
		}
		fmt.Printf("  - %s in %s\n", what, dir)
	}
	if lf := defaultLogFile(); lf != "" {
		fmt.Println("  - the service log in", filepath.Dir(lf))
	}
	if runtime.GOOS == "windows" {
		fmt.Println("  - its entry in your PATH")
	}
	if !*keepBinary {
		fmt.Println("  - the nodovi program:", exe)
	}
	if !*yes {
		if !isTerminal(os.Stdin) {
			fmt.Fprintln(os.Stderr, "Not a terminal; run `nodovi uninstall --yes` to confirm.")
			return 2
		}
		fmt.Print("Continue? [y/N] ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			fmt.Println("Nothing removed.")
			return 1
		}
	}

	// The service first: if it can't be removed, stop before deleting the
	// files it runs from.
	if svcInstalled {
		if !*remote {
			_ = svc.Stop()
		}
		if err := svc.Uninstall(); err != nil {
			fmt.Fprintln(os.Stderr, "Couldn't remove the background service:", err)
			if runtime.GOOS == "windows" {
				fmt.Fprintln(os.Stderr, "Run `nodovi uninstall` again from an Administrator terminal.")
			} else if !*system {
				fmt.Fprintln(os.Stderr, "If it was installed with --system, run: sudo nodovi uninstall --system")
			}
			fmt.Fprintln(os.Stderr, "Nothing else was removed.")
			return 1
		}
		fmt.Println("Removed the background service.")
	}
	if _, err := local.Dial(local.DefaultStatePath()); err == nil {
		fmt.Fprintln(os.Stderr, "The agent is still running here (nodovi up). Stop it (Ctrl+C) and run `nodovi uninstall` again. Nothing else was removed.")
		return 1
	}

	failed := false
	if dir != "" {
		if err := removeData(dir, *keepModels); err != nil {
			fmt.Fprintln(os.Stderr, "Couldn't remove all of", dir+":", err)
			failed = true
		} else {
			fmt.Println("Removed the agent's data.")
		}
	}
	if lf := defaultLogFile(); lf != "" {
		_ = os.Remove(lf)
		_ = os.Remove(filepath.Dir(lf)) // only if empty
	}
	if runtime.GOOS == "windows" {
		if err := removeFromUserPath(filepath.Dir(exe)); err != nil {
			fmt.Fprintln(os.Stderr, "Couldn't update your PATH:", err)
		}
	}
	if !*keepBinary {
		if err := removeSelf(exe); err != nil {
			fmt.Fprintln(os.Stderr, "Couldn't remove", exe+":", err)
			failed = true
		} else {
			fmt.Println("Removed", exe)
		}
	}

	fmt.Println()
	if creds != nil && creds.NodeID != "" {
		fmt.Println("This machine still appears in your dashboard. Remove it there (Machines, then the ··· menu):")
		fmt.Println("  https://app.nodovi.com/machines   (machine id " + creds.NodeID + ")")
	}
	if failed {
		return 1
	}
	fmt.Println("Nodovi is uninstalled. To install it again: https://nodovi.com")
	return 0
}

// removeData deletes the agent's own files in dir (and models unless kept),
// then dir itself if nothing else is left in it.
func removeData(dir string, keepModels bool) error {
	names := append([]string(nil), dataFiles...)
	if !keepModels {
		names = append(names, "models")
	}
	var errs []error
	for _, n := range names {
		p := filepath.Join(dir, n)
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
		}
		_ = os.Remove(p + ".tmp")
	}
	if ents, err := os.ReadDir(dir); err == nil && len(ents) == 0 {
		_ = os.Remove(dir)
	}
	return errors.Join(errs...)
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
