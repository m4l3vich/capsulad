// Package ring owns the LED-ring presentation an assistant turn needs. The
// presentation is also the visible indication the framework requires before it
// will deliver microphone audio, so it is opened before capture and released
// when the turn goes idle.
package ring

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"capsulad/sdk/capsulad"
)

// ResourceID is the primary ring on every supported speaker.
const ResourceID = "light.ring.main"

const (
	frameRate = 33 * time.Millisecond
	levelRise = 70 * time.Millisecond
	levelFall = 240 * time.Millisecond
)

// State is what the ring shows.
type State int

const (
	StateIdle State = iota
	StateListening
	StateThinking
	StateSpeaking
	StateError
	StateDisconnected
)

func (s State) String() string {
	switch s {
	case StateListening:
		return "listening"
	case StateThinking:
		return "thinking"
	case StateSpeaking:
		return "speaking"
	case StateError:
		return "error"
	case StateDisconnected:
		return "disconnected"
	default:
		return "idle"
	}
}

var (
	amber = capsulad.RGB{R: 200, G: 120, B: 0}
)

// View is one ring presentation and its renderer. Methods are safe for
// concurrent use by the turn loop and the connection loop.
type View struct {
	client *capsulad.Client
	log    *log.Logger

	// opMu serializes open and close, which are slow service calls. mu
	// protects the renderer's snapshot and is never held across a wait.
	opMu sync.Mutex

	mu      sync.Mutex
	pres    *capsulad.Presentation
	capture *capsulad.Capture
	stop    chan struct{}
	done    chan struct{}
	state   State
	level   float64
	target  float64
	last    time.Time
	gen     uint64
}

// New creates a closed view. Nothing is opened until Show.
func New(client *capsulad.Client, logger *log.Logger) *View {
	if logger == nil {
		logger = log.Default()
	}
	return &View{client: client, log: logger}
}

// Generation changes on every Show, so a delayed release from an error state
// can tell that a newer turn has taken the ring.
func (v *View) Generation() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.gen
}

// Show opens the ring when necessary and sets the desired state. It returns an
// error when the ring resource or the capture grant is unavailable; the caller
// must then abandon the turn rather than capture without an indication.
func (v *View) Show(ctx context.Context, state State) error {
	v.opMu.Lock()
	defer v.opMu.Unlock()

	v.mu.Lock()
	v.gen++
	if v.pres != nil {
		v.state = state
		v.mu.Unlock()
		return nil
	}
	v.state = state
	v.level, v.target = 0, 0
	v.last = time.Now()
	v.mu.Unlock()

	var (
		pres *capsulad.Presentation
		err  error
	)
	if state == StateDisconnected {
		pres, err = v.client.OpenCapturePresentation(ctx, ResourceID)
	} else {
		pres, err = v.client.OpenPresentation(ctx, ResourceID)
	}
	if err != nil {
		return fmt.Errorf("ring presentation: %w", err)
	}
	// Publish visible content before asking for capture.
	v.mu.Lock()
	v.pres = pres
	v.mu.Unlock()
	if err := v.writeFrame(pres, time.Now()); err != nil {
		_ = pres.Close()
		v.mu.Lock()
		v.pres = nil
		v.mu.Unlock()
		return fmt.Errorf("ring frame: %w", err)
	}
	var capture *capsulad.Capture
	if state == StateDisconnected {
		capture, err = v.client.OpenQuietCapture(ctx, ResourceID, pres.ID())
	} else {
		capture, err = v.client.OpenCapture(ctx, ResourceID, pres.ID(), capsulad.CaptureModeUnspecified)
	}
	if err != nil {
		_ = pres.Close()
		v.mu.Lock()
		v.pres = nil
		v.mu.Unlock()
		return fmt.Errorf("ring capture: %w", err)
	}

	v.mu.Lock()
	v.capture = capture
	v.stop = make(chan struct{})
	v.done = make(chan struct{})
	stop, done := v.stop, v.done
	v.mu.Unlock()
	go v.render(pres, stop, done)
	return nil
}

// Visible reports whether the current presentation is live and selected.
func (v *View) Visible() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pres == nil {
		return false
	}
	select {
	case <-v.pres.Done():
		return false
	default:
		return v.pres.Visible()
	}
}

// Set changes the state of an open ring. It is a no-op when the ring is closed.
func (v *View) Set(state State) {
	v.mu.Lock()
	v.state = state
	v.mu.Unlock()
}

// Observe publishes the latest input or output level in [0,1].
func (v *View) Observe(level float64) {
	v.mu.Lock()
	v.target = clamp01(level)
	v.mu.Unlock()
}

// Release stops the renderer and releases the presentation and capture. A
// later Show opens a fresh one. Releasing an already closed ring is a no-op.
func (v *View) Release() {
	v.release(nil)
}

func (v *View) release(expected *capsulad.Presentation) {
	v.opMu.Lock()
	defer v.opMu.Unlock()

	v.mu.Lock()
	if expected != nil && v.pres != expected {
		v.mu.Unlock()
		return
	}
	stop, done := v.stop, v.done
	pres, capture := v.pres, v.capture
	v.stop, v.done, v.pres, v.capture = nil, nil, nil, nil
	if stop != nil {
		close(stop)
	}
	v.mu.Unlock()

	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			v.log.Printf("opencapsula: ring renderer did not stop promptly")
		}
	}
	if capture != nil {
		capture.Close()
	}
	if pres != nil {
		if err := pres.Close(); err != nil {
			v.log.Printf("opencapsula: ring release: %v", err)
		}
	}
}

func (v *View) render(pres *capsulad.Presentation, stop, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(frameRate)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := v.writeFrame(pres, time.Now()); err != nil {
				if !errors.Is(err, context.Canceled) {
					v.log.Printf("opencapsula: ring frame: %v", err)
				}
				go v.release(pres)
				return
			}
		}
	}
}

func (v *View) writeFrame(pres *capsulad.Presentation, now time.Time) error {
	v.mu.Lock()
	dt := now.Sub(v.last)
	if dt <= 0 || dt > time.Second {
		dt = frameRate
	}
	v.last = now
	tau := levelFall
	if v.target > v.level {
		tau = levelRise
	}
	alpha := 1 - math.Exp(-dt.Seconds()/tau.Seconds())
	v.level = clamp01(v.level + (v.target-v.level)*alpha)
	state, level := v.state, v.level
	v.mu.Unlock()

	switch state {
	case StateListening:
		return pres.Effect("system.ring.assistant.listening", map[string]any{"level": level})
	case StateThinking:
		return pres.Effect("system.ring.assistant.thinking", nil)
	case StateSpeaking:
		return pres.Effect("system.ring.assistant.speaking", map[string]any{"level": level})
	case StateError:
		return pres.Effect("system.ring.assistant.error", nil)
	case StateDisconnected:
		brightness := 0.18 + 0.42*(0.5+0.5*math.Sin(float64(now.UnixNano())/1e9*1.6))
		return pres.Effect("system.ring.breathe", map[string]any{"color": scale(amber, brightness)})
	default:
		return pres.Blank()
	}
}

func scale(color capsulad.RGB, brightness float64) capsulad.RGB {
	brightness = clamp01(brightness)
	return capsulad.RGB{
		R: uint8(float64(color.R)*brightness + 0.5),
		G: uint8(float64(color.G)*brightness + 0.5),
		B: uint8(float64(color.B)*brightness + 0.5),
	}
}

func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}
