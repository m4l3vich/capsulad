// Command hardwaretest is the foreground Hardware Test app for Capsula.
// It uses the available framework surfaces for visual, touch and audio tests.
//
// The app never writes hardware directly: all output goes through the
// framework's presentation and capture services, and the daemon's output loop
// is the physical writer. Stopping the run releases the presentations, the
// touch input subscription and the capture, restoring the configured clock and
// panel behaviour.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"capsulad/apps/hardwaretest/internal/testseq"
	"capsulad/sdk/capsulad"
)

const (
	deviceService     = "capsulad.framework.v1.DeviceService"
	segmentResource   = "display.segment.front"
	ringResource      = "light.ring.main"
	touchResource     = "touch.panel.main"
	speakerEndpoint   = "audio.output.speaker"
	frameInterval     = 33 * time.Millisecond
	toneStartDelay    = 3 * time.Second
	toneFrequencyHz   = 440.0
	toneAmplitude     = 0.2 // 20% of full scale, not the device master volume
	toneDuration      = 800 * time.Millisecond
	baselineDuration  = 250 * time.Millisecond
	recordingDuration = 1500 * time.Millisecond
	redFlashDuration  = 3 * time.Second
	callTimeout       = 5 * time.Second
)

type segmentCaps struct {
	DigitCount    uint32 `json:"digitCount"`
	SupportsColon bool   `json:"supportsColon"`
}

type ringCaps struct {
	PixelCount  uint32 `json:"pixelCount"`
	SupportsRGB bool   `json:"supportsRgb"`
}

type touchCaps struct {
	PartialGestures bool `json:"partialGesturesAvailable"`
	FullRaw         bool `json:"fullRawAvailable"`
	FullPanel       bool `json:"fullPanelAvailable"`
}

type resourceInfo struct {
	ResourceID string       `json:"resourceId"`
	Kind       string       `json:"kind"`
	Available  bool         `json:"available"`
	Segment    *segmentCaps `json:"segment,omitempty"`
	Ring       *ringCaps    `json:"ring,omitempty"`
	Touch      *touchCaps   `json:"touch,omitempty"`
}

type resourceList struct {
	Resources []resourceInfo `json:"resources"`
}

type deviceInfo struct {
	TargetPlatform string `json:"targetPlatform"`
}

type app struct {
	client *capsulad.Client

	segmentPres *capsulad.Presentation
	segmentCap  *capsulad.Capture
	ringPres    *capsulad.Presentation
	ringCap     *capsulad.Capture
	touchCap    *capsulad.Capture
	input       *capsulad.InputStream

	ringPixels                 int
	ringPixelZeroOffsetDegrees float64
	coordinateMode             bool
	partialAvailable           bool
	appID                      string
	muteStop                   <-chan error

	toneCancel context.CancelFunc
	toneDone   chan struct{}
	mu         sync.Mutex
	redStart   time.Time
	redUntil   time.Time
	frameSig   segmentSignature
}

type segmentSignature struct {
	cells       [4]uint16
	colonTop    bool
	colonBottom bool
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	env := capsulad.FromEnv()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	client, err := capsulad.Connect(ctx, env)
	if err != nil {
		log.Fatalf("hardwaretest: connect: %v", err)
	}
	defer client.Close()

	a := &app{client: client, appID: env.AppID}
	client.SetHandlers(capsulad.Handlers{
		Ready: func() {
			log.Printf("hardwaretest: ready app=%s run=%s", env.AppID, env.RunID)
			go a.run(ctx)
		},
		Invocation: func(_ context.Context, inv *capsulad.LaunchInvocation) {
			_ = client.NotifyInvocationResult(inv.ID, true, "already running; mode is fixed until restart")
		},
		Disconnected: func(err error) {
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("hardwaretest: disconnected: %v", err)
			}
		},
	})
	if err := client.Start(ctx); err != nil && ctx.Err() == nil {
		log.Printf("hardwaretest: bus stopped: %v", err)
	}
}

type appSettingState struct {
	Key       string `json:"key"`
	ValueJSON string `json:"valueJson"`
	HasValue  bool   `json:"hasValue"`
}

func muteObservation(values []appSettingState) (bool, error) {
	for _, value := range values {
		if value.Key == "mute_observe" && value.HasValue {
			switch value.ValueJSON {
			case "true":
				return true, nil
			case "false":
				return false, nil
			default:
				return false, errors.New("invalid mute_observe setting")
			}
		}
	}
	return false, nil
}

func (a *app) readMuteObservation(ctx context.Context) (bool, error) {
	var snapshot struct {
		Values []appSettingState `json:"values"`
	}
	request := struct {
		AppID string `json:"appId"`
	}{AppID: a.appID}
	if err := a.client.CallJSON(ctx, "", "capsulad.framework.v1.ApplicationConfigurationService", "Get", request, &snapshot, callTimeout); err != nil {
		return false, err
	}
	return muteObservation(snapshot.Values)
}

func selectedCapture(info capsulad.CaptureInfo) bool { return info.Selected }

func muteAllowed(state capsulad.AudioState) bool {
	return !state.MicrophoneMuted && !state.MicrophoneMuteIsHardware
}

func (a *app) requireUnmuted(ctx context.Context) error {
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	state, err := a.client.AudioState(callCtx)
	if err != nil {
		return fmt.Errorf("microphone state unavailable: %w", err)
	}
	if !muteAllowed(state) {
		return errors.New("microphone is muted; unmute before starting the ring test")
	}
	return nil
}

func (a *app) stopOnMute(ctx context.Context) <-chan error {
	stopped := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := a.requireUnmuted(ctx); err != nil {
					if ctx.Err() == nil {
						a.ringCap.Close()
						stopped <- err
					}
					return
				}
			}
		}
	}()
	return stopped
}

func (a *app) run(ctx context.Context) {
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	defer a.client.Close()
	observeMute, err := a.readMuteObservation(ctx)
	if err != nil {
		log.Printf("hardwaretest: app settings unavailable: %v", err)
		return
	}
	if observeMute {
		log.Printf("hardwaretest: mute observation mode: toggle the physical switch; no test captures or audio are opened")
		a.watchMute(ctx)
		return
	}
	if err := a.setup(ctx); err != nil {
		log.Printf("hardwaretest: unavailable: %v", err)
		a.shutdown()
		return
	}
	defer a.shutdown()

	defer func() {
		a.mu.Lock()
		cancel := a.toneCancel
		done := a.toneDone
		a.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if done != nil {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				log.Printf("hardwaretest: tone test did not finish before shutdown")
			}
		}
	}()

	log.Printf("hardwaretest: controls: hold a panel key or touch the panel; stop the app to leave")
	a.loop(ctx, a.muteStop)
	cancelRun()
}

func (a *app) setup(ctx context.Context) error {
	resources, err := a.listResources(ctx)
	if err != nil {
		return fmt.Errorf("list resources: %w", err)
	}
	segment := findResource(resources, segmentResource, "RESOURCE_SEGMENT_DISPLAY")
	if hasSegment(segment) {
		if err := a.openSegment(ctx); err != nil {
			return err
		}
		log.Printf("hardwaretest: segment display: active (%d digits)", segment.Segment.DigitCount)
	} else {
		log.Printf("hardwaretest: segment display: skip (not available)")
	}
	ring := findResource(resources, ringResource, "RESOURCE_LED_RING")
	if hasRing(ring) {
		a.ringPixels = int(ring.Ring.PixelCount)
		a.ringPixelZeroOffsetDegrees = ringPixelZeroOffsetDegrees(a.targetPlatform(ctx))
		a.coordinateMode = !hasSegment(segment) && ring.Ring.SupportsRGB
		if a.coordinateMode {
			if err := a.requireUnmuted(ctx); err != nil {
				return err
			}
		}
		if err := a.openRing(ctx); err != nil {
			return err
		}
		if a.coordinateMode {
			a.muteStop = a.stopOnMute(ctx)
		}
		log.Printf("hardwaretest: LED ring: active (%d pixels, pixel 0 offset %.0f° clockwise from 12:00)", a.ringPixels, a.ringPixelZeroOffsetDegrees)
		if a.coordinateMode {
			if a.ringPixels <= 64 {
				log.Printf("hardwaretest: RGB pixel check: logical pixels 0..%d, red/green/blue, 300ms per channel; observe orientation and color", a.ringPixels-1)
			} else {
				log.Printf("hardwaretest: RGB pixel check skipped: ring exceeds 64 pixels")
			}
		}
	} else {
		log.Printf("hardwaretest: LED ring: skip (not available)")
	}
	touch := findResource(resources, touchResource, "RESOURCE_TOUCH")
	if hasTouch(touch) {
		a.partialAvailable = a.coordinateMode && touch.Touch.PartialGestures
		if err := a.openTouch(ctx, capsulad.CaptureModeFullRaw); err != nil {
			return err
		}
		log.Printf("hardwaretest: touch capture: active (full-panel raw)")
	} else {
		log.Printf("hardwaretest: touch capture: skip (not available)")
	}
	log.Printf("hardwaretest: microphone: tested independently; capture is never bypassed")
	return nil
}

func (a *app) openSegment(ctx context.Context) error {
	pres, err := a.client.OpenPresentation(ctx, segmentResource)
	if err != nil {
		return fmt.Errorf("open segment presentation: %w", err)
	}
	a.segmentPres = pres
	a.frameSig = segmentSignature{}
	if err := a.writeSegment(testseq.Clock, false, false); err != nil {
		return fmt.Errorf("write segment frame: %w", err)
	}
	cap, err := a.client.OpenCapture(ctx, segmentResource, pres.ID(), capsulad.CaptureModeUnspecified)
	if err != nil {
		return fmt.Errorf("acquire segment capture: %w", err)
	}
	a.segmentCap = cap
	return nil
}

func (a *app) openRing(ctx context.Context) error {
	pres, err := a.client.OpenPresentation(ctx, ringResource)
	if err != nil {
		return fmt.Errorf("open ring presentation: %w", err)
	}
	a.ringPres = pres
	frame := testseq.RainbowChase(a.ringPixels, 0)
	if a.coordinateMode {
		if check, _, active := testseq.PixelCheck(a.ringPixels, 0); active {
			frame = check
		}
	}
	if err := pres.Ring(frame); err != nil {
		return fmt.Errorf("write ring frame: %w", err)
	}
	cap, err := a.client.OpenCapture(ctx, ringResource, pres.ID(), capsulad.CaptureModeUnspecified)
	if err != nil {
		return fmt.Errorf("acquire ring capture: %w", err)
	}
	a.ringCap = cap
	if !selectedCapture(cap.Info()) {
		return errors.New("ring capture was not selected")
	}
	if a.coordinateMode {
		if err := a.requireUnmuted(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) openTouch(ctx context.Context, mode capsulad.CaptureMode) error {
	cap, err := a.client.OpenCapture(ctx, touchResource, "", mode)
	if err != nil {
		return fmt.Errorf("acquire touch capture (%v): %w", mode, err)
	}
	a.touchCap = cap
	var input *capsulad.InputStream
	if mode == capsulad.CaptureModePartialGestures {
		input, err = a.client.WatchInputContacts(ctx, cap.ID())
	} else {
		input, err = a.client.WatchInput(ctx, cap.ID())
	}
	if err != nil {
		return fmt.Errorf("watch touch input: %w", err)
	}
	a.input = input
	return nil
}

func (a *app) loop(ctx context.Context, muteStop <-chan error) {
	started := time.Now()
	ticker := time.NewTicker(frameInterval)
	defer ticker.Stop()

	held := map[string]bool{}
	activeKey := ""
	toneStarted := false
	contactTouching := map[uint32]bool{}
	type point struct{ x, y float64 }
	contacts := map[uint32]point{}
	lastStep := -1
	var chord twoFingerTap
	rawKeys := 0
	switchPending := false
	checkClock := checkTimer{last: started}
	gestureMode := false
	checkDone := false
	toneDelay := toneStartDelay
	if a.coordinateMode && a.ringPixels <= 64 {
		toneDelay += time.Duration(a.ringPixels*3) * 300 * time.Millisecond
	}

	var inputEvents <-chan capsulad.InputEvent
	var inputDone <-chan struct{}
	if a.input != nil {
		inputEvents = a.input.Events()
		inputDone = a.input.Done()
	}
	var touchCapEvents <-chan capsulad.CaptureEvent
	var touchCapDone <-chan struct{}
	if a.touchCap != nil {
		touchCapEvents = a.touchCap.Events()
		touchCapDone = a.touchCap.Done()
	}
	var segmentCapDone, ringCapDone <-chan struct{}
	var ringCapEvents <-chan capsulad.CaptureEvent
	var segmentPresDone, ringPresDone <-chan struct{}
	if a.segmentCap != nil {
		segmentCapDone = a.segmentCap.Done()
	}
	if a.ringCap != nil {
		ringCapDone = a.ringCap.Done()
		ringCapEvents = a.ringCap.Events()
	}
	if a.segmentPres != nil {
		segmentPresDone = a.segmentPres.Done()
	}
	if a.ringPres != nil {
		ringPresDone = a.ringPres.Done()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case err := <-muteStop:
			log.Printf("hardwaretest: stopping ring test to protect microphone indicator: %v", err)
			return
		case <-inputDone:
			log.Printf("hardwaretest: touch input ended; stopping")
			return
		case <-touchCapDone:
			log.Printf("hardwaretest: full touch capture ended; stopping")
			return
		case <-segmentCapDone:
			log.Printf("hardwaretest: segment capture ended; stopping")
			return
		case <-ringCapDone:
			log.Printf("hardwaretest: ring capture ended; stopping")
			return
		case <-segmentPresDone:
			log.Printf("hardwaretest: segment presentation ended; stopping")
			return
		case <-ringPresDone:
			log.Printf("hardwaretest: ring presentation ended; stopping")
			return
		case event, ok := <-inputEvents:
			if !ok {
				log.Printf("hardwaretest: touch input subscription closed; stopping")
				return
			}
			if event.Gesture != nil {
				log.Printf("hardwaretest: gesture %s phase=%s", event.Gesture.GestureID, event.Gesture.Phase)
				if event.Gesture.GestureID == "cancelled" {
					chord = twoFingerTap{}
					clear(contactTouching)
					clear(contacts)
					clear(held)
					rawKeys = 0
					switchPending = false
					activeKey = ""
				}
			}
			if event.Key != nil {
				log.Printf("hardwaretest: key %s %s", event.Key.Key, keyState(event.Key.Pressed))
				if event.Key.Pressed {
					held[event.Key.Key] = true
					activeKey = event.Key.Key
				} else {
					delete(held, event.Key.Key)
					if event.Key.Key == activeKey {
						activeKey = anyHeld(held)
					}
				}
				if !gestureMode {
					if event.Key.Pressed {
						rawKeys++
					} else if rawKeys > 0 {
						rawKeys--
					}
				}
			}
			if event.Raw != nil {
				if gestureMode {
					clear(contactTouching)
					for _, c := range event.Raw.Contacts {
						if c.Touching {
							contactTouching[c.ContactID] = true
						}
					}
					if a.ringPres != nil {
						a.renderRing(time.Since(started), time.Now(), pressFrame(a.ringPixels, len(contactTouching) != 0), true)
					}
					continue
				}
				checkClock.update(time.Now(), len(contactTouching) > 0 || a.redActive(time.Now()))
				for _, c := range event.Raw.Contacts {
					prev, seen := contactTouching[c.ContactID]
					x, y := float64(c.XNormalized), float64(c.YNormalized)
					if c.Touching && event.Raw.CoordinatesValid && x >= 0 && x <= 1 && y >= 0 && y <= 1 {
						contacts[c.ContactID] = point{x, y}
					} else {
						delete(contacts, c.ContactID)
					}
					if !seen || prev != c.Touching {
						if c.Touching {
							contactTouching[c.ContactID] = true
						} else {
							delete(contactTouching, c.ContactID)
						}
						state := "release"
						if c.Touching {
							state = "press"
						}
						log.Printf("hardwaretest: touch contact id=%d %s x=%.4f y=%.4f coordsValid=%v",
							c.ContactID, state, c.XNormalized, c.YNormalized, event.Raw.CoordinatesValid)
					}
				}
				if a.partialAvailable && chord.report(event.Raw, event.MonotonicTimeNS) {
					switchPending = true
				}
				checkClock.update(time.Now(), len(contactTouching) > 0 || a.redActive(time.Now()))
				if a.coordinateMode && !gestureMode && a.ringPres != nil {
					var frame []capsulad.RGB
					var chosen uint32
					found := false
					for id, p := range contacts {
						if !found || id < chosen {
							chosen, found = id, true
							frame = testseq.TouchRing(a.ringPixels, p.x, p.y, a.ringPixelZeroOffsetDegrees)
						}
					}
					if frame == nil {
						frame = pressFrame(a.ringPixels, len(contactTouching) != 0)
					}
					a.renderRing(time.Since(started), time.Now(), frame, true)
				}
			}
			if switchPending && rawKeys == 0 {
				_ = a.input.Close()
				a.touchCap.Close()
				a.input, a.touchCap = nil, nil
				if err := a.openTouch(ctx, capsulad.CaptureModePartialGestures); err != nil {
					log.Printf("hardwaretest: switching to gesture logging: %v", err)
					return
				}
				gestureMode = true
				clear(held)
				clear(contactTouching)
				activeKey = ""
				inputEvents, inputDone = a.input.Events(), a.input.Done()
				touchCapEvents, touchCapDone = a.touchCap.Events(), a.touchCap.Done()
				log.Printf("hardwaretest: gesture logging active (partial capture); stop and restart for raw mode")
				if a.ringPres != nil {
					a.renderRing(time.Since(started), time.Now(), pressFrame(a.ringPixels, false), true)
				}
			}
		case event := <-touchCapEvents:
			if !event.Selected {
				log.Printf("hardwaretest: full touch capture released (%s); stopping", event.Reason)
				return
			}
		case event, ok := <-ringCapEvents:
			if !ok || !event.Selected {
				log.Printf("hardwaretest: ring capture released; stopping")
				return
			}
		case <-ticker.C:
			now := time.Now()
			elapsed := now.Sub(started)
			checkElapsed := checkClock.update(now, len(contactTouching) > 0 || gestureMode || a.redActive(now))
			if a.segmentPres != nil {
				a.renderSegment(elapsed, activeKey)
			}
			if a.ringPres != nil {
				var touchFrame []capsulad.RGB
				if a.coordinateMode {
					var chosen uint32
					found := false
					for id, p := range contacts {
						if !found || id < chosen {
							chosen, found = id, true
							touchFrame = testseq.TouchRing(a.ringPixels, p.x, p.y, a.ringPixelZeroOffsetDegrees)
						}
					}
					_, step, active := testseq.PixelCheck(a.ringPixels, uint64(checkElapsed))
					if !gestureMode && len(contactTouching) == 0 && !a.redActive(now) && active && step != lastStep {
						lastStep = step
						log.Printf("hardwaretest: RGB pixel=%d channel=%s", step/3, [...]string{"red", "green", "blue"}[step%3])
					} else if !gestureMode && len(contactTouching) == 0 && !a.redActive(now) && !active && !checkDone {
						checkDone = true
						log.Printf("hardwaretest: RGB pixel check ended; operator must judge orientation and color")
					}
				}
				if a.coordinateMode && !gestureMode && touchFrame == nil && len(contactTouching) > 0 {
					touchFrame = pressFrame(a.ringPixels, true)
				}
				if gestureMode {
					touchFrame = pressFrame(a.ringPixels, len(contactTouching) != 0)
				}
				a.renderRing(checkElapsed, now, touchFrame, gestureMode)
			}
			if !toneStarted && ((!a.coordinateMode || gestureMode) && elapsed >= toneDelay || a.coordinateMode && !gestureMode && checkElapsed >= toneDelay) {
				toneStarted = true
				toneCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				a.mu.Lock()
				a.toneCancel = cancel
				a.toneDone = done
				a.mu.Unlock()
				go func() {
					defer close(done)
					a.runToneTest(toneCtx)
				}()
			}
		}
	}
}

func (a *app) redActive(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.redStart.IsZero() && now.Before(a.redUntil)
}

// checkTimer accumulates only time for which the RGB check owns the ring.
type checkTimer struct {
	last    time.Time
	elapsed time.Duration
	paused  bool
}

func (c *checkTimer) update(now time.Time, paused bool) time.Duration {
	if now.Before(c.last) {
		now = c.last
	}
	if !c.paused {
		c.elapsed += now.Sub(c.last)
	}
	c.last, c.paused = now, paused
	return c.elapsed
}

// twoFingerTap waits for both lifts before handing the panel to partial capture.
type twoFingerTap struct {
	down    map[uint32]capsulad.RawTouchContact
	start   uint64
	count   int
	overlap bool
	invalid bool
}

func (t *twoFingerTap) report(report *capsulad.RawTouchReport, now uint64) bool {
	for _, c := range report.Contacts {
		start, exists := t.down[c.ContactID]
		if c.Touching && !exists {
			if t.down == nil {
				t.down = make(map[uint32]capsulad.RawTouchContact)
				t.start = now
			}
			t.down[c.ContactID] = c
			t.count++
			if len(t.down) == 2 {
				t.overlap = true
			}
			if t.count > 2 {
				t.invalid = true
			}
		} else if exists {
			dx, dy := c.XNormalized-start.XNormalized, c.YNormalized-start.YNormalized
			if !report.CoordinatesValid || dx > .1 || dx < -.1 || dy > .1 || dy < -.1 {
				t.invalid = true
			}
			if !c.Touching {
				delete(t.down, c.ContactID)
			}
		}
		if !report.CoordinatesValid {
			t.invalid = true
		}
	}
	if t.down != nil && len(t.down) == 0 {
		match := t.count == 2 && t.overlap && !t.invalid && now != 0 && now >= t.start && now-t.start <= uint64(400*time.Millisecond)
		*t = twoFingerTap{}
		return match
	}
	return false
}

func pressFrame(pixels int, pressed bool) []capsulad.RGB {
	frame := make([]capsulad.RGB, pixels)
	if pressed {
		for i := range frame {
			frame[i] = capsulad.RGB{R: 255, G: 255, B: 255}
		}
	}
	return frame
}

func keyState(pressed bool) string {
	if pressed {
		return "press"
	}
	return "release"
}

func anyHeld(held map[string]bool) string {
	for key := range held {
		return key
	}
	return ""
}

func (a *app) renderSegment(elapsed time.Duration, activeKey string) {
	var cells [4]uint16
	copy(cells[:], testseq.Clock)
	var colonTop, colonBottom bool
	if digit := testseq.KeyDigit(activeKey); digit > 0 {
		copy(cells[:], testseq.DigitFrame(digit))
	} else {
		colonTop, colonBottom = testseq.ColonDots(uint64(elapsed))
	}
	sig := segmentSignature{cells: cells, colonTop: colonTop, colonBottom: colonBottom}
	a.mu.Lock()
	changed := sig != a.frameSig
	if changed {
		a.frameSig = sig
	}
	a.mu.Unlock()
	if !changed {
		return
	}
	if err := a.writeSegment(cells[:], colonTop, colonBottom); err != nil {
		log.Printf("hardwaretest: write segment: %v", err)
	}
}

func (a *app) writeSegment(cells []uint16, colonTop, colonBottom bool) error {
	if a.segmentPres == nil {
		return errors.New("segment presentation is not open")
	}
	return a.segmentPres.SegmentDots(cells, colonTop, colonBottom)
}

func (a *app) renderRing(elapsed time.Duration, now time.Time, touchFrame []capsulad.RGB, gestureMode bool) {
	a.mu.Lock()
	redStart, redUntil := a.redStart, a.redUntil
	a.mu.Unlock()

	var frame []capsulad.RGB
	if !redStart.IsZero() && now.Before(redUntil) {
		frame = testseq.RedFlash(a.ringPixels, uint64(now.Sub(redStart)))
	} else if gestureMode {
		frame = touchFrame
	} else if a.coordinateMode {
		if touchFrame != nil {
			frame = touchFrame
		} else if check, _, active := testseq.PixelCheck(a.ringPixels, uint64(elapsed)); active {
			frame = check
		} else {
			frame = pressFrame(a.ringPixels, false)
		}
	} else {
		frame = testseq.RainbowChase(a.ringPixels, uint64(elapsed))
	}
	if err := a.ringPres.Ring(frame); err != nil {
		log.Printf("hardwaretest: write ring: %v", err)
	}
}

// watchMute observes the public mixer state only; it never changes mute or
// replaces the daemon-owned microphone indicator.
func (a *app) watchMute(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var last capsulad.AudioState
	seen := false
	for {
		callCtx, cancel := context.WithTimeout(ctx, callTimeout)
		state, err := a.client.AudioState(callCtx)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("hardwaretest: microphone state unavailable: %v", err)
			}
			return
		}
		if !seen || state.MicrophoneMuted != last.MicrophoneMuted || state.MicrophoneMuteIsHardware != last.MicrophoneMuteIsHardware {
			log.Printf("hardwaretest: microphone state muted=%v hardware=%v (public audio state)", state.MicrophoneMuted, state.MicrophoneMuteIsHardware)
			last, seen = state, true
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *app) runToneTest(ctx context.Context) {
	log.Printf("hardwaretest: tone test starting: %dHz amplitude=%.2f", int(toneFrequencyHz), toneAmplitude)
	mic, err := a.client.OpenMic(ctx, "", "")
	if err != nil {
		log.Printf("hardwaretest: microphone capture unavailable: %v; testing speaker independently (capture not bypassed)", err)
		a.testSpeaker(ctx)
		return
	}
	defer func() {
		_ = mic.Close()
		select {
		case <-mic.Done():
		case <-time.After(time.Second):
		}
	}()

	format := capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE,
		SampleRateHz: 16000,
		Channels:     1,
	}
	baseline := a.recordWindow(ctx, mic, &format, baselineDuration)
	baselineAmp, _ := testseq.ToneAmplitude(baseline, format, toneFrequencyHz)
	log.Printf("hardwaretest: microphone baseline rate=%d channels=%d amplitude=%.5f samples=%d",
		format.SampleRateHz, format.Channels, baselineAmp, len(baseline))

	tone := testseq.TonePCM(48000, 2, uint64(toneDuration), toneFrequencyHz, toneAmplitude)
	playback, err := a.client.OpenPlayback(ctx, speakerEndpoint, capsulad.DefaultAudioFormat(), "")
	if err != nil {
		a.reportToneFailure("tone playback failed: %v", err)
		return
	}
	playbackDone := make(chan error, 1)
	go func() {
		const chunkMS = 20
		chunkBytes := 48000 * 2 * 2 * chunkMS / 1000
		for off := 0; off < len(tone); off += chunkBytes {
			end := min(off+chunkBytes, len(tone))
			if err := playback.Write(tone[off:end]); err != nil {
				_ = playback.Abort()
				playbackDone <- err
				return
			}
		}
		playbackDone <- playback.Close()
	}()

	recorded := a.recordWindow(ctx, mic, &format, recordingDuration)
	toneAmp, rms := testseq.ToneAmplitude(recorded, format, toneFrequencyHz)
	log.Printf("hardwaretest: microphone tone amplitude=%.5f rms=%.5f samples=%d", toneAmp, rms, len(recorded))

	select {
	case err := <-playbackDone:
		if err != nil {
			a.reportToneFailure("tone playback failed: %v", err)
			return
		}
	case <-ctx.Done():
		_ = playback.Abort()
		return
	case <-time.After(toneDuration + 2*time.Second):
		_ = playback.Abort()
		a.reportToneFailure("tone playback did not drain")
		return
	}

	if testseq.ToneHeard(toneAmp, baselineAmp) {
		log.Printf("hardwaretest: tone detected; ring stays in the rainbow chase")
		return
	}
	a.reportToneFailure("tone was not heard in the recording (tone=%.5f baseline=%.5f)", toneAmp, baselineAmp)
}

func (a *app) testSpeaker(ctx context.Context) {
	log.Printf("hardwaretest: speaker test starting independently: %dHz amplitude=%.2f", int(toneFrequencyHz), toneAmplitude)
	tone := testseq.TonePCM(48000, 2, uint64(toneDuration), toneFrequencyHz, toneAmplitude)
	playback, err := a.client.OpenPlayback(ctx, speakerEndpoint, capsulad.DefaultAudioFormat(), "")
	if err != nil {
		a.reportToneFailure("speaker playback unavailable: %v", err)
		return
	}
	playbackDone := make(chan error, 1)
	go func() {
		const chunkMS = 20
		chunkBytes := 48000 * 2 * 2 * chunkMS / 1000
		for off := 0; off < len(tone); off += chunkBytes {
			end := min(off+chunkBytes, len(tone))
			if err := playback.Write(tone[off:end]); err != nil {
				_ = playback.Abort()
				playbackDone <- err
				return
			}
		}
		playbackDone <- playback.Close()
	}()
	select {
	case err := <-playbackDone:
		if err != nil {
			a.reportToneFailure("speaker playback failed: %v", err)
			return
		}
		log.Printf("hardwaretest: speaker playback completed (%d bytes)", len(tone))
	case <-ctx.Done():
		_ = playback.Abort()
	case <-time.After(toneDuration + 2*time.Second):
		_ = playback.Abort()
		a.reportToneFailure("speaker playback did not drain")
	}
}

func (a *app) reportToneFailure(format string, args ...any) {
	if a.ringPres != nil {
		log.Printf("hardwaretest: tone test FAILED: "+format+"; blinking the ring red", args...)
		now := time.Now()
		a.mu.Lock()
		a.redStart = now
		a.redUntil = now.Add(redFlashDuration)
		a.mu.Unlock()
	} else {
		log.Printf("hardwaretest: tone test FAILED: "+format+"; no visible failure indicator (no LED ring)", args...)
	}
}

func (a *app) recordWindow(ctx context.Context, mic *capsulad.Mic, format *capsulad.AudioFormat, window time.Duration) []byte {
	var pcm []byte
	deadline := time.NewTimer(window)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return pcm
		case <-deadline.C:
			return pcm
		case <-mic.Done():
			return pcm
		case chunk, ok := <-mic.Chunks():
			if !ok {
				return pcm
			}
			if chunk.Format != nil {
				*format = *chunk.Format
			}
			if chunk.Notice != nil {
				log.Printf("hardwaretest: microphone notice code=%s detail=%q",
					chunk.Notice.Code, chunk.Notice.Detail)
			}
			if chunk.Chunk != nil {
				pcm = append(pcm, chunk.Chunk.PCM...)
			}
		}
	}
}

func (a *app) shutdown() {
	log.Printf("hardwaretest: releasing outputs and captures")
	if a.input != nil {
		_ = a.input.Close()
	}
	if a.touchCap != nil {
		a.touchCap.Close()
	}
	if a.segmentCap != nil {
		a.segmentCap.Close()
	}
	if a.ringCap != nil {
		a.ringCap.Close()
	}
	if a.segmentPres != nil {
		_ = a.segmentPres.Blank()
		_ = a.segmentPres.Close()
	}
	if a.ringPres != nil {
		_ = a.ringPres.Blank()
		_ = a.ringPres.Close()
	}
}

func (a *app) targetPlatform(ctx context.Context) string {
	var info deviceInfo
	if err := a.client.CallJSON(ctx, "", deviceService, "GetInfo", struct{}{}, &info, callTimeout); err != nil {
		log.Printf("hardwaretest: device info unavailable (%v); assuming Mini ring alignment", err)
		return ""
	}
	return info.TargetPlatform
}

// ringPixelZeroOffsetDegrees maps the advertised target platform to the physical
// angle of logical pixel 0 clockwise from top. Mini centers pixel 0 at 12:00;
// Fat Capsula centers it at 12:30.
func ringPixelZeroOffsetDegrees(targetPlatform string) float64 {
	if targetPlatform == "FAT_ROCKCHIP_STOCK" {
		return 15
	}
	return 0
}

func (a *app) listResources(ctx context.Context) ([]resourceInfo, error) {
	var list resourceList
	if err := a.client.CallJSON(ctx, "", deviceService, "ListResources", struct{}{}, &list, callTimeout); err != nil {
		return nil, err
	}
	return list.Resources, nil
}

func findResource(resources []resourceInfo, resourceID, kind string) *resourceInfo {
	for i := range resources {
		if resources[i].ResourceID == resourceID && resources[i].Kind == kind {
			return &resources[i]
		}
	}
	return nil
}
func hasSegment(r *resourceInfo) bool {
	return r != nil && r.Available && r.Segment != nil && r.Segment.DigitCount >= 4
}

func hasRing(r *resourceInfo) bool {
	return r != nil && r.Available && r.Ring != nil && r.Ring.PixelCount > 0
}

func hasTouch(r *resourceInfo) bool {
	return r != nil && r.Available && r.Touch != nil && r.Touch.FullPanel
}
