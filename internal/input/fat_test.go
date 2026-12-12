package input

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"capsulad/internal/backend"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/routing"
)

func newFatManager(t *testing.T, mode *atomic.Int32, h Handlers) (*Manager, *Subscription) {
	t.Helper()
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	state := func() (string, string, routing.TouchMode) {
		return "cap-1", "app.game", routing.TouchMode(mode.Load())
	}
	h.CoordinatePanel = true
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{PartialGestures: true, FullRaw: true, Coordinates: true}, state, h)
	t.Cleanup(func() { m.Close() })
	sub, err := m.Subscribe("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	return m, sub
}

func TestFatPartialContactObservation(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, ordinary := newFatManager(t, &mode, Handlers{})
	observed, err := m.SubscribeContacts("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer observed.Close()
	check := func(ids ...uint32) {
		t.Helper()
		select {
		case ev := <-observed.C:
			if ev.Report == nil || ev.Report.CoordinatesValid || len(ev.Report.Contacts) != len(ids) {
				t.Fatalf("snapshot: %+v, want IDs %v", ev, ids)
			}
			for _, id := range ids {
				found := false
				for _, c := range ev.Report.Contacts {
					found = found || (c.ID == id && c.Touching)
				}
				if !found {
					t.Fatalf("snapshot missing %d: %+v", id, ev.Report)
				}
			}
		case <-time.After(time.Second):
			t.Fatal("missing contact snapshot")
		}
	}
	check()
	send := func(id uint32, down bool) {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: id, X: .5, Y: .5, Touching: down}}}})
	}
	send(1, true)
	check(1)
	second, err := m.SubscribeContacts("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	initial := <-second.C
	if initial.Report == nil || len(initial.Report.Contacts) != 1 || initial.Report.Contacts[0].ID != 1 {
		t.Fatalf("new subscriber initial snapshot: %+v", initial)
	}
	select {
	case ev := <-observed.C:
		t.Fatalf("existing subscriber received duplicate initial snapshot: %+v", ev)
	default:
	}
	send(2, true)
	check(1, 2)
	send(1, false)
	check(2)
	send(2, false)
	check()
	// The second lift resolves a semantic double tap after the stitch window.
	for range 2 {
		for {
			select {
			case ev := <-observed.C:
				if ev.Report != nil {
					continue
				}
				if ev.Key == nil || ev.Key.Key != "play_pause" {
					t.Fatalf("semantic event: %+v key=%v gesture=%v", ev, ev.Key, ev.Gesture)
				}
			case <-time.After(time.Second):
				t.Fatal("missing semantic edge")
			}
			break
		}
	}
	for range 2 {
		select {
		case ev := <-ordinary.C:
			if ev.Key == nil {
				t.Fatalf("ordinary subscriber received observation: %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("ordinary subscriber missed semantic edge")
		}
	}
}

func TestContactObserverRejectsUnsupportedCapture(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, _ := newFatManager(t, &mode, Handlers{})
	if _, err := m.SubscribeContacts("cap-1"); err != errContactObservationUnsupported {
		t.Fatalf("full capture observation error = %v", err)
	}
	mode.Store(int32(routing.TouchPartial))
	m.h.CoordinatePanel = false
	if _, err := m.SubscribeContacts("cap-1"); err != errContactObservationUnsupported {
		t.Fatalf("non-coordinate observation error = %v", err)
	}
}

func TestContactObserverDoesNotInheritPreviousOwner(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var owner atomic.Value
	owner.Store("old")
	state := func() (string, string, routing.TouchMode) {
		return owner.Load().(string), "app", routing.TouchPartial
	}
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true},
		state, Handlers{CoordinatePanel: true})
	defer m.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 9, Touching: true}}}})
	// Selection changes before its routing callback acquires panelExecMu.
	owner.Store("new")
	sub, err := m.SubscribeContacts("new")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	initial := <-sub.C
	if initial.Report == nil || len(initial.Report.Contacts) != 0 {
		t.Fatalf("new owner inherited old contact: %+v", initial)
	}
	m.OnRoutingChanged()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 9, Touching: false}}}})
	select {
	case ev := <-sub.C:
		t.Fatalf("old contact lift reached new owner: %+v", ev)
	default:
	}
}

func TestContactObserverDoesNotInheritPreviousMode(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, _ := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 4, Touching: true}}}})
	mode.Store(int32(routing.TouchPartial))
	sub, err := m.SubscribeContacts("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if ev := <-sub.C; ev.Report == nil || len(ev.Report.Contacts) != 0 {
		t.Fatalf("new mode inherited old contact: %+v", ev)
	}
}

func TestFatPartialCaptureReceivesTap(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var toggles atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{MediaToggle: func() { toggles.Add(1) }})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	for _, want := range []string{"center-down", "center-up", "tap"} {
		select {
		case ev := <-sub.C:
			if want == "tap" {
				if ev.Gesture == nil || ev.Gesture.ID != want {
					t.Fatalf("unexpected event: %+v", ev)
				}
			} else if ev.Key == nil || ev.Key.Key != "center" || ev.Key.Pressed != (want == "center-down") {
				t.Fatalf("unexpected event for %s: %+v", want, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing %s", want)
		}
	}
	if toggles.Load() != 0 {
		t.Fatalf("framework media toggled during partial capture: %d", toggles.Load())
	}
}

func TestFatPartialCaptureReceivesSwipe(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.1, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.9, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "swipe_right" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("partial capture did not receive swipe")
	}
}

func TestFatPartialCaptureReceivesHold(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var activations, releases, toggles atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		Release:     func() { releases.Add(1) },
		MediaToggle: func() { toggles.Add(1) },
	})
	start := m.clock.NowNS()
	m.Handle(backend.InputEvent{MonotonicNS: start, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	end := start + uint64(800*time.Millisecond)
	m.Handle(backend.InputEvent{MonotonicNS: end, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	for _, phase := range []string{"start", "end"} {
		select {
		case ev := <-sub.C:
			if ev.Gesture == nil || ev.Gesture.ID != "hold" || ev.Gesture.Phase != phase {
				t.Fatalf("want hold %s, got %+v", phase, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("partial capture did not receive hold %s", phase)
		}
	}
	if activations.Load() != 0 || releases.Load() != 0 || toggles.Load() != 0 {
		t.Fatalf("partial hold ran framework actions activation=%d release=%d media=%d",
			activations.Load(), releases.Load(), toggles.Load())
	}
}

// A hold delivers its start at the threshold while the finger is still down,
// not from the lift. A partial capture owns the gesture and must not also
// summon the assistant or toggle media.
func TestFatPartialHoldStartsAtThreshold(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var activations, toggles atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		MediaToggle: func() { toggles.Add(1) },
	})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "hold" || ev.Gesture.Phase != "start" {
			t.Fatalf("want hold start before lift, got %+v", ev)
		}
	case <-time.After(holdThreshold + 400*time.Millisecond):
		t.Fatal("no hold start while the contact was still down")
	}
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "hold" || ev.Gesture.Phase != "end" {
			t.Fatalf("want hold end after lift, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing hold end")
	}
	time.Sleep(50 * time.Millisecond)
	if activations.Load() != 0 || toggles.Load() != 0 {
		t.Fatalf("partial hold also ran framework actions activation=%d media=%d",
			activations.Load(), toggles.Load())
	}
}

func TestFatCentreHold(t *testing.T) {
	for _, tc := range []struct {
		name         string
		holdToTalk   bool
		wantReleases int32
	}{
		{"hold to talk", true, 1},
		{"hold to summon", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode atomic.Int32
			mode.Store(int32(routing.TouchNone))
			var activations, releases, toggles atomic.Int32
			m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
				Activation:  func(origin string) { activations.Add(1) },
				Release:     func() { releases.Add(1) },
				HoldToTalk:  func() bool { return tc.holdToTalk },
				MediaToggle: func() { toggles.Add(1) },
			})
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
			waitFat(t, holdThreshold+400*time.Millisecond, "activation during the hold", func() bool {
				return activations.Load() == 1
			})
			if releases.Load() != 0 {
				t.Fatalf("release fired before the lift: %d", releases.Load())
			}
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
			if tc.wantReleases > 0 {
				waitFat(t, time.Second, "hold-to-talk release", func() bool { return releases.Load() == tc.wantReleases })
			}
			time.Sleep(50 * time.Millisecond)
			if activations.Load() != 1 || releases.Load() != tc.wantReleases || toggles.Load() != 0 {
				t.Fatalf("hold outcome activation=%d release=%d media=%d",
					activations.Load(), releases.Load(), toggles.Load())
			}
		})
	}
}

func TestFatShortCentreTapStillTogglesMedia(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, releases, toggles atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		Release:     func() { releases.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() { toggles.Add(1) },
	})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	time.Sleep(80 * time.Millisecond)
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	waitFat(t, time.Second, "short tap media toggle", func() bool { return toggles.Load() == 1 })
	if activations.Load() != 0 || releases.Load() != 0 {
		t.Fatalf("short tap activation=%d release=%d", activations.Load(), releases.Load())
	}
}

func TestFatHoldMovementCancelsAndStaysASwipe(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, next atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation: func(string) { activations.Add(1) },
		MediaNext:  func() { next.Add(1) },
	})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.9, Y: 0.5, Touching: true}}}})
	time.Sleep(holdThreshold + 200*time.Millisecond)
	if activations.Load() != 0 {
		t.Fatalf("movement still activated the assistant: %d", activations.Load())
	}
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.9, Y: 0.5}}}})
	waitFat(t, time.Second, "swipe media next", func() bool { return next.Load() == 1 })
	if activations.Load() != 0 {
		t.Fatalf("swipe also activated the assistant: %d", activations.Load())
	}
}

func TestFatHoldDismissalConsumesPressAndRelease(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, releases, toggles, dismissed atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		DismissAlert: func() bool { dismissed.Add(1); return true },
		Activation:   func(string) { activations.Add(1) },
		Release:      func() { releases.Add(1) },
		HoldToTalk:   func() bool { return true },
		MediaToggle:  func() { toggles.Add(1) },
	})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	time.Sleep(holdThreshold + 150*time.Millisecond)
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	time.Sleep(50 * time.Millisecond)
	if dismissed.Load() != 1 {
		t.Fatalf("dismissal consulted %d times, want 1", dismissed.Load())
	}
	if activations.Load() != 0 || releases.Load() != 0 || toggles.Load() != 0 {
		t.Fatalf("dismissing hold activation=%d release=%d media=%d",
			activations.Load(), releases.Load(), toggles.Load())
	}
}

func TestFatHoldToTalkReleasedOnCaptureTakeover(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var owner atomic.Value
	owner.Store("")
	state := func() (string, string, routing.TouchMode) {
		return owner.Load().(string), "", routing.TouchMode(mode.Load())
	}
	var activations, releases atomic.Int32
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, Handlers{
		CoordinatePanel: true,
		Activation:      func(string) { activations.Add(1) },
		Release:         func() { releases.Add(1) },
		HoldToTalk:      func() bool { return true },
	})
	defer m.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	waitFat(t, holdThreshold+400*time.Millisecond, "activation during the hold", func() bool {
		return activations.Load() == 1
	})
	owner.Store("cap-1")
	mode.Store(int32(routing.TouchPartial))
	m.OnRoutingChanged()
	if releases.Load() != 1 {
		t.Fatalf("takeover released the held turn %d times, want 1", releases.Load())
	}
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	time.Sleep(50 * time.Millisecond)
	if releases.Load() != 1 {
		t.Fatalf("stale lift released a second time: %d", releases.Load())
	}
}

func TestFatStaleHoldTimerDoesNotFireForLaterContact(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, toggles atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() { toggles.Add(1) },
	})
	send := func(touching bool) {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: touching}}}})
	}
	send(true)
	time.Sleep(100 * time.Millisecond)
	send(false)
	time.Sleep(60 * time.Millisecond)
	send(true)
	time.Sleep(100 * time.Millisecond)
	send(false)
	time.Sleep(holdThreshold + 200*time.Millisecond)
	if activations.Load() != 0 {
		t.Fatalf("a discarded press's timer activated a later contact: %d", activations.Load())
	}
	if toggles.Load() != 2 {
		t.Fatalf("two short contacts toggled media %d times, want 2", toggles.Load())
	}
}

// Fat raw evidence shows a one-second physical hold arriving as several short
// tracking contacts a few milliseconds apart. Those gaps are a capture
// artefact, so the contacts are stitched into one recovered contact. The hold
// is still not fabricated: the stitch cancels the hold, and the fragments
// resolve as at most one tap instead of four. The physical hold itself
// remains unverified because the controller stopped reporting in the
// 2026-12-07 retest.
func TestFatSplitContactsDoNotFabricateHold(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, releases, toggles atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		Release:     func() { releases.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() { toggles.Add(1) },
	})
	// Carry the fragment durations in event timestamps instead of wall-clock
	// sleeps. A loaded runner can stretch a 9 ms sleep past the 40 ms stitch
	// window, which would turn one physical contact into separate taps; the
	// replayed gaps then match the reported stream regardless of scheduling.
	held := []time.Duration{107 * time.Millisecond, 17 * time.Millisecond, 18 * time.Millisecond, 10 * time.Millisecond}
	frames := []fatTraceFrame{{0, 1, 0.5, 0.5, true}}
	for i, d := range held {
		frames = append(frames, fatTraceFrame{d.Microseconds(), 1, 0.5, 0.5, false})
		if i < len(held)-1 {
			frames = append(frames, fatTraceFrame{9000, 1, 0.5, 0.5, true})
		}
	}
	feedFatTrace(t, m, m.clock.NowNS()+uint64(time.Hour), frames)
	// The hold timers are wall-clock timers, so the absence of a fabricated
	// hold is observed past the threshold after the final fragment resolves.
	time.Sleep(holdThreshold + 100*time.Millisecond)
	if activations.Load() != 0 || releases.Load() != 0 {
		t.Fatalf("split contacts fabricated a hold: activation=%d release=%d",
			activations.Load(), releases.Load())
	}
	if toggles.Load() != 1 {
		t.Fatalf("stitched fragments toggled media %d times, want one tap", toggles.Load())
	}
}

// Gaps longer than the stitch window are missing evidence, not a split
// contact. They resolve as separate taps, but they still never add up to a
// hold no matter how long the fragments span.
func TestFatLongSplitContactsNeverAddUpToAHold(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, releases, toggles atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		Release:     func() { releases.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() { toggles.Add(1) },
	})
	send := func(touching bool) {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: touching}}}})
	}
	for range 5 {
		send(true)
		time.Sleep(50 * time.Millisecond)
		send(false)
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(holdThreshold + 100*time.Millisecond)
	if activations.Load() != 0 || releases.Load() != 0 {
		t.Fatalf("long-gap fragments fabricated a hold: activation=%d release=%d",
			activations.Load(), releases.Load())
	}
	if toggles.Load() != 5 {
		t.Fatalf("long-gap fragments toggled media %d times, want 5", toggles.Load())
	}
}

// A hold that reaches the threshold while the microphone is muted produces
// no activation. Unmuting afterwards must not replay or retry it without a
// fresh press; the input layer has no delayed activation queue.
func TestFatRejectedActivationIsNotRetriedAfterUnmute(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var unmuted atomic.Bool
	var attempts, activations, releases atomic.Int32
	m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation: func(string) {
			attempts.Add(1)
			if unmuted.Load() {
				activations.Add(1)
			}
		},
		Release:     func() { releases.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() {},
	})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	waitFat(t, holdThreshold+400*time.Millisecond, "activation attempt while muted", func() bool {
		return attempts.Load() == 1
	})
	if activations.Load() != 0 {
		t.Fatalf("muted press activated %d times", activations.Load())
	}
	unmuted.Store(true)
	time.Sleep(150 * time.Millisecond)
	if attempts.Load() != 1 || activations.Load() != 0 {
		t.Fatalf("unmute retried the press: attempts=%d activations=%d",
			attempts.Load(), activations.Load())
	}
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	time.Sleep(100 * time.Millisecond)
	if activations.Load() != 0 {
		t.Fatalf("lift after unmute activated without a fresh press: %d", activations.Load())
	}
	if releases.Load() != 1 {
		t.Fatalf("hold-to-talk release after a rejected activation = %d, want 1", releases.Load())
	}
}

// A delayed backend report can present a one-second press and its lift almost
// together. The lift must resolve the hold from the physical elapsed time
// instead of falling through to a media toggle.
func TestFatDelayedHoldReportDoesNotBecomeMediaTap(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	var activations, releases, toggles atomic.Int32
	m, clock := newFatManagerWithoutSubscription(t, &mode, Handlers{
		Activation:  func(string) { activations.Add(1) },
		Release:     func() { releases.Add(1) },
		HoldToTalk:  func() bool { return true },
		MediaToggle: func() { toggles.Add(1) },
	})
	start := clock.NowNS()
	send := func(ts uint64, touching bool) {
		m.Handle(backend.InputEvent{MonotonicNS: ts, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: touching}}}})
	}
	send(start, true)
	send(start+uint64(800*time.Millisecond), false)
	waitFat(t, time.Second, "reconciled hold activation", func() bool { return activations.Load() == 1 })
	waitFat(t, time.Second, "reconciled hold release", func() bool { return releases.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if toggles.Load() != 0 {
		t.Fatalf("delayed hold toggled media: %d", toggles.Load())
	}
}

func waitFat(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestFatFrameworkTapConsumedReleaseNoMedia(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchNone))
	state := func() (string, string, routing.TouchMode) { return "cap-1", "app.game", routing.TouchMode(mode.Load()) }
	var toggles atomic.Int32
	var dismissed atomic.Bool
	dismissed.Store(true)
	h := Handlers{DismissAlert: func() bool { return dismissed.Load() }, MediaToggle: func() { toggles.Add(1) }, CoordinatePanel: true}
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, h)
	defer m.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	time.Sleep(50 * time.Millisecond)
	if toggles.Load() != 0 {
		t.Fatalf("media toggled after consumed release: %d", toggles.Load())
	}
}

func TestFatOptInFlagRequired(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	state := func() (string, string, routing.TouchMode) { return "cap-1", "app.game", routing.TouchMode(mode.Load()) }
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, Handlers{CoordinatePanel: false})
	defer m.Close()
	sub, err := m.Subscribe("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		t.Fatalf("event delivered without opt-in: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFatOwnerChangeCancelsContact(t *testing.T) {
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	state := func() (string, string, routing.TouchMode) { return "cap-1", "app.game", routing.TouchMode(mode.Load()) }
	h := Handlers{CoordinatePanel: true}
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, state, h)
	defer m.Close()
	sub, err := m.Subscribe("cap-1")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	// simulate owner change
	mode.Store(int32(routing.TouchNone))
	m.OnRoutingChanged()
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "cancelled" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("contact not cancelled on owner change")
	}
	// stale release must not deliver another gesture
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: false}}}})
	select {
	case ev := <-sub.C:
		t.Fatalf("stale release leaked: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestFatPartialDoubleTapIsExclusive(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	for id := uint32(1); id <= 2; id++ {
		if id > 1 {
			time.Sleep(60 * time.Millisecond)
		}
		for _, touching := range []bool{true, false} {
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: id, X: 0.8, Y: 0.5, Touching: touching}}}})
		}
	}
	for _, pressed := range []bool{true, false} {
		select {
		case ev := <-sub.C:
			if ev.Key == nil || ev.Key.Key != "play_pause" || ev.Key.Pressed != pressed {
				t.Fatalf("unexpected double tap edge: %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("missing double tap edge")
		}
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("double tap also produced %+v", ev)
	case <-time.After(fatDoubleTapGap + 50*time.Millisecond):
	}
}

func TestFatFullTouchdownClassificationAndRelease(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, sub := newFatManager(t, &mode, Handlers{CoordinateCenterRadius: 0.1})
	for _, tc := range []struct {
		x, y float32
		key  string
	}{
		{0.5, 0.5, "center"}, {0.5, 0.1, "up"}, {0.5, 0.9, "down"},
		{0.1, 0.5, "left"}, {0.9, 0.5, "right"}, {0.65, 0.5, "right"},
	} {
		for _, c := range []backend.Contact{{ID: 1, X: tc.x, Y: tc.y, Touching: true}, {ID: 1, X: 0.5, Y: 0.5}} {
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{c}}})
			raw, edge := <-sub.C, <-sub.C
			if raw.Report == nil || edge.Key == nil || edge.Key.Key != tc.key || edge.Key.Pressed != c.Touching {
				t.Fatalf("key %s: raw=%+v edge=%+v", tc.key, raw, edge)
			}
		}
	}
}

func TestFatCircleOnlyAdjustsVolume(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	var up, down atomic.Int32
	m, sub := newFatManager(t, &mode, Handlers{
		VolumeUp:   func() bool { up.Add(1); return true },
		VolumeDown: func() bool { down.Add(1); return true },
	})
	for _, c := range []backend.Contact{
		{ID: 1, X: 0.9, Y: 0.5, Touching: true},
		{ID: 1, X: 0.8, Y: 0.8, Touching: true},
		{ID: 1, X: 0.5, Y: 0.9, Touching: true},
		{ID: 1, X: 0.2, Y: 0.8, Touching: true},
		{ID: 1, X: 0.2, Y: 0.8},
	} {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{c}}})
	}
	if up.Load() == 0 || down.Load() != 0 {
		t.Fatalf("volume steps up=%d down=%d", up.Load(), down.Load())
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("circle produced app event: %+v", ev)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestFatPartialSwipesAreExclusive(t *testing.T) {
	for _, tc := range []struct {
		x, y float32
		want string
	}{
		{0.9, 0.5, "swipe_right"}, {0.1, 0.5, "swipe_left"},
		{0.5, 0.1, "swipe_up"}, {0.5, 0.9, "swipe_down"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			var mode atomic.Int32
			mode.Store(int32(routing.TouchPartial))
			m, sub := newFatManager(t, &mode, Handlers{})
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
			m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: tc.x, Y: tc.y}}}})
			select {
			case ev := <-sub.C:
				if ev.Gesture == nil || ev.Gesture.ID != tc.want {
					t.Fatalf("unexpected swipe: %+v", ev)
				}
			case <-time.After(time.Second):
				t.Fatal("missing swipe")
			}
			select {
			case ev := <-sub.C:
				t.Fatalf("swipe also produced %+v", ev)
			case <-time.After(20 * time.Millisecond):
			}
		})
	}
}

func TestFatCancellationWithoutReport(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	m.Handle(backend.InputEvent{ContactsCancelled: true})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "cancelled" {
			t.Fatalf("unexpected cancellation: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing cancellation")
	}
}

func TestFatUncapturedTapUsesFrameworkPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		dismiss, primary       bool
		wantMedia, wantPrimary int32
	}{
		{"media", false, false, 1, 0},
		{"dismiss", true, false, 0, 0},
		{"primary", false, true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mode, media, primary atomic.Int32
			mode.Store(int32(routing.TouchNone))
			m, _ := newFatManagerWithoutSubscription(t, &mode, Handlers{
				DismissAlert:  func() bool { return tc.dismiss },
				PrimaryActive: func() bool { return tc.primary },
				PrimaryGesture: func(kind string) bool {
					if kind == "tap" {
						primary.Add(1)
					}
					return true
				},
				MediaToggle: func() { media.Add(1) },
			})
			for _, touching := range []bool{true, false} {
				m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.8, Y: 0.5, Touching: touching}}}})
			}
			waitFat(t, time.Second, "tap resolution", func() bool {
				return media.Load() == tc.wantMedia && primary.Load() == tc.wantPrimary
			})
			if media.Load() != tc.wantMedia || primary.Load() != tc.wantPrimary {
				t.Fatalf("media=%d primary=%d", media.Load(), primary.Load())
			}
		})
	}
}

func newFatManagerWithoutSubscription(t *testing.T, mode *atomic.Int32, h Handlers) (*Manager, *ids.Clock) {
	t.Helper()
	clock := ids.NewClock()
	logs, _ := logbus.New(clock, 100, "")
	h.CoordinatePanel = true
	m := NewManager(context.Background(), clock, logs, backend.TouchCaps{Coordinates: true}, func() (string, string, routing.TouchMode) {
		return "", "", routing.TouchMode(mode.Load())
	}, h)
	t.Cleanup(m.Close)
	return m, clock
}

func TestFatOffCenterStraightSwipeDoesNotChangeVolume(t *testing.T) {
	var mode, volume atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{
		VolumeUp:   func() bool { volume.Add(1); return true },
		VolumeDown: func() bool { volume.Add(1); return true },
	})
	for _, x := range []float32{0.1, 0.3, 0.5, 0.7, 0.9} {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: x, Y: 0.68, Touching: true}}}})
	}
	if volume.Load() != 0 {
		t.Fatalf("straight swipe changed volume before lift: %d", volume.Load())
	}
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.9, Y: 0.68}}}})
	select {
	case ev := <-sub.C:
		if ev.Gesture == nil || ev.Gesture.ID != "swipe_right" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing swipe")
	}
	if volume.Load() != 0 {
		t.Fatalf("straight swipe changed volume: %d", volume.Load())
	}
}

func TestFatFullCancellationEndsRawAndKey(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchFull))
	m, sub := newFatManager(t, &mode, Handlers{})
	m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5, Touching: true}}}})
	<-sub.C
	press := <-sub.C
	if press.Key == nil || press.Key.Key != "center" || !press.Key.Pressed {
		t.Fatalf("unexpected press: %+v", press)
	}
	m.Handle(backend.InputEvent{ContactsCancelled: true, Report: &backend.RawReport{Contacts: []backend.Contact{{ID: 1, X: 0.5, Y: 0.5}}}})
	cancelled, raw, release := <-sub.C, <-sub.C, <-sub.C
	if cancelled.Gesture == nil || cancelled.Gesture.ID != "cancelled" || cancelled.Gesture.Phase != "cancelled" {
		t.Fatalf("missing cancellation before contact ends: %+v", cancelled)
	}
	if raw.Report == nil || len(raw.Report.Contacts) != 1 || raw.Report.Contacts[0].Touching {
		t.Fatalf("missing raw contact end: %+v", raw)
	}
	if release.Key == nil || release.Key.Key != "center" || release.Key.Pressed {
		t.Fatalf("missing matching release: %+v", release)
	}
}

func TestFatSwipeBreaksDoubleTap(t *testing.T) {
	var mode atomic.Int32
	mode.Store(int32(routing.TouchPartial))
	m, sub := newFatManager(t, &mode, Handlers{})
	send := func(id uint32, x, y float32, down bool) {
		m.Handle(backend.InputEvent{Report: &backend.RawReport{Contacts: []backend.Contact{{ID: id, X: x, Y: y, Touching: down}}}})
	}
	send(1, 0.5, 0.5, true)
	send(1, 0.5, 0.5, false)
	time.Sleep(60 * time.Millisecond)
	send(2, 0.5, 0.5, true)
	send(2, 0.9, 0.5, false)
	time.Sleep(60 * time.Millisecond)
	send(3, 0.5, 0.5, true)
	send(3, 0.5, 0.5, false)
	for _, want := range []string{"center-down", "center-up", "tap", "swipe_right", "center-down", "center-up", "tap"} {
		select {
		case ev := <-sub.C:
			if want == "center-down" || want == "center-up" {
				if ev.Key == nil || ev.Key.Key != "center" || ev.Key.Pressed != (want == "center-down") {
					t.Fatalf("want %s: %+v", want, ev)
				}
			} else if ev.Gesture == nil || ev.Gesture.ID != want {
				t.Fatalf("want %s: %+v", want, ev)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing %s", want)
		}
	}
}
