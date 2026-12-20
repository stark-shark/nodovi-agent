package llama

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseDevices(t *testing.T) {
	out := `ggml_vulkan: Found 1 Vulkan devices:
ggml_vulkan: 0 = AMD Radeon RX 7800 XT (AMD proprietary driver) | uma: 0 | fp16: 1
Available devices:
  Vulkan0: AMD Radeon RX 7800 XT (16368 MiB, 15912 MiB free)
`
	ds := ParseDevices(out)
	if len(ds) != 1 || ds[0].ID != "Vulkan0" || ds[0].Name != "AMD Radeon RX 7800 XT" || ds[0].TotalMB != 16368 || ds[0].FreeMB != 15912 {
		t.Fatalf("got %+v", ds)
	}
	name, total := Summary(append(ds, ds[0]))
	if name != "2× AMD Radeon RX 7800 XT" || total != 32736 {
		t.Fatalf("summary %q %d", name, total)
	}
	two := ParseDevices("  Vulkan0: AMD  Radeon RX 7800 XT (16368 MiB, 11624 MiB free)\n  Vulkan1: AMD Radeon(TM) Graphics (16207 MiB, 15397 MiB free)\n")
	if name, total := Summary(two); name != "AMD Radeon RX 7800 XT" || total != 16368 {
		t.Fatalf("igpu not dropped: %q %d", name, total)
	}
	for name, want := range map[string]bool{
		"AMD Radeon(TM) Graphics": true, "Intel(R) Iris(R) Xe Graphics": true, "Intel(R) UHD Graphics 770": true,
		"Intel(R) Arc(TM) A770 Graphics": false, "NVIDIA GeForce RTX 4090": false, "Apple M3 Max": false,
	} {
		if got := (Device{Name: name}).Integrated(); got != want {
			t.Errorf("%s: integrated=%v", name, got)
		}
	}
	if n, _ := Summary(nil); n != "" {
		t.Fatal("empty summary")
	}
}

func TestModelSizes(t *testing.T) {
	d := t.TempDir()
	write := func(n string, size int) {
		if err := os.WriteFile(filepath.Join(d, n), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.gguf", 10)
	write("big-00001-of-00002.gguf", 5)
	write("big-00002-of-00002.gguf", 7)
	files, _ := Models(d)
	got := ModelSizes(d, files)
	if got["a.gguf"] != 10 || got["big-00001-of-00002.gguf"] != 12 || len(got) != 2 {
		t.Fatalf("got %v (files %v)", got, files)
	}
}
