package daemon

import (
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/manifest"
	"capsulad/internal/presentations"
	"capsulad/internal/presets"
	"capsulad/internal/routing"
	"capsulad/internal/settings"
)

// reconcileStaleSelections clears provider selections that name packages which
// are not installed, and entries for resources this device no longer has. The
// settings document stays authoritative otherwise: only a reference that cannot
// resolve is removed, and each removal is logged so an operator can see why the
// selection changed. Wake-word bindings are reported but not rewritten, because
// an empty AppID there means "use the selected assistant", not "disabled".
func (d *Daemon) reconcileStaleSelections() {
	// Single-app mode ignores provider selections by deployment policy; leaving
	// them untouched keeps a later normal boot from losing the administrator's
	// previous choices.
	if d.cfg.SingleApp != "" {
		return
	}
	snap := d.user.Get()
	v := snap.Values
	patch := v
	var fields []string

	if v.DefaultAssistantAppID != "" {
		if _, ok := d.reg.Get(v.DefaultAssistantAppID); !ok {
			d.logs.Warnf("daemon", "", "clearing default assistant %q: application is not installed", v.DefaultAssistantAppID)
			patch.DefaultAssistantAppID = ""
			fields = append(fields, "default_assistant_app_id")
		}
	}
	if len(v.DefaultAppByResource) > 0 {
		keys := make([]string, 0, len(v.DefaultAppByResource))
		for resourceID := range v.DefaultAppByResource {
			keys = append(keys, resourceID)
		}
		sort.Strings(keys)
		next := make(map[string]string, len(v.DefaultAppByResource))
		cleared := false
		for _, resourceID := range keys {
			appID := v.DefaultAppByResource[resourceID]
			if _, ok := d.resources[resourceID]; !ok {
				d.logs.Warnf("daemon", "", "dropping default application %q for unknown resource %s", appID, resourceID)
				cleared = true
				continue
			}
			next[resourceID] = appID
			if appID == "" {
				continue
			}
			if _, ok := d.reg.Get(appID); !ok {
				d.logs.Warnf("daemon", "", "clearing default application %q for %s: application is not installed", appID, resourceID)
				next[resourceID] = ""
				cleared = true
			}
		}
		if cleared {
			patch.DefaultAppByResource = next
			fields = append(fields, "default_app_by_resource")
		}
	}
	for _, entry := range v.Wakewords {
		if entry.AppID == "" {
			continue
		}
		if _, ok := d.reg.Get(entry.AppID); !ok {
			d.logs.Warnf("daemon", "", "wake word %q is bound to application %q, which is not installed", entry.ModelID, entry.AppID)
		}
	}
	if len(fields) == 0 {
		return
	}
	if _, err := d.user.Update(snap.Revision, patch, fields); err != nil {
		d.logs.Warnf("daemon", "", "could not reconcile stale provider selections: %v", err)
	}
}

// seedDefaults selects an installed provider on first run without overriding
// an explicit user choice. The compiled-in clock and ring apps are in the same
// registry as packages. Provides hints only populate dropdowns; they never
// grant capabilities.
func (d *Daemon) seedDefaults() {
	// An existing settings document is authoritative. Both an absent map
	// entry and an empty value mean the user selected no provider; neither
	// is permission to re-enable a provider at the next restart.
	if _, err := os.Stat(filepath.Join(d.cfg.DataDir, "settings.json")); err == nil {
		return
	} else if !os.IsNotExist(err) {
		d.logs.Warnf("daemon", "", "could not inspect settings before seeding providers: %v", err)
		return
	}
	snap := d.user.Get()
	patch := snap.Values
	changed := false
	var fields []string
	for _, info := range d.resources {
		var want string
		switch info.Kind {
		case frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY:
			want = "segment_display_provider"
		case frameworkv1.ResourceKind_RESOURCE_LED_RING:
			want = "led_ring_controller"
		default:
			continue
		}
		if patch.DefaultAppByResource[info.ResourceId] != "" {
			continue
		}
		if appID := d.preferredProvider(want); appID != "" {
			if patch.DefaultAppByResource == nil {
				patch.DefaultAppByResource = map[string]string{}
			}
			patch.DefaultAppByResource[info.ResourceId] = appID
			changed = true
		}
	}
	if patch.DefaultAssistantAppID == "" {
		if appID := d.preferredProvider("voice_assistant"); appID != "" {
			patch.DefaultAssistantAppID = appID
			changed = true
		}
	}
	if !changed {
		return
	}
	fields = []string{"default_app_by_resource", "default_assistant_app_id"}
	if _, err := d.user.Update(snap.Revision, patch, fields); err != nil {
		d.logs.Warnf("daemon", "", "could not seed default providers: %v", err)
	}
}

// preferredProvider returns an installed provider for a capability. External
// packages win over compiled-in system apps, so a user-installed clock or ring
// controller is selected on first run; built-ins remain the fallback on a
// device with no such package.
func (d *Daemon) preferredProvider(want string) string {
	var builtin string
	for _, app := range d.reg.List() {
		if !hasProvide(app.Manifest.Provides, want) {
			continue
		}
		if app.Manifest.Entrypoint.Runtime != manifest.RuntimeBuiltin {
			return app.Manifest.ID
		}
		if builtin == "" {
			builtin = app.Manifest.ID
		}
	}
	return builtin
}

func hasProvide(list []string, want string) bool {
	for _, p := range list {
		if p == want {
			return true
		}
	}
	return false
}

// watchSettings applies every durable settings snapshot to live subsystems.
func (d *Daemon) watchSettings() {
	_, ch, cancel := d.user.Watch()
	defer cancel()
	for {
		select {
		case <-d.ctx.Done():
			return
		case snap, ok := <-ch:
			if !ok {
				return
			}
			d.applySettings(snap)
		}
	}
}

func (d *Daemon) applySettings(snap settings.UserSnapshot) {
	v := snap.Values
	prev := d.lastApplied
	for _, info := range d.resources {
		switch info.Kind {
		case frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY, frameworkv1.ResourceKind_RESOURCE_LED_RING:
			id := v.DefaultAppByResource[info.ResourceId]
			if (info.Kind == frameworkv1.ResourceKind_RESOURCE_LED_RING && v.RingBaselineOff) ||
				(info.Kind == frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY && v.ClockBaselineOff) {
				id = ""
			}
			d.router.SetDefault(info.ResourceId, id)
		}
	}
	d.router.SetDefault("role.voice_assistant", v.DefaultAssistantAppID)
	d.reconcileProviderRuns(prev, v)
	if d.discovery != nil && (prev == nil || prev.Hostname != v.Hostname) {
		if err := d.discovery.Apply(d.ctx, v.Hostname); err != nil {
			d.logs.Warnf("mdns", "", "advertise hostname %q: %v", v.Hostname, err)
		}
	}
	if d.launcher != nil {
		d.launcher.SetTimezone(v.Timezone)
	}
	if d.builtins != nil && d.builtins.clock != nil {
		d.builtins.clock.setDeviceTimezone(v.Timezone)
	}
	if d.builtins != nil && d.builtins.ring != nil {
		d.builtins.ring.setDeviceTimezone(v.Timezone)
	}
	timezoneChanged := prev != nil && prev.Timezone != v.Timezone
	d.applyEffectiveMicMute()
	d.applyBluetoothSettings(d.user.Get().Values)
	d.forgetBluetoothGain()
	// This snapshot may be older than a direct key/Bluetooth/AirPlay change
	// already committed; apply the durable master, not this queued field.
	d.applyLatestMasterVolume()
	d.wake.SetEnabled(v.WakewordEnabled)
	d.applyEffectiveMicMute()
	// Per-word enablement and binding are settings, not engine state: applying
	// them refreshes the advertised models only, so a toggle takes effect on the
	// next activation without a re-subscribe or a warm-up.
	d.refreshWakewordModels()

	// The muted indication mirrors the current mute state and its configured
	// lifetime. Changing the mode or delay while the microphone stays muted
	// must apply immediately; waiting for the next toggle would leave the old
	// lifetime (for example an indication that never hides, or a stale timer)
	// in effect for the whole mute period.
	indicatorChanged := prev != nil &&
		(prev.MutedIndicator != v.MutedIndicator || prev.MutedIndicatorDelayMS != v.MutedIndicatorDelayMS)
	if indicatorChanged {
		d.refreshMicIndicator()
	}
	d.updateSystemRing()
	// A cached sensor level belongs to the mode it was sampled in. Dropping it
	// when the mode changes keeps a re-enabled automatic display from adopting
	// the level from an earlier automatic period before the next sample.
	d.resetAutoLevels(prev, &v)
	d.autoMu.Lock()
	night := d.night
	d.autoMu.Unlock()
	if night.run != "" && d.assistantAppID() != night.app {
		bound := false
		for _, b := range v.Wakewords {
			if b.Enabled && b.AppID == night.app {
				bound = true
				break
			}
		}
		if !bound {
			d.releaseClockNight(night.run)
		}
	}
	d.wakeOutput("")

	d.lastApplied = &v
	if timezoneChanged {
		// A running app keeps the TZ it was launched with, so the new device
		// timezone only takes effect on the next launch.
		d.restartBootAppsForTimezone()
	}
	if prev == nil || !sameStringMap(prev.DefaultAppByResource, v.DefaultAppByResource) ||
		prev.DefaultAssistantAppID != v.DefaultAssistantAppID || !sameBindings(prev.Wakewords, v.Wakewords) {
		for _, appID := range v.DefaultAppByResource {
			d.ensureRunning(appID)
		}
		d.ensureRunning(v.DefaultAssistantAppID)
		// A newly bound app has to be running to receive its word.
		for _, entry := range v.Wakewords {
			if entry.AppID != "" {
				d.ensureRunning(entry.AppID)
			}
		}
	}
}

// sameBindings compares the per-word list, distinguishing the legacy nil state
// from an explicit empty list.
func sameBindings(a, b []settings.WakewordBinding) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// restartBootAppsForTimezone stops every running external app and starts the
// boot set again so it picks up the new TZ. Launch refuses while a run is still
// registered, so the restart waits for each stop to complete before relaunching.
// Compiled-in apps are skipped: they run in the daemon's environment and the
// clock already followed the zone through setDeviceTimezone. Ad-hoc runs are
// left alone; their next invocation launches them with the new environment.
func (d *Daemon) restartBootAppsForTimezone() {
	if d.sup == nil {
		return
	}
	var stopped []string
	seen := map[string]bool{}
	for _, run := range d.sup.List("") {
		// Compiled-in apps run inside the daemon, so they inherit no TZ
		// environment: the clock already received the new zone through
		// setDeviceTimezone, which keeps running timers and a monotonic
		// stopwatch. Stopping them here would clear that state, and
		// startBootApps deliberately never relaunches built-ins.
		if run.Virtual {
			continue
		}
		if seen[run.AppID] {
			continue
		}
		seen[run.AppID] = true
		stopped = append(stopped, run.AppID)
		d.sup.StopApp(run.AppID)
	}
	tz := d.user.Get().Values.Timezone
	if len(stopped) == 0 {
		d.logs.Infof("daemon", "", "timezone changed to %q; compiled-in apps follow it in place", tz)
		return
	}
	d.logs.Infof("daemon", "", "timezone changed to %q; restarting %d app(s) to apply it", tz, len(stopped))
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			pending := false
			for _, appID := range stopped {
				if len(d.sup.List(appID)) > 0 {
					pending = true
					break
				}
			}
			if !pending {
				break
			}
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		d.startBootApps()
		d.logs.Infof("daemon", "", "restarted boot applications for timezone %q", tz)
	}()
}

func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func (d *Daemon) ringResourceID() string {
	for _, info := range d.resources {
		if info.Kind == frameworkv1.ResourceKind_RESOURCE_LED_RING {
			return info.ResourceId
		}
	}
	return ""
}

func (d *Daemon) indicatorResourceID() string {
	for _, info := range d.resources {
		if info.Kind == frameworkv1.ResourceKind_RESOURCE_INDICATOR {
			return info.ResourceId
		}
	}
	return ""
}

// updateMicIndicator applies the user-selected mute feedback policy with system
// captures. It never changes mute state and is distinct from the app microphone
// watchdog.
func (d *Daemon) updateMicIndicator(muted bool) {
	if muted {
		d.startMicIndicator()
		return
	}
	d.indicatorMu.Lock()
	gen := d.nextMicIndicatorGenerationLocked()
	active := d.micCaptureID != "" || d.micTopCaptureID != ""
	d.indicatorMu.Unlock()
	if active {
		go d.fadeOutMicIndicatorGen(gen, false)
	}
}

// indicatorParams builds the muted indication: red on the bottom three pixels,
// because pixel 0 is the top of the ring and indices advance clockwise. A short
// fade keeps the transition from snapping, matching the stock agent.
func indicatorParams(fadeIn, intensity float64) presets.Params {
	return presets.Params{
		"color": rgb(255, 0, 0), "start": int64(5), "count": int64(3),
		"intensity": intensity, "fade_in": fadeIn,
	}
}

func cloneParams(in presets.Params) presets.Params {
	out := make(presets.Params, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (d *Daemon) startMicIndicator() {
	ringID := d.ringResourceID()
	// A muted microphone indication must never be covered by a quiet output.
	// Release quiet captures before asserting the indicator; osdMu guards the
	// admission/activity state and the router calls are non-blocking.
	d.osdMu.Lock()
	defer d.osdMu.Unlock()
	for _, info := range d.resources {
		if info.Kind != frameworkv1.ResourceKind_RESOURCE_SEGMENT_DISPLAY && info.Kind != frameworkv1.ResourceKind_RESOURCE_LED_RING {
			continue
		}
		for _, c := range d.router.ActiveCaptures(info.ResourceId) {
			if c.Quiet {
				d.router.Release(c.ID, c.AppID, c.RunID)
			}
		}
	}
	snap := d.user.Get().Values
	d.indicatorMu.Lock()
	defer d.indicatorMu.Unlock()
	gen := d.nextMicIndicatorGenerationLocked()
	d.startMicTopIndicatorLocked()
	if ringID == "" {
		return
	}
	immediate := snap.MutedIndicator == settings.MutedImmediate
	if immediate && d.profile().MuteIndicator.ReleaseRingWhenDimmed {
		d.releaseMicRingLocked("dimmed")
		return
	}
	if d.micIndicator == nil {
		pres, err := d.openAppPresentation(routing.SystemAppID, "", ringID)
		if err != nil {
			d.logs.Errorf("daemon", "", "muted indication presentation: %v", err)
			return
		}
		d.micIndicator = pres
	}
	indicator := d.profile().MuteIndicator
	const muteFadeIn = 0.25
	params := indicatorParams(muteFadeIn, 1)
	if indicator.Count > 0 {
		params["start"], params["count"] = indicator.Start, indicator.Count
	}
	params, err := presets.ValidateParams(mustPreset("system.ring.indicator"), params)
	if err != nil {
		d.logs.Errorf("daemon", "", "muted indication: %v", err)
		return
	}
	// A policy change replaces the current pattern and invalidates any fade.
	d.micParams = params
	d.micRingDimmed = immediate
	fadeIn := muteFadeIn
	if immediate {
		fadeIn = 0
	}
	if err := d.setMicRingLevelLocked(1, fadeIn); err != nil {
		d.logs.Errorf("daemon", "", "muted indication: %v", err)
		return
	}
	if d.micCaptureID == "" {
		cap, err := d.acquireAppCapture(routing.SystemAppID, "", ringID, d.micIndicator.ID, routing.TouchNone, false)
		if err != nil {
			d.logs.Errorf("daemon", "", "muted indication capture: %v", err)
			return
		}
		d.micCaptureID = cap.ID
		d.logs.Infof("daemon", "", "microphone muted indication active (capture=%s mode=%d)", cap.ID, snap.MutedIndicator)
	}
	if !immediate && snap.MutedIndicator != settings.MutedUntilUnmute {
		delay := time.Duration(snap.MutedIndicatorDelayMS) * time.Millisecond
		if delay <= 0 {
			delay = 30 * time.Second
		}
		d.micTimer = time.AfterFunc(delay, func() { d.fadeOutMicIndicatorGen(gen, true) })
	}
}

// startMicTopIndicatorLocked lights the separate top indicator red until unmute,
// independently of how long the ring stays bright.
func (d *Daemon) startMicTopIndicatorLocked() {
	topID := d.indicatorResourceID()
	if topID == "" {
		return
	}
	if d.micIndicatorTop == nil {
		pres, err := d.openAppPresentation(routing.SystemAppID, "", topID)
		if err != nil {
			d.logs.Warnf("daemon", "", "muted top indication presentation: %v", err)
			return
		}
		d.micIndicatorTop = pres
	}
	if err := d.updateAppPresentation(routing.SystemAppID, "", d.micIndicatorTop,
		presentations.IndicatorFrame(backend.RGB{R: 255})); err != nil {
		d.logs.Warnf("daemon", "", "muted top indication: %v", err)
		return
	}
	if d.micTopCaptureID == "" {
		cap, err := d.acquireAppCapture(routing.SystemAppID, "", topID, d.micIndicatorTop.ID, routing.TouchNone, false)
		if err != nil {
			d.logs.Warnf("daemon", "", "muted top indication capture: %v", err)
			return
		}
		d.micTopCaptureID = cap.ID
	}
}

// nextMicIndicatorGenerationLocked invalidates a pending timeout or fade before
// changing policy or mute state, even if a callback already started.
func (d *Daemon) nextMicIndicatorGenerationLocked() uint64 {
	if d.micTimer != nil {
		d.micTimer.Stop()
		d.micTimer = nil
	}
	d.micGen++
	return d.micGen
}

// muteDimRingPixels renders the dimmed microphone indication as two pairs
// symmetric around 12:00. With pixel 0 centered at 12:00, the pairs flank
// pixel 0 at indices 1/n-1 and 2/n-2. With a half-step offset (Fat's 12:30
// pixel 0), 12:00 lies between the last pixel and pixel 0, so the pairs are
// 0/n-1 and 1/n-2.
func muteDimRingPixels(pixels int, offsetDegrees, level float64) []backend.RGB {
	out := make([]backend.RGB, pixels)
	if pixels < 4 {
		return out
	}
	innerA, innerB := 1, pixels-1
	outerA, outerB := 2, pixels-2
	if offsetDegrees >= 180/float64(pixels) {
		innerA, innerB = 0, pixels-1
		outerA, outerB = 1, pixels-2
	}
	red := backend.RGB{R: 255}
	out[innerA] = scaleColor(red, 0.5*level)
	out[innerB] = out[innerA]
	out[outerA] = scaleColor(red, 0.25*level)
	out[outerB] = out[outerA]
	return out
}

func (d *Daemon) setMicRingLevelLocked(level, fadeIn float64) error {
	d.micRingLevel = level
	var frame presentations.Content
	if d.micRingDimmed {
		n := int(d.resources[d.micIndicator.ResourceID].GetRing().GetPixelCount())
		pixels := muteDimRingPixels(n, d.profile().LED.RingPixelZeroOffsetDegrees, level)
		frame = presentations.RingFrame(pixels)
	} else {
		params := cloneParams(d.micParams)
		params["intensity"] = level
		params["fade_in"] = fadeIn
		frame = presentations.RingEffect("system.ring.indicator", params)
	}
	return d.updateAppPresentation(routing.SystemAppID, "", d.micIndicator, frame)
}

// A timeout fades only the bright ring; the separate top light must stay red
// while muted. On unmute, fade the remaining indication and release both
// resources. Every frame and terminal transition belongs to the same generation.
func (d *Daemon) fadeOutMicIndicatorGen(gen uint64, dim bool) {
	const steps = 6
	var ringLevel float64
	for i := 1; i <= steps; i++ {
		d.indicatorMu.Lock()
		if d.micGen != gen {
			d.indicatorMu.Unlock()
			return
		}
		if i == 1 {
			if dim {
				d.micTimer = nil
			}
			ringLevel = d.micRingLevel
		}
		level := 1 - float64(i)/steps
		if d.micCaptureID != "" {
			_ = d.setMicRingLevelLocked(ringLevel*level, 0)
		}
		if !dim && d.micTopCaptureID != "" {
			_ = d.updateAppPresentation(routing.SystemAppID, "", d.micIndicatorTop,
				presentations.IndicatorFrame(scaleColor(backend.RGB{R: 255}, level)))
		}
		d.indicatorMu.Unlock()
		time.Sleep(40 * time.Millisecond)
	}

	d.indicatorMu.Lock()
	defer d.indicatorMu.Unlock()
	if d.micGen != gen {
		return
	}
	if !dim {
		d.releaseMicIndicatorLocked("unmuted")
	} else if d.profile().MuteIndicator.ReleaseRingWhenDimmed {
		d.releaseMicRingLocked("dimmed")
	} else if d.micCaptureID != "" {
		d.micRingDimmed = true
		_ = d.setMicRingLevelLocked(1, 0)
	}
}

func (d *Daemon) releaseMicRingLocked(reason string) {
	if d.micCaptureID != "" {
		d.releaseAppCapture(routing.SystemAppID, "", d.micCaptureID)
		d.micCaptureID = ""
		d.logs.Infof("daemon", "", "muted ring indication released (%s)", reason)
	}
	if d.micIndicator != nil {
		d.closeAppPresentation(routing.SystemAppID, "", d.micIndicator)
		d.micIndicator = nil
	}
}

func (d *Daemon) releaseMicIndicatorLocked(reason string) {
	d.nextMicIndicatorGenerationLocked()
	d.releaseMicRingLocked(reason)
	if d.micTopCaptureID != "" {
		d.releaseAppCapture(routing.SystemAppID, "", d.micTopCaptureID)
		d.micTopCaptureID = ""
	}
	if d.micIndicatorTop != nil {
		_ = d.updateAppPresentation(routing.SystemAppID, "", d.micIndicatorTop, presentations.Blank())
		d.closeAppPresentation(routing.SystemAppID, "", d.micIndicatorTop)
		d.micIndicatorTop = nil
	}
}

func mustPreset(id string) presets.Info {
	info, ok := presets.Lookup(id)
	if !ok {
		panic("missing built-in preset " + id)
	}
	return *info
}

func rgb(r, g, b uint8) backend.RGB { return backend.RGB{R: r, G: g, B: b} }

// adjustVolume moves the master volume by whole percentage points, so the
// displayed value never drifts and the keypad steps stay exact. It reports
// whether the value changed; a ramp uses that to stop at a bound.
func (d *Daemon) adjustVolume(delta int) bool {
	snap := d.user.Get()
	pct := int(math.Round(snap.Values.MasterVolume*100)) + delta
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	next := float64(pct) / 100
	changed := next != snap.Values.MasterVolume
	if err := d.applyMasterVolume(next); err != nil {
		d.logs.Warnf("daemon", "", "could not update master volume: %v", err)
		return false
	}
	d.logs.Infof("daemon", "", "master volume %d%%", pct)
	// Apply before the cue so the tick is heard at the new level, then show
	// the percentage for a moment. During a fast ramp the cue is throttled so
	// steps do not turn into a buzz; the last step of a tap always plays.
	if d.cueAllowed() {
		d.playVolumeCue()
	}
	d.showVolumeOSD(pct)
	return changed
}

// cueAllowed throttles the volume tick to at most one per 80 ms.
func (d *Daemon) cueAllowed() bool {
	d.cueMu.Lock()
	defer d.cueMu.Unlock()
	if time.Since(d.lastCue) < 80*time.Millisecond {
		return false
	}
	d.lastCue = time.Now()
	return true
}

// writeUserSettings applies one mutation with bounded CAS retries.
func (d *Daemon) writeUserSettings(fields []string, mutate func(*settings.UserSettings)) error {
	var last error
	for i := 0; i < 3; i++ {
		snap := d.user.Get()
		patch := snap.Values
		mutate(&patch)
		if _, err := d.user.Update(snap.Revision, patch, fields); err == nil {
			return nil
		} else {
			last = err
		}
	}
	return last
}

func (d *Daemon) audioState() *frameworkv1.AudioState {
	state, _, _ := d.watchAudioState()
	return state
}

func (d *Daemon) watchAudioState() (*frameworkv1.AudioState, <-chan struct{}, <-chan struct{}) {
	var wake bool
	var wakeChanged <-chan struct{}
	if d.wake != nil {
		wake, wakeChanged = d.wake.WatchEnabled()
	}
	state := d.audio.Controls()
	return &frameworkv1.AudioState{
		MasterVolume: state.Volume, MicrophoneMuted: state.Muted,
		MicrophoneMuteIsHardware: state.Hardware, WakewordEnabled: wake,
	}, state.Changed, wakeChanged
}

func (d *Daemon) setMuted(muted bool) {
	if err := d.applyMicrophoneMute(muted); err != nil {
		d.logs.Warnf("daemon", "", "could not update microphone mute: %v", err)
		return
	}
	d.logs.Infof("daemon", "", "microphone muted=%v", muted)
}

// updateSystemRing reasserts the ring app's baseline after lifecycle changes.
// The app owns its content and reasserts it only when the rendered signature
// changed; explicit captures still take priority while held.
func (d *Daemon) updateSystemRing() {
	if d.builtins != nil && d.builtins.ring != nil {
		d.builtins.ring.reassert()
	}
}
