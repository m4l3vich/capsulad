package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"capsulad/sdk/capsulad"
)

const stockLEDRingPixels = 12

func TestStockNightLightPalette(t *testing.T) {
	for _, tc := range []struct{ color, mode, palette, effect string }{{"turquoise", "breathing", "#00732F", "breathe"}, {"rgb(255, 0, 1)", "static", "#FF0001", "static"}, {"#00F", "", "#00000F", "static"}} {
		got, _, err := (stockLight{Mode: tc.mode, Color: tc.color}).ringValues()
		if err != nil || got["effect"] != tc.effect || got["palette"] != tc.palette || (tc.effect == "breathe" && got["speed"] != float64(1)) {
			t.Fatalf("%v: %v %v", tc, got, err)
		}
	}
	if _, _, err := (stockLight{Color: "red", Mode: "unknown"}).ringValues(); err == nil {
		t.Fatal("unknown mode applied")
	}
}
func TestParseStockLEDRingAnimationMapping(t *testing.T) {
	payload := []byte(`{
		"type":"led_animation",
		"frames":[
			{"duration":0.5,"colors":["#FF0000","#0F0","rgb(1, 2, 3)","#102030"]},
			{"duration":1.5,"colors":["#000000"],"brightness":[9,8,7]}
		],
		"iteration_count":2
	}`)
	anim, err := parseStockLEDAnimation("led_animation", payload, stockLEDRingPixels)
	if err != nil {
		t.Fatal(err)
	}
	if anim.Iterations != 2 || len(anim.Frames) != 2 || anim.Frames[0].Duration != 500*time.Millisecond || anim.Frames[1].Duration != 1500*time.Millisecond {
		t.Fatalf("animation metadata = %+v", anim)
	}
	first := anim.Frames[0].Ring
	if len(first) != stockLEDRingPixels {
		t.Fatalf("ring pixels = %d", len(first))
	}
	want := []capsulad.RGB{
		{R: 255, G: 0, B: 0},
		{R: 0, G: 15, B: 0},
		{R: 1, G: 2, B: 3},
		{R: 16, G: 32, B: 48},
	}
	if !reflect.DeepEqual(first[:4], want) {
		t.Fatalf("ring pixels = %#v, want %#v", first[:4], want)
	}
	for i := 4; i < len(first); i++ {
		if first[i] != (capsulad.RGB{}) {
			t.Fatalf("unexpected pixel %d = %#v", i, first[i])
		}
	}
	if got := anim.Frames[1].Ring[0]; got != (capsulad.RGB{}) {
		t.Fatalf("brightness must be applied before colors; pixel 0 = %#v", got)
	}
	if !reflect.DeepEqual(anim.Frames[1].Ring[1:4], want[1:]) {
		t.Fatalf("partial frame pixels = %#v, want %#v", anim.Frames[1].Ring[1:4], want[1:])
	}
	for i := 4; i < len(anim.Frames[1].Ring); i++ {
		if anim.Frames[1].Ring[i] != (capsulad.RGB{}) {
			t.Fatalf("unexpected pixel %d = %#v", i, anim.Frames[1].Ring[i])
		}
	}
}

func TestParseStockLEDColorsOverrideBrightness(t *testing.T) {
	payload := []byte(`{"frames":[{"duration":1,"brightness":[9,8,7],"colors":["#010203"]}],"iteration_count":1}`)
	anim, err := parseStockLEDAnimation("led_animation", payload, stockLEDRingPixels)
	if err != nil {
		t.Fatal(err)
	}
	if got := anim.Frames[0].Ring[0]; got != (capsulad.RGB{R: 1, G: 2, B: 3}) {
		t.Fatalf("pixel 0 = %#v", got)
	}
}

func TestParseStockLEDPartialFrameRetainsChannels(t *testing.T) {
	brightness := make([]int, 36)
	for i := range brightness {
		brightness[i] = 5
	}
	first, _ := json.Marshal(brightness)
	payload := []byte(`{
		"frames":[
			{"duration":1,"brightness":` + string(first) + `},
			{"duration":1,"brightness":[10]}
		],
		"iteration_count":1
	}`)
	anim, err := parseStockLEDAnimation("led_animation", payload, stockLEDRingPixels)
	if err != nil {
		t.Fatal(err)
	}
	want := capsulad.RGB{R: 10, G: 5, B: 5}
	if got := anim.Frames[1].Ring[0]; got != want {
		t.Fatalf("pixel 0 = %#v, want %#v", got, want)
	}
	for i := 1; i < len(anim.Frames[1].Ring); i++ {
		if got := anim.Frames[1].Ring[i]; got != (capsulad.RGB{R: 5, G: 5, B: 5}) {
			t.Fatalf("pixel %d = %#v", i, got)
		}
	}
}

func TestParseStockLEDDigitsLayout(t *testing.T) {
	brightness := make([]int, stockLEDSegmentChannels)
	brightness[0] = 255
	brightness[1] = 1
	brightness[6] = 200
	brightness[7] = 1
	brightness[14] = 1
	brightness[16] = 1
	brightness[29] = 1
	raw, _ := json.Marshal(brightness)
	payload := []byte(`{"frames":[{"duration":2,"brightness":` + string(raw) + `}],"iteration_count":1}`)
	anim, err := parseStockLEDAnimation("led_digits_animation", payload, 0)
	if err != nil {
		t.Fatal(err)
	}
	frame := anim.Frames[0]
	if frame.Duration != 2*time.Second {
		t.Fatalf("duration = %v", frame.Duration)
	}
	wantCells := []uint16{1<<0 | 1<<1 | 1<<6, 1 << 0, 1 << 0, 1 << 6}
	if !reflect.DeepEqual(frame.Cells, wantCells) {
		t.Fatalf("cells = %#v, want %#v", frame.Cells, wantCells)
	}
	if !frame.ColonTop || frame.ColonBottom {
		t.Fatalf("colon = top %v bottom %v", frame.ColonTop, frame.ColonBottom)
	}
}

func TestParseStockLEDSecondsTiming(t *testing.T) {
	payload := []byte(`{
		"frames":[
			{"seconds":0.0,"brightness":[1]},
			{"seconds":0.1,"brightness":[1]},
			{"seconds":0.3,"brightness":[1]}
		],
		"iteration_count":1
	}`)
	anim, err := parseStockLEDAnimation("led_animation", payload, stockLEDRingPixels)
	if err != nil {
		t.Fatal(err)
	}
	got := []time.Duration{anim.Frames[0].Duration, anim.Frames[1].Duration, anim.Frames[2].Duration}
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 150 * time.Millisecond}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("durations = %v, want %v", got, want)
	}
	single, err := parseStockLEDAnimation("led_animation", []byte(`{"frames":[{"seconds":0.5,"brightness":[1]}],"iteration_count":1}`), 24)
	if err != nil {
		t.Fatal(err)
	}
	if single.Frames[0].Duration != 0 || len(single.Frames[0].Ring) != 24 {
		t.Fatalf("single seconds frame duration = %v, want 0", single.Frames[0].Duration)
	}
}

func TestParseStockLEDRejectsInvalidPayloads(t *testing.T) {
	tooManyColors := `[` + strings.Repeat(`"#000000",`, stockLEDMaxColors) + `"#000000"]`
	tooManyBrightness := `[` + strings.Repeat(`1,`, stockLEDMaxBrightness) + `1]`
	cases := []struct {
		name string
		typ  string
		body string
	}{
		{"bad json", "led_animation", `{`},
		{"trailing json", "led_animation", `{"frames":[],"iteration_count":1} {}`},
		{"unsupported type", "led_animation_other", `{"frames":[],"iteration_count":1}`},
		{"frames missing", "led_animation", `{"iteration_count":1}`},
		{"frames not array", "led_animation", `{"frames":{},"iteration_count":1}`},
		{"frames empty", "led_animation", `{"frames":[],"iteration_count":1}`},
		{"frame not object", "led_animation", `{"frames":[1],"iteration_count":1}`},
		{"iteration missing", "led_animation", `{"frames":[{"duration":1}]}`},
		{"iteration string", "led_animation", `{"frames":[{"duration":1}],"iteration_count":"1"}`},
		{"iteration zero", "led_animation", `{"frames":[{"duration":1}],"iteration_count":0}`},
		{"iteration negative", "led_animation", `{"frames":[{"duration":1}],"iteration_count":-1}`},
		{"iteration fractional", "led_animation", `{"frames":[{"duration":1}],"iteration_count":1.5}`},
		{"iteration huge", "led_animation", `{"frames":[{"duration":1}],"iteration_count":100000}`},
		{"missing timing", "led_animation", `{"frames":[{"colors":["#000000"]}],"iteration_count":1}`},
		{"too long", "led_animation", `{"frames":[{"duration":10}],"iteration_count":4}`},
		{"mixed timing", "led_animation", `{"frames":[{"duration":1},{"seconds":2}],"iteration_count":1}`},
		{"negative duration", "led_animation", `{"frames":[{"duration":-1}],"iteration_count":1}`},
		{"invalid seconds type", "led_animation", `{"frames":[{"seconds":"1"}],"iteration_count":1}`},
		{"non monotonic seconds", "led_animation", `{"frames":[{"seconds":1},{"seconds":0.5}],"iteration_count":1}`},
		{"bad color", "led_animation", `{"frames":[{"duration":1,"colors":["#GGGGGG"]}],"iteration_count":1}`},
		{"color not string", "led_animation", `{"frames":[{"duration":1,"colors":[1]}],"iteration_count":1}`},
		{"colors not array", "led_animation", `{"frames":[{"duration":1,"colors":"#000000"}],"iteration_count":1}`},
		{"too many colors", "led_animation", `{"frames":[{"duration":1,"colors":` + tooManyColors + `}],"iteration_count":1}`},
		{"too many brightness values", "led_digits_animation", `{"frames":[{"duration":1,"brightness":` + tooManyBrightness + `}],"iteration_count":1}`},
		{"brightness not array", "led_digits_animation", `{"frames":[{"duration":1,"brightness":1}],"iteration_count":1}`},
		{"brightness high", "led_digits_animation", `{"frames":[{"duration":1,"brightness":[256]}],"iteration_count":1}`},
		{"brightness low", "led_digits_animation", `{"frames":[{"duration":1,"brightness":[-1]}],"iteration_count":1}`},
		{"brightness string", "led_digits_animation", `{"frames":[{"duration":1,"brightness":["1"]}],"iteration_count":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseStockLEDAnimation(tc.typ, []byte(tc.body), stockLEDRingPixels); err == nil {
				t.Fatalf("expected error for %s", tc.body)
			}
		})
	}
}

func TestPlayStockLEDFramesOrderAndIterations(t *testing.T) {
	anim := &stockLEDAnimation{
		Iterations: 2,
		Frames: []stockLEDFrame{
			{Ring: []capsulad.RGB{{R: 1}}, Duration: 10 * time.Millisecond},
			{Ring: []capsulad.RGB{{R: 2}}, Duration: 20 * time.Millisecond},
		},
	}
	var sent []byte
	var waited []time.Duration
	err := playStockLEDFrames(context.Background(), anim,
		func(frame stockLEDFrame) error {
			sent = append(sent, frame.Ring[0].R)
			return nil
		},
		func(_ context.Context, duration time.Duration) error {
			waited = append(waited, duration)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sent, []byte{1, 2, 1, 2}) {
		t.Fatalf("sent = %v", sent)
	}
	wantWaits := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond}
	if !reflect.DeepEqual(waited, wantWaits) {
		t.Fatalf("waits = %v, want %v", waited, wantWaits)
	}
}

func TestPlayStockLEDFramesCancellationStops(t *testing.T) {
	anim := &stockLEDAnimation{Iterations: 3, Frames: []stockLEDFrame{{Duration: time.Second}, {Duration: time.Second}}}
	sends := 0
	stop := errors.New("stopped")
	err := playStockLEDFrames(context.Background(), anim,
		func(stockLEDFrame) error { sends++; return nil },
		func(_ context.Context, _ time.Duration) error {
			if sends == 2 {
				return stop
			}
			return nil
		})
	if !errors.Is(err, stop) || sends != 2 {
		t.Fatalf("err = %v sends = %d", err, sends)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sends = 0
	err = playStockLEDFrames(ctx, anim,
		func(stockLEDFrame) error { sends++; return nil },
		func(context.Context, time.Duration) error { return nil })
	if !errors.Is(err, context.Canceled) || sends != 0 {
		t.Fatalf("canceled err = %v sends = %d", err, sends)
	}
}
