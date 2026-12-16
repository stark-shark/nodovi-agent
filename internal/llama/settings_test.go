package llama

import (
	"strings"
	"testing"
)

func TestSettingsArgs(t *testing.T) {
	gl := -1
	s := Settings{CtxSize: 32768, GPULayers: &gl, Parallel: 4, FlashAttn: "on", CacheTypeK: "q8_0", CacheTypeV: "q8_0", ModelsMax: 2}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(s.Args(), " ")
	want := "--ctx-size 32768 --n-gpu-layers -1 --parallel 4 --flash-attn on --cache-type-k q8_0 --cache-type-v q8_0 --models-max 2"
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if len((Settings{}).Args()) != 0 {
		t.Fatal("empty settings should add no flags")
	}
}

func TestSettingsValidate(t *testing.T) {
	big := 5000
	for _, s := range []Settings{{CtxSize: -5}, {GPULayers: &big}, {Parallel: 1000}, {FlashAttn: "yes"}, {CacheTypeV: "q8_0 --host 0.0.0.0"}} {
		if s.Validate() == nil {
			t.Errorf("accepted %+v", s)
		}
	}
}
