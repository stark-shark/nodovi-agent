package llama

import (
	"fmt"
	"slices"
	"strconv"
)

// Settings are the llama-server options an owner can change from the
// dashboard, the local panel or the CLI. Only these are accepted: a free-form
// flag could make the server listen beyond loopback or read files outside the
// models folder. Zero values mean "llama.cpp's default".
type Settings struct {
	CtxSize    int    `json:"ctx_size,omitempty"`     // --ctx-size, tokens (0 = model default)
	GPULayers  *int   `json:"gpu_layers,omitempty"`   // --n-gpu-layers (-1 = all; nil = llama.cpp default)
	Parallel   int    `json:"parallel,omitempty"`     // --parallel, requests at once
	FlashAttn  string `json:"flash_attn,omitempty"`   // --flash-attn on|off|auto
	CacheTypeK string `json:"cache_type_k,omitempty"` // --cache-type-k
	CacheTypeV string `json:"cache_type_v,omitempty"` // --cache-type-v
	Threads    int    `json:"threads,omitempty"`      // --threads (0 = auto)
	BatchSize  int    `json:"batch_size,omitempty"`   // --batch-size
	UBatchSize int    `json:"ubatch_size,omitempty"`  // --ubatch-size
	ModelsMax  int    `json:"models_max,omitempty"`   // --models-max, models loaded at once (router mode)
	// Off stops llama-server and keeps it stopped (dashboard "Turn off");
	// the agent stays connected. Not a flag.
	Off bool `json:"off,omitempty"`
}

// CacheTypes are the KV-cache types llama-server accepts.
var CacheTypes = []string{"f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"}

// Validate rejects out-of-range values with a message fit for the dashboard.
func (s Settings) Validate() error {
	in := func(name string, v, lo, hi int) error {
		if v < lo || v > hi {
			return fmt.Errorf("%s must be between %d and %d", name, lo, hi)
		}
		return nil
	}
	if err := in("context size", s.CtxSize, 0, 1<<21); err != nil {
		return err
	}
	if s.GPULayers != nil {
		if err := in("GPU layers", *s.GPULayers, -1, 1000); err != nil {
			return err
		}
	}
	for _, c := range []struct {
		n      string
		v, max int
	}{{"parallel requests", s.Parallel, 256}, {"threads", s.Threads, 1024}, {"batch size", s.BatchSize, 1 << 17}, {"micro-batch size", s.UBatchSize, 1 << 17}, {"models loaded at once", s.ModelsMax, 64}} {
		if err := in(c.n, c.v, 0, c.max); err != nil {
			return err
		}
	}
	switch s.FlashAttn {
	case "", "on", "off", "auto":
	default:
		return fmt.Errorf("flash attention must be on, off or auto")
	}
	for _, t := range []string{s.CacheTypeK, s.CacheTypeV} {
		if t != "" && !slices.Contains(CacheTypes, t) {
			return fmt.Errorf("unknown KV-cache type %q", t)
		}
	}
	return nil
}

// Args turns the settings into llama-server flags (in a fixed order).
func (s Settings) Args() []string {
	var a []string
	num := func(flag string, v int) {
		if v > 0 {
			a = append(a, flag, strconv.Itoa(v))
		}
	}
	num("--ctx-size", s.CtxSize)
	if s.GPULayers != nil {
		a = append(a, "--n-gpu-layers", strconv.Itoa(*s.GPULayers))
	}
	num("--parallel", s.Parallel)
	if s.FlashAttn != "" {
		a = append(a, "--flash-attn", s.FlashAttn)
	}
	if s.CacheTypeK != "" {
		a = append(a, "--cache-type-k", s.CacheTypeK)
	}
	if s.CacheTypeV != "" {
		a = append(a, "--cache-type-v", s.CacheTypeV)
	}
	num("--threads", s.Threads)
	num("--batch-size", s.BatchSize)
	num("--ubatch-size", s.UBatchSize)
	num("--models-max", s.ModelsMax)
	return a
}
