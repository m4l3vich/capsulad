package main

import (
	"fmt"
	"testing"
	"time"

	"capsulad/sdk/capsulad"
)

func TestCapabilitySelection(t *testing.T) {
	resources := []resourceInfo{
		{ResourceID: segmentResource, Kind: "RESOURCE_SEGMENT_DISPLAY", Available: true, Segment: &segmentCaps{DigitCount: 4}},
		{ResourceID: ringResource, Kind: "RESOURCE_LED_RING", Available: true, Ring: &ringCaps{PixelCount: 12}},
		{ResourceID: touchResource, Kind: "RESOURCE_TOUCH", Available: true, Touch: &touchCaps{FullPanel: true}},
	}
	if !hasSegment(findResource(resources, segmentResource, "RESOURCE_SEGMENT_DISPLAY")) {
		t.Fatal("Mini segment should be available")
	}
	if !hasRing(findResource(resources, ringResource, "RESOURCE_LED_RING")) {
		t.Fatal("Mini ring should be available")
	}
	if !hasTouch(findResource(resources, touchResource, "RESOURCE_TOUCH")) {
		t.Fatal("Mini touch should be available")
	}

	fat := []resourceInfo{
		{ResourceID: ringResource, Kind: "RESOURCE_LED_RING", Available: true, Ring: &ringCaps{PixelCount: 24, SupportsRGB: true}},
		{ResourceID: touchResource, Kind: "RESOURCE_TOUCH", Available: true, Touch: &touchCaps{FullPanel: true}},
	}
	if hasSegment(findResource(fat, segmentResource, "RESOURCE_SEGMENT_DISPLAY")) {
		t.Fatal("Fat segment should be skipped")
	}
	if !hasRing(findResource(fat, ringResource, "RESOURCE_LED_RING")) {
		t.Fatal("Fat ring should be available")
	}
	if !hasTouch(findResource(fat, touchResource, "RESOURCE_TOUCH")) {
		t.Fatal("Fat touch should be available")
	}
}

func TestRingPixelZeroOffsetDegrees(t *testing.T) {
	for _, tc := range []struct {
		platform string
		want     float64
	}{
		{"CAPSULA_MINI_ROCKCHIP_STOCK", 0},
		{"CAPSULA_MINI_AMLOGIC_STOCK", 0},
		{"CAPSULA_MINI_AMLOGIC_ALPINE", 0},
		{"FAT_ROCKCHIP_STOCK", 15},
		{"TARGET_PLATFORM_UNSPECIFIED", 0},
		{"", 0},
	} {
		if got := ringPixelZeroOffsetDegrees(tc.platform); got != tc.want {
			t.Fatalf("%s offset = %v, want %v", tc.platform, got, tc.want)
		}
	}
}

func TestReportToneFailureWithoutRing(t *testing.T) {
	a := &app{}
	a.reportToneFailure("microphone capture unavailable: %v", fmt.Errorf("denied"))
	if !a.redStart.IsZero() || !a.redUntil.IsZero() {
		t.Fatal("failure indicator state changed without a ring")
	}
}

func TestMuteModeAndSafety(t *testing.T) {
	for _, tc := range []struct {
		values []appSettingState
		want   bool
		bad    bool
	}{
		{nil, false, false},
		{[]appSettingState{{Key: "mute_observe", ValueJSON: "false", HasValue: true}}, false, false},
		{[]appSettingState{{Key: "mute_observe", ValueJSON: "true", HasValue: true}}, true, false},
		{[]appSettingState{{Key: "mute_observe", ValueJSON: "invalid", HasValue: true}}, false, true},
	} {
		got, err := muteObservation(tc.values)
		if got != tc.want || (err != nil) != tc.bad {
			t.Fatalf("settings %+v: got %v, %v", tc.values, got, err)
		}
	}
	for _, tc := range []struct {
		state   capsulad.AudioState
		allowed bool
	}{
		{capsulad.AudioState{}, true},
		{capsulad.AudioState{MicrophoneMuted: true}, false},
		{capsulad.AudioState{MicrophoneMuteIsHardware: true}, false},
	} {
		if muteAllowed(tc.state) != tc.allowed {
			t.Fatalf("state %+v: wrong safety decision", tc.state)
		}
	}
	if selectedCapture(capsulad.CaptureInfo{}) || !selectedCapture(capsulad.CaptureInfo{Selected: true}) {
		t.Fatal("capture selection not enforced")
	}
}

func TestTwoFingerTapSwitch(t *testing.T) {
	contact := func(id uint32, down bool, x float32) capsulad.RawTouchContact {
		return capsulad.RawTouchContact{ContactID: id, Touching: down, XNormalized: x, YNormalized: .5}
	}
	for _, tc := range []struct {
		name   string
		events [][]capsulad.RawTouchContact
		delay  time.Duration
		want   bool
	}{
		{"chord", [][]capsulad.RawTouchContact{{contact(1, true, .4)}, {contact(2, true, .6)}, {contact(1, false, .4)}, {contact(2, false, .6)}}, time.Millisecond, true},
		{"sequential", [][]capsulad.RawTouchContact{{contact(1, true, .4)}, {contact(1, false, .4)}, {contact(2, true, .6)}, {contact(2, false, .6)}}, time.Millisecond, false},
		{"movement", [][]capsulad.RawTouchContact{{contact(1, true, .4), contact(2, true, .6)}, {contact(1, false, .7), contact(2, false, .6)}}, time.Millisecond, false},
		{"held", [][]capsulad.RawTouchContact{{contact(1, true, .4), contact(2, true, .6)}, {contact(1, false, .4), contact(2, false, .6)}}, time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chord twoFingerTap
			now := uint64(time.Second)
			matched := false
			for _, contacts := range tc.events {
				matched = chord.report(&capsulad.RawTouchReport{Contacts: contacts, CoordinatesValid: true}, now) || matched
				now += uint64(tc.delay)
			}
			if matched != tc.want {
				t.Fatalf("matched = %v, want %v", matched, tc.want)
			}
		})
	}
}

func TestPressFrame(t *testing.T) {
	for _, pressed := range []bool{false, true} {
		for _, pixel := range pressFrame(3, pressed) {
			want := uint8(0)
			if pressed {
				want = 255
			}
			if pixel != (capsulad.RGB{R: want, G: want, B: want}) {
				t.Fatalf("pressed %v: pixel %+v", pressed, pixel)
			}
		}
	}
}

func TestPixelCheckPausesDuringTouch(t *testing.T) {
	start := time.Unix(1, 0)
	c := checkTimer{last: start}
	if got := c.update(start.Add(200*time.Millisecond), true); got != 200*time.Millisecond {
		t.Fatal(got)
	}
	if got := c.update(start.Add(2*time.Second), false); got != 200*time.Millisecond {
		t.Fatal(got)
	}
	if got := c.update(start.Add(2100*time.Millisecond), false); got != 300*time.Millisecond {
		t.Fatal(got)
	}
	if got := c.update(start.Add(2050*time.Millisecond), false); got != 300*time.Millisecond {
		t.Fatalf("older queued tick rewound check: %v", got)
	}
	if got := c.update(start.Add(2200*time.Millisecond), false); got != 400*time.Millisecond {
		t.Fatalf("older tick changed the next interval: %v", got)
	}
}
