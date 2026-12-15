package daemon

import (
	"context"
	"slices"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/audio"
	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/presentations"
	"capsulad/internal/routing"
	"capsulad/internal/settings"
)

// feedbackTestDaemon builds the routing/presentation surface the framework
// feedback cues use, without starting hardware loops. It is enough to exercise
// overlay ownership and expiry directly.
func feedbackTestDaemon(t *testing.T, infos ...*frameworkv1.ResourceInfo) *Daemon {
	t.Helper()
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	pres := presentations.NewManager(clock, logs, nil)
	router := routing.New(clock, logs, pres)
	d := &Daemon{
		ctx: context.Background(), clock: clock, logs: logs, pres: pres, router: router,
		resources: map[string]*frameworkv1.ResourceInfo{},
	}
	for _, info := range infos {
		d.resources[info.ResourceId] = info
		switch info.Kind {
		case frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY:
			router.SetResourceClass(info.ResourceId, "display")
		case frameworkv1.ResourceKind_RESOURCE_LED_RING:
			router.SetResourceClass(info.ResourceId, "ring")
		}
	}
	return d
}

// The segment and ring use independent captures but share a generation: a
// repeated step extends both, zero remains a real digit with an empty ring,
// and cancellation restores both selected baselines.
func TestMiniVolumeRingAndSegmentLifecycle(t *testing.T) {
	const ringID, segmentID = "light.ring.main", "display.segment.front"
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		&frameworkv1.ResourceInfo{ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY})
	d.dev = backend.NewSimulator(backend.SimulatorOptions{})
	d.showVolumeOSD(50)
	d.osdMu.Lock()
	first, ringPres, segmentPres := d.osdGen, d.osdRingPres, d.osdPres
	ringCapture, segmentCapture := d.osdRingCapture, d.osdCapture
	if d.osdTimer != nil {
		d.osdTimer.Stop()
	}
	d.osdMu.Unlock()
	if ringPres == nil || ringCapture == "" || segmentPres == nil || segmentCapture == "" {
		t.Fatal("missing volume captures")
	}
	pixels, ok := ringPres.RenderRing(d.dev.Ring().Caps(), d.clock.NowNS())
	if !ok || len(pixels) != 12 {
		t.Fatalf("ring frame = %v", pixels)
	}
	for i, pixel := range pixels {
		want := backend.RGB{}
		if i < 6 {
			want.G = 255
		}
		if pixel != want {
			t.Fatalf("pixel %d = %v, want %v", i, pixel, want)
		}
	}
	d.showVolumeOSD(0)
	d.osdMu.Lock()
	ringPres, segmentPres = d.osdRingPres, d.osdPres
	if d.osdTimer != nil {
		d.osdTimer.Stop()
	}
	d.osdMu.Unlock()
	d.expireVolumeOSD(first)
	d.osdMu.Lock()
	liveRing, liveSegment := d.osdRingPres, d.osdPres
	d.osdMu.Unlock()
	if liveRing != ringPres || liveSegment != segmentPres || liveRing == nil || liveSegment == nil {
		t.Fatal("stale expiry removed new captures")
	}
	pixels, ok = ringPres.RenderRing(d.dev.Ring().Caps(), d.clock.NowNS())
	if !ok {
		t.Fatal("zero ring not rendered")
	}
	for _, p := range pixels {
		if p != (backend.RGB{}) {
			t.Fatalf("zero ring = %v", pixels)
		}
	}
	cells, _, _, ok := segmentPres.RenderSegment(d.dev.Segment().Caps())
	if !ok || !slices.Equal(cells, volumeCells(0)) {
		t.Fatalf("zero segment = %v", cells)
	}
	d.hideVolumeOSD()
	d.osdMu.Lock()
	released := d.osdRingPres == nil && d.osdRingCapture == "" && d.osdPres == nil && d.osdCapture == ""
	d.osdMu.Unlock()
	if !released {
		t.Fatal("volume captures survived cancellation")
	}
	if d.router.Current(ringID).SelectedCaptureID != "" || d.router.Current(segmentID).SelectedCaptureID != "" {
		t.Fatal("volume capture remains selected")
	}
}

func TestMiniVolumePreservesMicrophoneRingCapture(t *testing.T) {
	const ringID, segmentID = "light.ring.main", "display.segment.front"
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		&frameworkv1.ResourceInfo{ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY})
	d.dev = backend.NewSimulator(backend.SimulatorOptions{})
	d.user = mustUserStore(t, d.logs)
	indicator := d.pres.Open(ringID, "listening.app", "run", presentations.Ring)
	if err := d.pres.Update(indicator, presentations.RingFrame([]backend.RGB{{R: 255}})); err != nil {
		t.Fatal(err)
	}
	capture, err := d.router.Acquire(ringID, indicator.AppID, indicator.RunID, indicator.ID, routing.TouchNone)
	if err != nil {
		t.Fatal(err)
	}
	if !d.indicationActive(indicator.AppID) {
		t.Fatal("listening indication not visible")
	}
	d.showVolumeOSD(45)
	d.osdMu.Lock()
	ringPres, segmentPres := d.osdRingPres, d.osdPres
	if d.osdTimer != nil {
		d.osdTimer.Stop()
	}
	d.osdMu.Unlock()
	if ringPres == nil || segmentPres == nil {
		t.Fatal("missing volume presentations")
	}
	if d.router.Current(ringID).SelectedCaptureID != capture.ID || !d.indicationActive(indicator.AppID) {
		t.Fatal("volume displaced microphone indication")
	}
	cells, _, _, ok := segmentPres.RenderSegment(d.dev.Segment().Caps())
	if !ok || !slices.Equal(cells, volumeCells(45)) {
		t.Fatalf("volume segment = %v", cells)
	}
	d.hideVolumeOSD()
	d.router.Release(capture.ID, indicator.AppID, indicator.RunID)
}

func TestMiniVolumeYieldsDuringBaselineMicrophoneAdmission(t *testing.T) {
	const ringID, segmentID = "light.ring.main", "display.segment.front"
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		&frameworkv1.ResourceInfo{ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY})
	d.dev = backend.NewSimulator(backend.SimulatorOptions{})
	d.user = mustUserStore(t, d.logs)
	indicator := d.pres.Open(ringID, "listening.app", "run", presentations.Ring)
	if err := d.pres.Update(indicator, presentations.RingFrame([]backend.RGB{{R: 255}})); err != nil {
		t.Fatal(err)
	}
	d.router.SetDefault(ringID, indicator.AppID)
	d.audio = audio.NewManager(d.ctx, d.clock, d.logs, d.dev.Audio(), audio.Options{
		IndicationActive: d.indicationActive,
		IndicationCue: func(string) error {
			d.showVolumeOSD(65)
			if !d.indicationActive(indicator.AppID) {
				t.Error("volume interrupted admission cue")
			}
			return nil
		},
	})
	defer d.audio.Close()
	d.showVolumeOSD(45)
	if d.indicationActive(indicator.AppID) {
		t.Fatal("volume did not cover baseline before admission")
	}
	d.beginVolumeMicAdmission()
	if !d.indicationActive(indicator.AppID) {
		t.Fatal("admission did not restore baseline")
	}
	capture, err := d.audio.StartCapture(indicator.AppID, indicator.RunID, audio.CaptureEndpoint, backend.AudioFormat{}, 0, "", "")
	d.endVolumeMicAdmission()
	if err != nil {
		t.Fatalf("baseline microphone capture denied: %v", err)
	}
	defer d.audio.StopCapture(capture.ID())
	d.showVolumeOSD(70)
	if !d.indicationActive(indicator.AppID) {
		t.Fatal("volume interrupted active capture")
	}
	d.osdMu.Lock()
	segment := d.osdPres
	if d.osdTimer != nil {
		d.osdTimer.Stop()
	}
	d.osdMu.Unlock()
	if segment == nil {
		t.Fatal("missing segment feedback during capture")
	}
	cells, _, _, ok := segment.RenderSegment(d.dev.Segment().Caps())
	if !ok || !slices.Equal(cells, volumeCells(70)) {
		t.Fatalf("segment = %v", cells)
	}
	d.hideVolumeOSD()
}

// TestVolumeOSDSupersededTimerKeepsOverlay covers a volume step that lands
// exactly as the previous overlay expires: the old callback is already
// running when the new timer is installed, so it must not tear down the fresh
// percentage.
func TestVolumeOSDSupersededTimerKeepsOverlay(t *testing.T) {
	const segmentID = "display.segment.front"
	d := feedbackTestDaemon(t, &frameworkv1.ResourceInfo{
		ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY,
	})

	d.showVolumeOSD(35)
	d.osdMu.Lock()
	firstTimer, firstGen := d.osdTimer, d.osdGen
	captureID := d.osdCapture
	overlay := d.osdPres
	d.osdMu.Unlock()
	if firstTimer == nil || captureID == "" || overlay == nil {
		t.Fatalf("volume overlay did not open (timer=%v capture=%q pres=%v)", firstTimer, captureID, overlay)
	}
	if sel := d.router.Current(segmentID); sel.SelectedCaptureID != captureID {
		t.Fatalf("volume overlay is not selected: %+v", sel)
	}

	d.showVolumeOSD(60)
	d.osdMu.Lock()
	secondTimer, secondGen := d.osdTimer, d.osdGen
	d.osdMu.Unlock()
	if secondTimer == nil || secondTimer == firstTimer {
		t.Fatal("a new volume step did not replace the overlay timer")
	}
	// The test drives expiry explicitly so a slow run cannot fire the real
	// timers first; the callbacks are the same ones production installs.
	firstTimer.Stop()
	secondTimer.Stop()

	// The stale callback lost the race with the newer volume step.
	d.expireVolumeOSD(firstGen)
	d.osdMu.Lock()
	liveCapture, liveOverlay := d.osdCapture, d.osdPres
	d.osdMu.Unlock()
	if liveCapture != captureID || liveOverlay != overlay {
		t.Fatal("a superseded expiry cleared the live volume overlay")
	}
	if sel := d.router.Current(segmentID); sel.SelectedCaptureID != captureID {
		t.Fatalf("superseded expiry released the live capture: %+v", sel)
	}
	cells, colonTop, colonBottom, ok := overlay.RenderSegment(backend.SegmentCaps{DigitCount: 4, SegmentsPerDigit: 7, SupportsColon: true})
	if !ok || colonTop || colonBottom || !slices.Equal(cells, volumeCells(60)) {
		t.Fatalf("overlay shows %v/%v/%v, want the newest percentage %v", cells, colonTop, colonBottom, volumeCells(60))
	}

	// Its own generation still releases the overlay and the capture.
	d.expireVolumeOSD(secondGen)
	d.osdMu.Lock()
	releasedCapture, releasedOverlay, releasedTimer := d.osdCapture, d.osdPres, d.osdTimer
	d.osdMu.Unlock()
	if releasedCapture != "" || releasedOverlay != nil || releasedTimer != nil {
		t.Fatalf("overlay state survived expiry: capture=%q pres=%v timer=%v", releasedCapture, releasedOverlay, releasedTimer)
	}
	if _, ok := d.pres.Get(overlay.ID); ok {
		t.Fatal("volume overlay presentation survived expiry")
	}
	if sel := d.router.Current(segmentID); sel.SelectedCaptureID != "" {
		t.Fatalf("volume overlay capture survived expiry: %+v", sel)
	}
}

// TestResetAutoLevelsDropsOnlyChangedModes pins the brightness cache
// invalidation: a level sampled in an earlier automatic period must not carry
// over a mode change, while an unchanged automatic resource keeps its fade.
func TestResetAutoLevelsDropsOnlyChangedModes(t *testing.T) {
	const (
		displayID = "display.segment.front"
		ringID    = "light.ring.main"
	)
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: displayID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY},
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
	)
	d.autoLvl = map[string]float64{displayID: 0.9, ringID: 0.7}

	prev := &settings.UserSettings{BrightnessMode: map[string]string{ringID: settings.BrightnessAuto}}
	next := &settings.UserSettings{BrightnessMode: map[string]string{
		displayID: settings.BrightnessAuto, ringID: settings.BrightnessAuto,
	}}
	d.resetAutoLevels(prev, next)
	if _, ok := d.autoLvl[displayID]; ok {
		t.Fatal("enabling auto brightness kept the level from the constant period")
	}
	if _, ok := d.autoLvl[ringID]; !ok {
		t.Fatal("unchanged automatic brightness lost its animated level")
	}

	// The first applied snapshot has no predecessor and must not clear state.
	d.autoLvl[displayID] = 0.4
	d.resetAutoLevels(nil, next)
	if _, ok := d.autoLvl[displayID]; !ok {
		t.Fatal("the first settings snapshot cleared the brightness cache")
	}

	// Removing the auto entry is a switch back to a constant brightness.
	d.resetAutoLevels(next, &settings.UserSettings{BrightnessMode: map[string]string{ringID: settings.BrightnessAuto}})
	if _, ok := d.autoLvl[displayID]; ok {
		t.Fatal("switching to constant brightness kept a stale automatic level")
	}
	if _, ok := d.autoLvl[ringID]; !ok {
		t.Fatal("constant-mode display disturbed the automatic ring level")
	}
}

// TestMutedIndicatorLifetimeFollowsSettingsChange covers changing the muted
// indication policy while the microphone stays muted: the new lifetime must
// replace the old one immediately instead of waiting for the next mute toggle.
func TestMutedIndicatorLifetimeFollowsSettingsChange(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)

	setIndicator := func(mode settings.MutedIndicatorMode, delayMS uint32) {
		t.Helper()
		if err := d.writeUserSettings([]string{"muted_microphone_indicator"}, func(v *settings.UserSettings) {
			v.MutedIndicator = mode
			v.MutedIndicatorDelayMS = delayMS
		}); err != nil {
			t.Fatal(err)
		}
	}
	sim := simulatorOf(t, d)
	bright := func() bool { return matchesMuteRing(sim.RingSnapshot(), 5, 3, 255) }
	dim := func() bool { return matchesMiniDimMuteRing(sim.RingSnapshot()) }

	setIndicator(settings.MutedUntilUnmute, 30000)
	d.setMuted(true)
	waitFor(t, 3*time.Second, "full Mini mute indication", bright)

	// A delay change takes effect without a new mute edge. Interrupt the
	// fade in progress with Never; its old completion must not dim the ring.
	setIndicator(settings.MutedDelay, 500)
	waitFor(t, 3*time.Second, "Mini ring fading out", func() bool {
		d.indicatorMu.Lock()
		expired := d.micTimer == nil
		d.indicatorMu.Unlock()
		frame := sim.RingSnapshot()
		if !expired || len(frame.Pixels) != 12 {
			return false
		}
		level := frame.Pixels[5].R
		return level > 0 && level < 255 && matchesMuteRing(frame, 5, 3, level)
	})
	setIndicator(settings.MutedUntilUnmute, 30000)
	waitFor(t, 3*time.Second, "full indication restored", bright)

	setIndicator(settings.MutedDelay, 300)
	waitFor(t, 3*time.Second, "Mini 50% inner and 25% outer rear pixels after the delay", dim)
	if !d.audio.Muted() {
		t.Fatal("dimming changed the mute state")
	}

	setIndicator(settings.MutedUntilUnmute, 30000)
	waitFor(t, 3*time.Second, "full indication restored from dim", bright)
	setIndicator(settings.MutedImmediate, 30000)
	waitFor(t, 3*time.Second, "immediate mode also uses the dim pattern", dim)

	d.setMuted(false)
	waitFor(t, 3*time.Second, "unmute returns ownership to the selected ring app", func() bool {
		return !d.audio.Muted() && d.router.Current("light.ring.main").SelectedAppID == ringAppID
	})
}

func matchesMiniDimMuteRing(frame backend.RingFrame) bool {
	want := [12]backend.RGB{1: {R: 128}, 2: {R: 64}, 10: {R: 64}, 11: {R: 128}}
	if len(frame.Pixels) != len(want) {
		return false
	}
	for i, px := range frame.Pixels {
		if px != want[i] {
			return false
		}
	}
	return true
}

func TestMuteDimRingPixelsAlignment(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset float64
		want   [12]backend.RGB
	}{
		{"Mini pixel zero at 12:00", 0, [12]backend.RGB{1: {R: 128}, 2: {R: 64}, 10: {R: 64}, 11: {R: 128}}},
		{"half-step offset pixel zero at 12:30", 15, [12]backend.RGB{0: {R: 128}, 1: {R: 64}, 10: {R: 64}, 11: {R: 128}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := muteDimRingPixels(12, tc.offset, 1)
			for i, px := range got {
				if px != tc.want[i] {
					t.Fatalf("pixel %d = %+v, want %+v", i, px, tc.want[i])
				}
			}
		})
	}
}

// TestRapidMuteToggleKeepsIndication covers unmuting and muting again before
// the unmute fade finishes: the fade belongs to the mute period that ended and
// must not release the indication for the new one.
func TestRapidMuteToggleKeepsIndication(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)

	if err := d.writeUserSettings([]string{"muted_microphone_indicator"}, func(v *settings.UserSettings) {
		v.MutedIndicator = settings.MutedUntilUnmute
		v.MutedIndicatorDelayMS = 30000
	}); err != nil {
		t.Fatal(err)
	}
	indicatorActive := func() bool {
		d.indicatorMu.Lock()
		defer d.indicatorMu.Unlock()
		return d.micCaptureID != ""
	}
	d.setMuted(true)
	waitFor(t, 3*time.Second, "muted indication", indicatorActive)

	d.setMuted(false)
	d.setMuted(true)
	// The unmute fade runs for six 40 ms steps, so a stale fade would have
	// released the capture well before this check.
	time.Sleep(700 * time.Millisecond)
	if !d.audio.Muted() {
		t.Fatal("rapid mute toggle did not leave the microphone muted")
	}
	if !indicatorActive() {
		t.Fatal("the unmute fade released the indication of the next mute period")
	}
}

// TestTimezoneChangeKeepsBuiltinClockState covers a device timezone change:
// the compiled-in clock follows the zone in place, so its running stopwatch
// and timers must survive. The timezone restart path only relaunches external
// apps, whose environment is fixed at launch.
func TestTimezoneChangeKeepsBuiltinClockState(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitFor(t, 5*time.Second, "clock app running", func() bool {
		if d.builtins == nil || d.builtins.clock == nil {
			return false
		}
		d.builtins.clock.mu.Lock()
		defer d.builtins.clock.mu.Unlock()
		return d.builtins.clock.running
	})

	app := d.builtins.clock
	app.stopwatchCommand("StopwatchStart")
	started := app.startTimer(600_000, "tea")
	if started == nil || started.TimerId == "" {
		t.Fatal("clock did not start a timer")
	}
	runID := d.SystemAppRunID(clockAppID)

	if err := d.writeUserSettings([]string{"timezone"}, func(v *settings.UserSettings) {
		v.Timezone = "Asia/Shanghai"
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "clock follows the device timezone", func() bool {
		app.mu.Lock()
		defer app.mu.Unlock()
		return app.deviceTZ == "Asia/Shanghai"
	})

	runs := d.sup.List(clockAppID)
	if len(runs) != 1 || runs[0].RunID != runID || !runs[0].Virtual {
		t.Fatalf("timezone change restarted the built-in clock: %+v", runs)
	}
	app.mu.Lock()
	tmr, ok := app.timers[started.TimerId]
	stopwatchRunning := app.stopwatch.running
	app.mu.Unlock()
	if !ok || tmr.status != timerRunning {
		t.Fatal("timezone change cleared a running timer")
	}
	if !stopwatchRunning {
		t.Fatal("timezone change stopped the stopwatch")
	}
}

// TestRingAppStopStartRestoresBaseline covers the selected compiled-in ring app
// being stopped and recovered in place: the stopped run's baseline closes and
// the new run must reopen a baseline presentation that routing selects, not
// stay silent after the old one closed. The recovery is the observable state:
// a stopped selected provider is restarted by the daemon, so waiting for a
// momentarily empty selection races the in-place restart and misses it on a
// fast machine.
func TestRingAppStopStartRestoresBaseline(t *testing.T) {
	d := startEmptyDaemon(t, shortTempDir(t))
	waitForAppSelection(t, d, "light.ring.main", ringAppID)
	before := d.router.Current("light.ring.main")
	if before.SelectedPresentation == "" {
		t.Fatal("ring baseline is not selected before stop")
	}
	firstRun, ok := d.sup.Get(d.SystemAppRunID(ringAppID))
	if !ok {
		t.Fatal("initial ring run is missing")
	}

	if !d.Stop(firstRun.RunID) {
		t.Fatal("ring run was not stopped")
	}
	waitFor(t, 5*time.Second, "ring baseline reopened by the recovered run", func() bool {
		run, ok := d.sup.ReadyRun(ringAppID)
		if !ok || run.RunID == firstRun.RunID {
			return false
		}
		sel := d.router.Current("light.ring.main")
		if sel.SelectedAppID != ringAppID || sel.SelectedPresentation == "" ||
			sel.SelectedPresentation == before.SelectedPresentation {
			return false
		}
		p, ok := d.pres.Get(sel.SelectedPresentation)
		return ok && p.Ready()
	})
	if _, ok := d.pres.Get(before.SelectedPresentation); ok {
		t.Fatal("the stopped run's baseline presentation survived")
	}
}

func TestQuietCaptureRingSegmentClearedOnMicAdmission(t *testing.T) {
	const ringID, segmentID = "light.ring.main", "display.segment.front"
	d := feedbackTestDaemon(t,
		&frameworkv1.ResourceInfo{ResourceId: ringID, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		&frameworkv1.ResourceInfo{ResourceId: segmentID, Kind: frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY})
	d.dev = backend.NewSimulator(backend.SimulatorOptions{})

	ringPres := d.pres.Open(ringID, routing.SystemAppID, "", presentations.Ring)
	ringPres.CaptureOnly = true
	if err := d.pres.Update(ringPres, presentations.RingFrame([]backend.RGB{{R: 1}})); err != nil {
		t.Fatal(err)
	}
	segmentPres := d.pres.Open(segmentID, routing.SystemAppID, "", presentations.Segment)
	segmentPres.CaptureOnly = true
	if err := d.pres.Update(segmentPres, presentations.SegmentFrame([]uint16{1}, true)); err != nil {
		t.Fatal(err)
	}

	ringCap, err := d.router.AcquireQuiet(ringID, routing.SystemAppID, "", ringPres.ID, routing.TouchNone)
	if err != nil {
		t.Fatal(err)
	}
	segmentCap, err := d.router.AcquireQuiet(segmentID, routing.SystemAppID, "", segmentPres.ID, routing.TouchNone)
	if err != nil {
		t.Fatal(err)
	}

	d.router.SetDefault(ringID, routing.SystemAppID)
	d.router.SetDefault(segmentID, routing.SystemAppID)
	if sel := d.router.Current(ringID); sel.SelectedCaptureID != ringCap.ID {
		t.Fatal("quiet ring capture did not select its presentation")
	}
	if sel := d.router.Current(segmentID); sel.SelectedCaptureID != segmentCap.ID {
		t.Fatal("quiet segment capture did not select its presentation")
	}

	d.beginVolumeMicAdmission()
	for _, c := range []*routing.Capture{ringCap, segmentCap} {
		for _, cap := range d.router.ActiveCaptures(c.ResourceID) {
			if cap.ID == c.ID {
				t.Fatalf("quiet capture %s survived microphone admission", c.ID)
			}
		}
	}
	if sel := d.router.Current(ringID); sel.SelectedPresentation == ringPres.ID {
		t.Fatal("released quiet ring presentation reused as baseline")
	}
	if sel := d.router.Current(segmentID); sel.SelectedPresentation == segmentPres.ID {
		t.Fatal("released quiet segment presentation reused as baseline")
	}

	// Reject while admission is active.
	if _, err := d.acquireAppCapture(routing.SystemAppID, "", ringID, ringPres.ID, routing.TouchNone, true); err == nil {
		t.Fatal("quiet capture accepted during microphone admission")
	}
	d.endVolumeMicAdmission()

	// Reject while a microphone indication is active.
	d.indicatorMu.Lock()
	d.micCaptureID = "mic"
	d.indicatorMu.Unlock()
	if _, err := d.acquireAppCapture(routing.SystemAppID, "", segmentID, segmentPres.ID, routing.TouchNone, true); err == nil {
		t.Fatal("quiet capture accepted during microphone indication")
	}
	d.indicatorMu.Lock()
	d.micCaptureID = ""
	d.indicatorMu.Unlock()
}
