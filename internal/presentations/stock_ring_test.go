package presentations

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/presets"
)

func TestStockRingMappingAndSafety(t *testing.T) {
	colors := make([]string, 13)
	for i := range colors {
		colors[i] = fmt.Sprintf("#%02x0000", i+1)
	}
	frames := []map[string]any{{"seconds": 0.0, "colors": colors}, {"seconds": 0.1, "colors": colors}}
	write := func() string {
		data, err := json.Marshal(frames)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "listening.json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	a, err := LoadStockRingAnimation(write(), StockRingOptions{Entries: 13})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := a.frame(12, 0.15)
	if !ok {
		t.Fatal("frame unavailable")
	}
	for pixel, entry := range [...]int{11, 0, 1, 2, 3, 4, 5, 6, 7, 12, 9, 10} {
		if entry == 12 {
			if got[pixel].G != 13 || got[pixel].R != 0 {
				t.Fatalf("pixel %d = %v", pixel, got[pixel])
			}
		} else if got[pixel].R != uint8(entry+1) {
			t.Fatalf("pixel %d = %v", pixel, got[pixel])
		}
	}
	m := NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(map[string]*StockRingAnimation{"system.ring.assistant.listening": a})
	p := m.Open("light.ring.main", "app", "run", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", nil)); err != nil {
		t.Fatal(err)
	}
	rendered, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart+150000000)
	if !ok || rendered[0] != got[0] {
		t.Fatalf("presentation did not render stock frame: %v", rendered)
	}
	rendered, ok = p.RenderRing(backend.RingCaps{PixelCount: 8}, p.effectStart)
	if !ok || len(rendered) != 8 || rendered[0] == (backend.RGB{}) {
		t.Fatal("incompatible geometry did not fall back")
	}
	if _, ok := a.frame(8, 0); ok {
		t.Fatal("stock geometry was applied to another ring")
	}
	for i := range colors {
		colors[i] = "#000000"
	}
	dark, err := LoadStockRingAnimation(write(), StockRingOptions{Entries: 13})
	if err != nil {
		t.Fatal(err)
	}
	m.SetStockRingAnimations(map[string]*StockRingAnimation{
		"system.ring.assistant.listening": dark, "system.ring.assistant.ready": dark,
	})
	p = m.Open("light.ring.main", "app", "run2", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", nil)); err != nil {
		t.Fatal(err)
	}
	rendered, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart)
	if rendered[0] == (backend.RGB{}) {
		t.Fatal("dark listening frame was not made visible")
	}
	if err := m.Update(p, RingEffect("system.ring.assistant.ready", nil)); err != nil {
		t.Fatal(err)
	}
	rendered, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart)
	if rendered[0] != (backend.RGB{}) {
		t.Fatal("non-listening dark frame was altered")
	}
	for i := range colors {
		colors[i] = "#010000"
	}
	frames[1]["seconds"] = 0.0
	if _, err := LoadStockRingAnimation(write(), StockRingOptions{Entries: 13}); err == nil {
		t.Fatal("non-increasing timestamps accepted")
	}
	delete(frames[0], "seconds")
	delete(frames[1], "seconds")
	frames[0]["duration"], frames[1]["duration"] = 0.04, 0.08
	a, err = LoadStockRingAnimation(write(), StockRingOptions{Entries: 13})
	if err != nil {
		t.Fatal(err)
	}
	if a.period < 0.119 || a.period > 0.121 {
		t.Fatalf("duration period = %v", a.period)
	}
}

func TestEffectArgumentUpdatesPreservePhase(t *testing.T) {
	m := NewManager(ids.NewClock(), nil, nil)
	p := m.Open("light.ring.main", "app", "run", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.thinking", nil)); err != nil {
		t.Fatal(err)
	}
	start := p.effectStart
	if err := m.Update(p, RingEffect("system.ring.assistant.thinking", nil)); err != nil {
		t.Fatal(err)
	}
	if p.effectStart != start {
		t.Fatal("same effect restarted its phase")
	}
	px, ok := p.RenderRing(backend.RingCaps{PixelCount: 8}, start+500000000)
	if !ok || len(px) != 8 {
		t.Fatalf("missing rendered frame: %v", px)
	}
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", nil)); err != nil {
		t.Fatal(err)
	}
	if p.effectStart < start {
		t.Fatal("effect clock moved backwards")
	}
	px, ok = p.RenderRing(backend.RingCaps{PixelCount: 8}, p.effectStart)
	if !ok || px[0] == (backend.RGB{}) {
		t.Fatal("fallback listening is not visible")
	}
}

func writeStockFrames(t *testing.T, name string, frames []map[string]any) string {
	t.Helper()
	data, err := json.Marshal(frames)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestMiniStockRingUsesLogicalOrder pins the 12-entry Mini contract: asset
// entry i is logical pixel i with normal RGB channel order. The backend, not
// the asset table, applies the physical 36-channel permutation.
func TestMiniStockRingUsesLogicalOrder(t *testing.T) {
	colors := make([]string, 12)
	for i := range colors {
		colors[i] = fmt.Sprintf("#%02x%02x00", i+1, 16-i)
	}
	frames := []map[string]any{
		{"duration": 0.04, "colors": colors},
		{"duration": 0.06, "colors": colors},
	}
	a, err := LoadStockRingAnimation(writeStockFrames(t, "ready.json", frames), StockRingOptions{Entries: 12})
	if err != nil {
		t.Fatal(err)
	}
	if a.period < 0.099 || a.period > 0.101 {
		t.Fatalf("timed period = %v", a.period)
	}
	got, ok := a.frame(12, 0.07)
	if !ok {
		t.Fatal("frame unavailable")
	}
	for pixel := range 12 {
		want := backend.RGB{R: uint8(pixel + 1), G: uint8(16 - pixel)}
		if got[pixel] != want {
			t.Fatalf("pixel %d = %v, want %v", pixel, got[pixel], want)
		}
	}
	looped, ok := a.frame(12, 0.11)
	if !ok || looped[0] != got[0] {
		t.Fatalf("timed Mini asset did not loop: %v", looped)
	}
}

// TestMiniListeningIntroThenPalette pins the recovered stock sequence: one
// timed listening_start pass ending at the level-zero palette, then the 51-frame
// level-indexed palette. The intro is visible immediately (dark-frame safety
// applies) and never restarts on level updates.
func TestMiniListeningIntroThenPalette(t *testing.T) {
	black := make([]string, 12)
	for i := range black {
		black[i] = "#000000"
	}
	green := make([]string, 12)
	for i := range green {
		green[i] = "#00ff00"
	}
	intro, err := LoadStockRingAnimation(writeStockFrames(t, "listening_start.json", []map[string]any{
		{"duration": 0.0625, "colors": black},
		{"duration": 0.0625, "colors": green},
		{"duration": 0.0625, "colors": green},
	}), StockRingOptions{Entries: 12})
	if err != nil {
		t.Fatal(err)
	}
	palette := make([]map[string]any, 51)
	for i := range palette {
		colors := make([]string, 12)
		for pixel := range colors {
			colors[pixel] = fmt.Sprintf("#0001%02x", i)
		}
		palette[i] = map[string]any{"duration": 0, "colors": colors}
	}
	a, err := LoadStockRingAnimation(writeStockFrames(t, "listening.json", palette), StockRingOptions{Entries: 12, AllowLevelPalette: true})
	if err != nil {
		t.Fatal(err)
	}
	if !a.levelIndexed {
		t.Fatal("zero-duration listening table was treated as a timeline")
	}
	if err := a.SetIntro(intro); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(map[string]*StockRingAnimation{"system.ring.assistant.listening": a})
	p := m.Open("light.ring.main", "app", "run", Ring)
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", presets.Params{"level": 0.5})); err != nil {
		t.Fatal(err)
	}
	start := p.effectStart
	px, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, start)
	if !ok || px[0] == (backend.RGB{}) {
		t.Fatal("intro was not immediately visible")
	}
	px, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, start+70000000)
	if px[0].G != 255 || px[0].B != 0 {
		t.Fatalf("intro frame = %v", px)
	}
	px, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, start+187500000)
	if px[0].G != 1 || px[0].B != 25 {
		t.Fatalf("post-intro level frame = %v", px)
	}
	px, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, start+650000000)
	if px[0].G != 1 || px[0].B != 25 {
		t.Fatalf("intro replayed after its single pass: %v", px)
	}
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", presets.Params{"level": 1.0})); err != nil {
		t.Fatal(err)
	}
	if p.effectStart != start {
		t.Fatal("level update restarted the listening phase")
	}
	px, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, start+650000000)
	if px[0].B != 50 {
		t.Fatalf("level 1.0 frame = %v", px)
	}
	if err := m.Update(p, RingEffect("system.ring.assistant.listening", presets.Params{"level": 0.0})); err != nil {
		t.Fatal(err)
	}
	px, _ = p.RenderRing(backend.RingCaps{PixelCount: 12}, start+650000000)
	if px[0].G != 1 || px[0].B != 0 {
		t.Fatalf("level update during steady state = %v", px)
	}
}

func TestStockRingRejectsMixedOrMalformedAssets(t *testing.T) {
	colors := make([]string, 12)
	for i := range colors {
		colors[i] = "#000001"
	}
	cases := []struct {
		name   string
		frames []map[string]any
	}{
		{"mixed zero and positive durations", []map[string]any{
			{"duration": 0, "colors": colors},
			{"duration": 0.05, "colors": colors},
		}},
		{"wrong entry count", []map[string]any{
			{"duration": 0.05, "colors": colors[:11]},
			{"duration": 0.05, "colors": colors[:11]},
		}},
		{"invalid colour", []map[string]any{
			{"duration": 0.05, "colors": append([]string{"000000"}, colors[1:]...)},
			{"duration": 0.05, "colors": colors},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadStockRingAnimation(writeStockFrames(t, "bad.json", tc.frames),
				StockRingOptions{Entries: 12, AllowLevelPalette: true}); err == nil {
				t.Fatal("malformed asset accepted")
			}
		})
	}
	zero := []map[string]any{
		{"duration": 0, "colors": colors},
		{"duration": 0, "colors": colors},
	}
	if _, err := LoadStockRingAnimation(writeStockFrames(t, "ready.json", zero),
		StockRingOptions{Entries: 12}); err == nil {
		t.Fatal("zero-duration non-listening Mini asset accepted")
	}
	thirteen := make([]string, 13)
	for i := range thirteen {
		thirteen[i] = "#000001"
	}
	if _, err := LoadStockRingAnimation(writeStockFrames(t, "listening.json", []map[string]any{
		{"duration": 0, "colors": thirteen},
		{"duration": 0, "colors": thirteen},
	}), StockRingOptions{Entries: 13}); err == nil {
		t.Fatal("zero-duration Fat asset accepted")
	}
	if _, err := LoadStockRingAnimation(writeStockFrames(t, "ready.json", []map[string]any{
		{"duration": 0.05, "colors": colors},
		{"duration": 0.05, "colors": colors},
	}), StockRingOptions{Entries: 13}); err == nil {
		t.Fatal("Fat loader accepted the Mini 12-entry layout")
	}
	a, err := LoadStockRingAnimation(writeStockFrames(t, "listening.json", zero),
		StockRingOptions{Entries: 12, AllowLevelPalette: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SetIntro(a); err == nil {
		t.Fatal("level-indexed table accepted as an intro")
	}
	if err := a.SetIntro(nil); err == nil {
		t.Fatal("nil intro accepted")
	}
}

// TestMiniAssistantStatesUseTwelveEntryAssets pins all four timed Mini states
// to identity-ordered 12-entry replay through the existing presets.
func TestMiniAssistantStatesUseTwelveEntryAssets(t *testing.T) {
	cases := []struct {
		preset   string
		duration float64
		color    string
		want     backend.RGB
	}{
		{"system.ring.assistant.ready", 0.02, "#002000", backend.RGB{G: 32}},
		{"system.ring.assistant.thinking", 0.03, "#000020", backend.RGB{B: 32}},
		{"system.ring.assistant.speaking", 0.04, "#002020", backend.RGB{G: 32, B: 32}},
		{"system.ring.assistant.error", 0.05, "#200000", backend.RGB{R: 32}},
	}
	animations := map[string]*StockRingAnimation{}
	for _, tc := range cases {
		colors := make([]string, 12)
		for i := range colors {
			colors[i] = tc.color
		}
		frames := []map[string]any{
			{"duration": tc.duration, "colors": colors},
			{"duration": tc.duration, "colors": colors},
		}
		a, err := LoadStockRingAnimation(writeStockFrames(t, tc.preset+".json", frames), StockRingOptions{Entries: 12})
		if err != nil {
			t.Fatal(err)
		}
		animations[tc.preset] = a
	}
	m := NewManager(ids.NewClock(), nil, nil)
	m.SetStockRingAnimations(animations)
	p := m.Open("light.ring.main", "app", "run", Ring)
	defer m.Close(p)
	for _, tc := range cases {
		if err := m.Update(p, RingEffect(tc.preset, nil)); err != nil {
			t.Fatal(err)
		}
		px, ok := p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart)
		if !ok || px[0] != tc.want || px[11] != tc.want {
			t.Fatalf("%s frame = %v, want %v", tc.preset, px, tc.want)
		}
		looped, _ := p.RenderRing(backend.RingCaps{PixelCount: 12}, p.effectStart+uint64(tc.duration*1e9)+1)
		if looped[0] != tc.want {
			t.Fatalf("%s loop = %v, want %v", tc.preset, looped, tc.want)
		}
	}
}
