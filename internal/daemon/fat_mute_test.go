package daemon

import (
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/backend/profile"
	"capsulad/internal/settings"
)

func TestFatPhysicalMicPreferencePreservation(t *testing.T) {
	d, cancel, _ := newTestDaemon(t)
	defer cancel()

	// Boot/unknown state fails closed.
	d.physicalMicMu.Lock()
	d.physicalMicKnown = false
	d.physicalMicMuted = true
	d.physicalMicMu.Unlock()
	if !d.effectiveMicMuted() {
		t.Fatal("unknown physical state must fail closed (muted)")
	}

	// Physical fail-closed must not overwrite the software preference.
	if err := d.applyMicrophoneMute(false); err != nil {
		t.Fatal(err)
	}
	if d.user.Get().Values.MicrophoneMuted {
		t.Fatal("software preference was overwritten")
	}
	if !d.effectiveMicMuted() {
		t.Fatal("effective mute lost physical fail-closed")
	}

	// Live enable persists preference while staying muted.
	if err := d.applyMicrophoneMute(true); err != nil {
		t.Fatal(err)
	}
	if !d.user.Get().Values.MicrophoneMuted {
		t.Fatal("software preference not persisted")
	}
	if !d.effectiveMicMuted() {
		t.Fatal("effective mute dropped")
	}

	// A physical unmute cannot override the software preference.
	d.handlePhysicalMicSwitch(1)
	if !d.user.Get().Values.MicrophoneMuted || !d.audio.Muted() {
		t.Fatal("physical unmute lost the software mute")
	}
	if err := d.applyMicrophoneMute(false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw   int
		muted bool
	}{
		{0, true}, {1, false}, {-1, true}, {1, false},
		{2, true}, {-2, true}, {1, false},
	} {
		d.handlePhysicalMicSwitch(tc.raw)
		waitFor(t, 3*time.Second, "physical mute transition", func() bool {
			_, wakeMuted, _, _ := d.wake.State()
			return d.effectiveMicMuted() == tc.muted && d.audio.Muted() == tc.muted && wakeMuted == tc.muted
		})
		if d.user.Get().Values.MicrophoneMuted {
			t.Fatalf("raw %d changed software preference", tc.raw)
		}
	}
}

func TestPhysicalSwitchRemainsResponsiveWhileReconciliationBlocked(t *testing.T) {
	d, cancel, _ := newTestDaemon(t)
	defer cancel()
	d.handlePhysicalMicSwitch(0)
	d.micMuteApplyMu.Lock()
	done := make(chan struct{})
	go func() {
		d.handlePhysicalMicSwitch(1)
		d.handlePhysicalMicSwitch(0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		d.micMuteApplyMu.Unlock()
		t.Fatal("switch reader blocked behind hardware reconciliation")
	}
	_, wakeMuted, _, _ := d.wake.State()
	if !d.audio.Muted() || !wakeMuted {
		d.micMuteApplyMu.Unlock()
		t.Fatal("mute edge did not immediately close admission and wakeword")
	}
	d.micMuteApplyMu.Unlock()
	waitFor(t, 3*time.Second, "coalesced physical mute", func() bool {
		_, wakeMuted, _, _ := d.wake.State()
		return d.effectiveMicMuted() && d.audio.Muted() && wakeMuted
	})
}

func TestPhysicalMuteIndicator(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	if err := d.writeUserSettings([]string{"muted_microphone_indicator"}, func(v *settings.UserSettings) {
		v.MutedIndicator = settings.MutedUntilUnmute
	}); err != nil {
		t.Fatal(err)
	}
	d.handlePhysicalMicSwitch(1)
	d.handlePhysicalMicSwitch(0)
	waitFor(t, 3*time.Second, "physical mute indicator", func() bool {
		d.indicatorMu.Lock()
		defer d.indicatorMu.Unlock()
		return d.micCaptureID != ""
	})
	d.handlePhysicalMicSwitch(1)
	waitFor(t, 3*time.Second, "physical unmute releases indicator", func() bool {
		d.indicatorMu.Lock()
		defer d.indicatorMu.Unlock()
		return d.micCaptureID == ""
	})
}

// Physical mute fades in on the Fat geometry. The dim timeout fades only
// the ring, yielding to the user's baseline without clearing the top light.
func TestFatMuteRingFrames(t *testing.T) {
	d, cancel, _ := newTestDaemonPrepared(t, func(d *Daemon) {
		p := profile.RK3308FatStock
		d.cfg.Profile = &p
	})
	defer cancel()
	if err := d.writeUserSettings([]string{"muted_microphone_indicator"}, func(v *settings.UserSettings) {
		v.MutedIndicator = settings.MutedDelay
		v.MutedIndicatorDelayMS = 900
	}); err != nil {
		t.Fatal(err)
	}
	d.handlePhysicalMicSwitch(1)
	waitFor(t, 3*time.Second, "physical unmute", func() bool {
		d.micMuteApplyMu.Lock()
		defer d.micMuteApplyMu.Unlock()
		return d.micStateInitialized && d.micPhysicalResolved && !d.lastMuted && !d.audio.Muted()
	})
	ringID := d.ringResourceID()
	waitForAppSelection(t, d, ringID, ringAppID)
	d.builtins.ring.applySettings(0, []settings.AppSettingView{
		{Key: "effect", Value: `"static"`, HasValue: true},
		{Key: "palette", Value: `"#0000ff"`, HasValue: true},
		{Key: "brightness", Value: "1", HasValue: true},
	})
	sim := simulatorOf(t, d)
	matchesBaseline := func() bool {
		pixels := sim.RingSnapshot().Pixels
		if len(pixels) != 12 {
			return false
		}
		for _, px := range pixels {
			if px != (backend.RGB{B: 255}) {
				return false
			}
		}
		return true
	}
	waitFor(t, 3*time.Second, "selected blue baseline", matchesBaseline)
	d.handlePhysicalMicSwitch(0)
	red := backend.RGB{R: 255}
	fadingRingWithTopRed := func() bool {
		frame := sim.RingSnapshot()
		if len(frame.Pixels) != 12 {
			return false
		}
		level := frame.Pixels[4].R
		return level > 0 && level < 255 && matchesMuteRing(frame, 4, 4, level) &&
			sim.IndicatorSnapshot().Color == red
	}
	waitFor(t, 3*time.Second, "Fat ring fading in alongside a red top indicator", fadingRingWithTopRed)
	waitFor(t, 3*time.Second, "four full red mute pixels", func() bool {
		return matchesMuteRing(sim.RingSnapshot(), 4, 4, 255)
	})
	waitFor(t, 3*time.Second, "Fat ring fading out without dimming the top indicator", fadingRingWithTopRed)
	waitFor(t, 3*time.Second, "selected baseline restored while the top indicator stays red", func() bool {
		return d.router.Current(ringID).SelectedAppID == ringAppID &&
			matchesBaseline() && sim.IndicatorSnapshot().Color == red
	})
	if !d.audio.Muted() {
		t.Fatal("dimming changed the mute state")
	}
	d.handlePhysicalMicSwitch(1)
	waitFor(t, 3*time.Second, "unmute releases the remaining top indicator", func() bool {
		return !d.audio.Muted() && matchesBaseline() &&
			d.router.Current(indicatorResource).SelectedCaptureID == "" &&
			sim.IndicatorSnapshot().Color == (backend.RGB{})
	})
}

func matchesMuteRing(frame backend.RingFrame, start, count int, red uint8) bool {
	if len(frame.Pixels) != 12 {
		return false
	}
	for i, px := range frame.Pixels {
		var want backend.RGB
		if (i-start+len(frame.Pixels))%len(frame.Pixels) < count {
			want.R = red
		}
		if px != want {
			return false
		}
	}
	return true
}