package input

import (
	"sync/atomic"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/routing"
)

// The coordinate traces below are the 2026-12-07 hy46xx captured streams
// reduced to down/update/up samples with their kernel microsecond deltas. They
// are raw digital evidence, not a physical claim: the framework tests replay
// only what the kernel reported.

type fatTraceFrame struct {
	dUS      int64
	id       uint32
	x, y     float32
	touching bool
}

func feedFatTrace(t *testing.T, m *Manager, base uint64, frames []fatTraceFrame) {
	t.Helper()
	now := base
	for _, f := range frames {
		now += uint64(f.dUS * 1000)
		c := backend.Contact{ID: f.id, X: f.x, Y: f.y, Touching: f.touching}
		m.Handle(backend.InputEvent{MonotonicNS: now, Report: &backend.RawReport{Contacts: []backend.Contact{c}}})
	}
}

// fatCircleF12 is F12-1: the circle the controller split into three 14-23 ms
// lift-to-reacquire fragments. Replaying it as one contact must step volume
// and must not emit any tap or media skip.
var fatCircleF12 = []fatTraceFrame{
	{0, 0, 0.48, 0.107, true},
	{193588, 0, 0.505, 0.127, true},
	{59608, 0, 0.547, 0.136, true},
	{59645, 0, 0.6, 0.156, true},
	{59701, 0, 0.636, 0.175, true},
	{59461, 0, 0.656, 0.189, true},
	{59543, 0, 0.68, 0.209, true},
	{59678, 0, 0.7, 0.233, true},
	{59676, 0, 0.716, 0.282, true},
	{59652, 0, 0.722, 0.315, true},
	{59490, 0, 0.744, 0.336, true},
	{59594, 0, 0.762, 0.367, true},
	{59535, 0, 0.767, 0.409, true},
	{33047, 0, 0.767, 0.409, false},
	{14301, 0, 0.8, 0.482, true},
	{52743, 0, 0.802, 0.491, true},
	{52740, 0, 0.8, 0.525, true},
	{52721, 0, 0.804, 0.567, true},
	{52806, 0, 0.787, 0.615, true},
	{52860, 0, 0.767, 0.655, true},
	{52642, 0, 0.747, 0.7, true},
	{52961, 0, 0.715, 0.74, true},
	{52472, 0, 0.685, 0.782, true},
	{52765, 0, 0.635, 0.825, true},
	{52703, 0, 0.596, 0.845, true},
	{52742, 0, 0.551, 0.858, true},
	{52786, 0, 0.498, 0.869, true},
	{52728, 0, 0.435, 0.876, true},
	{52674, 0, 0.38, 0.873, true},
	{58180, 0, 0.34, 0.865, true},
	{59582, 0, 0.289, 0.853, true},
	{59653, 0, 0.258, 0.833, true},
	{59594, 0, 0.222, 0.815, true},
	{13205, 0, 0.222, 0.815, false},
	{14361, 0, 0.218, 0.8, true},
	{61464, 0, 0.2, 0.778, true},
	{52727, 0, 0.182, 0.756, true},
	{52751, 0, 0.175, 0.733, true},
	{52771, 0, 0.158, 0.711, true},
	{52727, 0, 0.138, 0.66, true},
	{52737, 0, 0.12, 0.62, true},
	{149141, 0, 0.087, 0.533, true},
	{20944, 0, 0.087, 0.533, false},
}

func TestFatCircleTraceStitchesFragments(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var up, down, next, prev, toggle atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{
		VolumeUp:      func() bool { up.Add(1); return true },
		VolumeDown:    func() bool { down.Add(1); return true },
		MediaNext:     func() { next.Add(1) },
		MediaPrevious: func() { prev.Add(1) },
		MediaToggle:   func() { toggle.Add(1) },
	})
	base := m.clock.NowNS() + uint64(time.Hour)
	feedFatTrace(t, m, base, fatCircleF12)
	time.Sleep(fatContactStitchGap + 80*time.Millisecond)

	if up.Load() == 0 {
		t.Fatalf("circle trace did not step volume: up=%d down=%d", up.Load(), down.Load())
	}
	if down.Load() != 0 || next.Load() != 0 || prev.Load() != 0 || toggle.Load() != 0 {
		t.Fatalf("fragmented circle produced a stray action: up=%d down=%d next=%d prev=%d toggle=%d",
			up.Load(), down.Load(), next.Load(), prev.Load(), toggle.Load())
	}
	drainFat(t, sub, 450*time.Millisecond, func(ev backend.InputEvent) {
		if ev.Key != nil {
			t.Fatalf("fragmented circle delivered key %+v", ev.Key)
		}
		if ev.Gesture != nil && ev.Gesture.ID != "circle_cw" && ev.Gesture.ID != "circle_ccw" {
			t.Fatalf("fragmented circle delivered gesture %+v", ev.Gesture)
		}
	})
	if n := fatDownCount(m); n != 0 {
		t.Fatalf("circle left %d contacts tracked", n)
	}
}

// fatRelabelF10 is F10-1 from the 2026-12-07 retest: slot 0 held the centre,
// a second tracking ID opened slot 1 3.6 ms before slot 0 lifted, then slot 1
// lifted at 174 ms. The stream never reported the physical one-second hold.
// It is one relabelled contact, so it must not toggle media twice or summon.
var fatRelabelF10 = []fatTraceFrame{
	{0, 0, 0.5236, 0.4436, true},
	{44826, 0, 0.5255, 0.4545, true},
	{9915, 0, 0.5345, 0.48, true},
	{9953, 0, 0.5509, 0.5127, true},
	{9971, 0, 0.5582, 0.5309, true},
	{9922, 0, 0.56, 0.5382, true},
	{10037, 0, 0.5618, 0.5455, true},
	{9463, 1, 0.64, 0.6891, true},
	{3648, 0, 0.5618, 0.5455, false},
	{66400, 1, 0.64, 0.6891, false},
}

func TestFatOverlapRelabelTraceHasNoFalseMedia(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, releases, toggles atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		Release:     func() { releases.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() { toggles.Add(1) },
	})
	base := m.clock.NowNS() + uint64(time.Hour)
	feedFatTrace(t, m, base, fatRelabelF10)
	time.Sleep(fatContactStitchGap + 100*time.Millisecond)

	if activations.Load() != 0 || releases.Load() != 0 {
		t.Fatalf("truncated relabelled contact fabricated a hold: activation=%d release=%d",
			activations.Load(), releases.Load())
	}
	if toggles.Load() != 0 {
		t.Fatalf("relabelled truncated contact toggled media %d times, want 0", toggles.Load())
	}
	if n := fatDownCount(m); n != 0 {
		t.Fatalf("relabel left %d contacts tracked", n)
	}
}

// A short lift gap is a split contact; a gap beyond the stitch window is a
// real lift. Neither may add up to a hold.
func TestFatShortGapStitchesLongGapDoesNot(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	tap := func(gapUS int64) (*atomic.Int32, *Manager) {
		toggles := new(atomic.Int32)
		m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{MediaToggle: func() { toggles.Add(1) }})
		base := m.clock.NowNS() + uint64(time.Hour)
		feedFatTrace(t, m, base, []fatTraceFrame{
			{0, 0, 0.5, 0.5, true},
			{30_000, 0, 0.5, 0.5, true},
			{1_000, 0, 0.5, 0.5, false},
			{gapUS, 0, 0.5, 0.5, true},
			{30_000, 0, 0.5, 0.5, true},
			{1_000, 0, 0.5, 0.5, false},
		})
		return toggles, m
	}

	short, shortM := tap(10_000) // 10 ms split
	time.Sleep(fatContactStitchGap + 80*time.Millisecond)
	if short.Load() != 1 {
		t.Fatalf("10 ms gap did not stitch into one tap: %d toggles", short.Load())
	}
	if n := fatDownCount(shortM); n != 0 {
		t.Fatalf("short gap left %d contacts tracked", n)
	}

	long, longM := tap(100_000) // 100 ms real lift
	waitFat(t, time.Second, "two separate taps", func() bool { return long.Load() == 2 })
	if long.Load() != 2 {
		t.Fatalf("100 ms gap was stitched: %d toggles, want 2", long.Load())
	}
	if n := fatDownCount(longM); n != 0 {
		t.Fatalf("long gap left %d contacts tracked", n)
	}
}

func fatDownCount(m *Manager) int {
	m.panelExecMu.Lock()
	defer m.panelExecMu.Unlock()
	return len(m.fatDown)
}

func drainFat(t *testing.T, sub *Subscription, d time.Duration, check func(backend.InputEvent)) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case ev := <-sub.C:
			check(ev)
		case <-deadline:
			return
		}
	}
}
