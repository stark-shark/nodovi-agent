package llama

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Device is a GPU (or Metal/accelerator) llama.cpp can use.
type Device struct {
	ID      string // e.g. Vulkan0, CUDA0, Metal
	Name    string
	TotalMB int
	FreeMB  int
}

// "  Vulkan0: AMD Radeon RX 7800 XT (16368 MiB, 15912 MiB free)"
var deviceLine = regexp.MustCompile(`^\s*([A-Za-z]+[0-9]*):\s+(.+?)\s+\((\d+) MiB,\s*(\d+) MiB free\)\s*$`)

// ParseDevices reads `llama-server --list-devices` output.
func ParseDevices(out string) []Device {
	var ds []Device
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		m := deviceLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		total, _ := strconv.Atoi(m[3])
		free, _ := strconv.Atoi(m[4])
		ds = append(ds, Device{ID: m[1], Name: strings.Join(strings.Fields(m[2]), " "), TotalMB: total, FreeMB: free})
	}
	return ds
}

// ListDevices asks llama-server which GPUs it can use. Errors and timeouts
// return nil: the result is display-only and for sizing suggestions.
func ListDevices(ctx context.Context, bin string) []Device {
	if bin == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--list-devices")
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return nil
	}
	return ParseDevices(string(out))
}

var (
	igpuName = regexp.MustCompile(`(?i)\b(UHD|Iris|HD) (\(R\) )?(Xe )?Graphics\b|Iris\(R\) Xe`)
	modelNum = regexp.MustCompile(`\b[A-Za-z]{0,3}\s?\d{3,4}[A-Za-z]{0,3}\b`)
	plainGfx = regexp.MustCompile(`(?i)graphics\s*$`)
)

// Integrated guesses whether a device is a CPU's built-in GPU, which shares
// system memory ("AMD Radeon(TM) Graphics", "Intel(R) Iris(R) Xe Graphics").
// llama.cpp lists it with system memory as its size, so it's left out of the
// summary when a dedicated GPU is present.
func (d Device) Integrated() bool {
	if igpuName.MatchString(d.Name) {
		return true
	}
	return plainGfx.MatchString(d.Name) && !modelNum.MatchString(d.Name)
}

// Summary gives a display name ("RX 7800 XT", "2× RTX 4090") and the total
// memory across the devices.
func Summary(ds []Device) (name string, totalMB int) {
	var discrete []Device
	for _, d := range ds {
		if !d.Integrated() {
			discrete = append(discrete, d)
		}
	}
	if len(discrete) > 0 {
		ds = discrete
	}
	if len(ds) == 0 {
		return "", 0
	}
	same := true
	for _, d := range ds {
		totalMB += d.TotalMB
		if d.Name != ds[0].Name {
			same = false
		}
	}
	switch {
	case len(ds) == 1:
		name = ds[0].Name
	case same:
		name = fmt.Sprintf("%d× %s", len(ds), ds[0].Name)
	default:
		names := make([]string, len(ds))
		for i, d := range ds {
			names[i] = d.Name
		}
		name = strings.Join(names, " + ")
	}
	return name, totalMB
}
