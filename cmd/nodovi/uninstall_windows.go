//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// removeFromUserPath drops dir from the user's PATH (HKCU\Environment), where
// install.ps1 added it, and tells running programs the environment changed.
func removeFromUserPath(dir string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	cur, typ, err := k.GetStringValue("Path")
	if err == registry.ErrNotExist {
		return nil
	}
	if err != nil {
		return err
	}
	var keep []string
	changed := false
	for _, p := range strings.Split(cur, ";") {
		if p == "" {
			continue
		}
		if strings.EqualFold(filepath.Clean(p), filepath.Clean(dir)) {
			changed = true
			continue
		}
		keep = append(keep, p)
	}
	if !changed {
		return nil
	}
	v := strings.Join(keep, ";")
	if typ == registry.EXPAND_SZ {
		err = k.SetExpandStringValue("Path", v)
	} else {
		err = k.SetStringValue("Path", v)
	}
	if err != nil {
		return err
	}
	broadcastEnvChange()
	return nil
}

func broadcastEnvChange() {
	env, _ := windows.UTF16PtrFromString("Environment")
	const hwndBroadcast, wmSettingChange, smtoAbortIfHung = 0xffff, 0x001A, 0x0002
	var res uintptr
	_, _, _ = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW").Call(
		hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(env)), smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&res)))
}

// removeSelf deletes the running program. Windows won't delete a running
// .exe, so a hidden cmd waits for this process to exit and deletes it (and
// the installer's folder, if it's empty).
func removeSelf(exe string) error {
	dir := filepath.Dir(exe)
	script := `ping -n 3 127.0.0.1 >nul & del /f /q "` + exe + `" & del /f /q "` + exe + `.old" & rmdir "` + dir + `"`
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	cmd := exec.Command(comspec)
	// Pass the command line as is: Go's argument quoting isn't what cmd /c expects.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       `"` + comspec + `" /d /c ` + script,
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS,
	}
	return cmd.Start()
}

// spawnDetached starts the program in its own process that outlives this one.
func spawnDetached(exe string, args ...string) error {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
	return cmd.Start()
}
