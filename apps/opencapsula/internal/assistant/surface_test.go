package assistant

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"reflect"
	"slices"
	"testing"
	"time"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/config"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/apps/opencapsula/internal/ring"
	"capsulad/sdk/capsulad"
)

type capturedSurfaceFrame struct {
	name  string
	args  map[string]any
	cells []uint16
	colon bool
}

func (p *capturedSurfaceFrame) Blank() error { p.name = "blank"; return nil }
func (p *capturedSurfaceFrame) Effect(id string, args map[string]any) error {
	p.name, p.args = id, args
	return nil
}
func (p *capturedSurfaceFrame) Face(id string, args map[string]any) error {
	p.name, p.args = id, args
	return nil
}
func (p *capturedSurfaceFrame) Segment(cells []uint16, colon bool) error {
	p.cells, p.colon = cells, colon
	return nil
}

func TestSurfaceFramePayloads(t *testing.T) {
	o := &surfaceOutput{resource: ring.ResourceID}
	c := &protocol.Command{Action: commands.ActionRingSet, Args: map[string]any{"scene": "spin", "color": "#ff8000", "brightness": float64(50)}}
	if err := ringOutput(o, c); err != nil {
		t.Fatal(err)
	}
	var frame capturedSurfaceFrame
	if err := o.frame(&frame, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if frame.name != "system.ring.spinner" || frame.args["color"] != (capsulad.RGB{R: 128, G: 64}) {
		t.Fatalf("frame = %+v", frame)
	}
	o = &surfaceOutput{resource: displayResource, clock: time.FixedZone("test", 3*3600)}
	if err := o.frame(&frame, time.Date(2026, 1, 1, 9, 34, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if !frame.colon || !reflect.DeepEqual(frame.cells, []uint16{6, 91, 79, 102}) {
		t.Fatalf("clock frame = %+v", frame)
	}
	cells, err := surfaceText("0-Ab")
	if err != nil {
		t.Fatal(err)
	}
	o = &surfaceOutput{resource: displayResource, cells: cells}
	if err := o.frame(&frame, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if frame.colon || !reflect.DeepEqual(frame.cells, []uint16{63, 64, 119, 124}) {
		t.Fatalf("text frame = %+v", frame)
	}
}

func TestSurfaceOverrideReplacementAndReset(t *testing.T) {
	var slots surfaceOutputs
	makeOutput := func(name string) *surfaceOutput {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return &surfaceOutput{ctx: ctx, cancel: cancel, resource: ring.ResourceID, name: name}
	}
	old, newer := makeOutput("night"), makeOutput("solid")
	if err := slots.replace(ring.ResourceID, "", old, 1); err != nil {
		t.Fatal(err)
	}
	if slots.next(ring.ResourceID) != old {
		t.Fatal("night light was not queued")
	}
	if err := slots.replace(ring.ResourceID, "", newer, 2); err != nil {
		t.Fatal(err)
	}
	if old.ctx.Err() == nil {
		t.Fatal("replaced output retains ownership")
	}
	slots.clear(old) // Late completion of the old presentation must not clear its replacement.
	if err := slots.replace(ring.ResourceID, "night", nil, 4); err != nil {
		t.Fatal(err)
	}
	if slots.next(ring.ResourceID) != newer || newer.ctx.Err() != nil {
		t.Fatal("new output was removed")
	}
	if err := slots.replace(ring.ResourceID, "", makeOutput("night"), 3); err == nil {
		t.Fatal("older night light request resurrected after off")
	}
	if err := slots.replace(ring.ResourceID, "", nil, 6); err != nil {
		t.Fatal(err)
	}
	if err := slots.replace(ring.ResourceID, "", makeOutput("solid"), 5); err == nil {
		t.Fatal("older ring request resurrected after reset")
	}
	if newer.ctx.Err() == nil || slots.next(ring.ResourceID) != nil {
		t.Fatal("reset did not release output")
	}
}

func TestSurfaceRejectsInvalidArgumentsAndAbsentOutputs(t *testing.T) {
	for _, args := range []map[string]any{{"scene": "invalid"}, {"color": "+0f000"}, {"brightness": float64(101)}, {"brightness": "80"}} {
		if err := ringOutput(&surfaceOutput{}, &protocol.Command{Action: commands.ActionRingSet, Args: args}); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, text := range []string{"12345", "é", "!"} {
		if _, err := surfaceText(text); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
	var resources surfaceResources
	if err := json.Unmarshal([]byte(`{"resources":[{"resourceId":"display.segment.front","available":false,"segment":{"digitCount":4}},{"resourceId":"light.ring.main","available":true,"ring":{"supportsRgb":true}}]}`), &resources); err != nil {
		t.Fatal(err)
	}
	if ringOK, count, _ := resources.supported(); !ringOK || count != 0 {
		t.Fatalf("unsupported display reported available: %+v", resources)
	}
}

func TestSurfaceCapabilitiesReflectAvailablePresetsAndClock(t *testing.T) {
	presets := []capsulad.PresetInfo{{PresetID: "system.display.face.sleepy"}}
	if got := supportedSurfaceModes(displayModes, presets, false); !reflect.DeepEqual(got, []string{"text", "off", "sleep", "face"}) {
		t.Fatalf("display modes without clock = %v", got)
	}
	if got := supportedSurfaceModes(displayModes, presets, true); !reflect.DeepEqual(got, []string{"text", "clock", "off", "sleep", "face"}) {
		t.Fatalf("display modes with clock = %v", got)
	}
}

func TestSurfaceCommandsCanDrainOrBeCanceled(t *testing.T) {
	var jobs surfaceCommandJobs
	first, second := jobs.start(), jobs.start()
	first()
	select {
	case <-jobs.done:
		t.Fatal("completion unblocked while the second admitted command is still resolving")
	default:
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if jobs.wait(ctx) {
		t.Fatal("canceled turn waited for or committed a pending command")
	}
	second()
	if !jobs.wait(context.Background()) {
		t.Fatal("completed commands did not release the turn")
	}
}

func TestCanceledSurfaceResetDoesNotReleaseExistingOutput(t *testing.T) {
	s := &session{ctx: context.Background(), active: &turn{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := &surfaceOutput{ctx: ctx, cancel: cancel, resource: ring.ResourceID, name: "night"}
	if err := s.surfaces.replace(ring.ResourceID, "", o, 1); err != nil {
		t.Fatal(err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	for _, cmd := range []*protocol.Command{
		{Action: commands.ActionRingReset},
		{Action: commands.ActionLightNight, Args: map[string]any{"on": false}},
	} {
		if _, err := s.surfaceCommand(canceled, s.active, cmd, 2); err == nil || ctx.Err() != nil {
			t.Fatalf("canceled %s changed live output: %v", cmd.Action, err)
		}
	}
}

func TestDismissDiscardsPendingBeforeWakingTurnRunner(t *testing.T) {
	s := &session{
		a:   &Assistant{},
		log: log.New(io.Discard, "", 0),
		ctx: context.Background(),
	}
	ringCtx, cancelRing := context.WithCancel(s.ctx)
	defer cancelRing()
	queued := &surfaceOutput{ctx: ringCtx, cancel: cancelRing, resource: ring.ResourceID}
	displayCtx, cancelDisplay := context.WithCancel(s.ctx)
	defer cancelDisplay()
	visible := &surfaceOutput{ctx: displayCtx, cancel: cancelDisplay, resource: displayResource, presentation: new(capsulad.Presentation)}
	if err := s.surfaces.replace(ring.ResourceID, "", queued, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.surfaces.replace(displayResource, "", visible, 2); err != nil {
		t.Fatal(err)
	}
	if s.surfaces.next(displayResource) != visible {
		t.Fatal("display did not acquire its lease")
	}
	// Make the cancellation transition itself attempt to claim the queued
	// request. Discarding it after cancelForAlarm returns is already too late.
	active := &turn{cancel: func() {
		if got := s.surfaces.next(ring.ResourceID); got != nil {
			t.Error("dismissal left pending output claimable when canceling the turn")
		}
	}}
	s.active = active
	if s.cancelForAlarm() != active || ringCtx.Err() == nil || displayCtx.Err() != nil {
		t.Fatal("dismissal did not discard only pending output")
	}
}

func TestHelloAndExecutionOmitUnavailableSurfaceActions(t *testing.T) {
	a := &Assistant{}
	hardware := surfaceHardware{rgbRing: true}
	caps := a.hello(config.Default(), hardware).Hello.Capabilities
	for _, action := range []string{commands.ActionRingSet, commands.ActionRingReset, commands.ActionLightNight, commands.ActionSensorsGet} {
		if !slices.Contains(caps, action) {
			t.Errorf("hello omitted %q", action)
		}
	}
	s := &session{surfaceHardware: hardware}
	for _, action := range []string{commands.ActionDisplayShow, commands.ActionDisplayReset} {
		if slices.Contains(caps, action) {
			t.Errorf("hello advertised %q without a display", action)
		}
		if _, err := s.executeCommand(context.Background(), nil, &protocol.Command{Action: action}, 1); err == nil {
			t.Errorf("accepted unadvertised action %q", action)
		}
	}
}

func TestCaptureSelectionWaitsForAnyInitiallyUnselectedGrant(t *testing.T) {
	if err := waitCaptureSelection(context.Background(), capsulad.CaptureInfo{Selected: true}, nil); err != nil {
		t.Fatalf("selected grant did not succeed without an event: %v", err)
	}
	for _, ready := range []bool{false, true} {
		events := make(chan capsulad.CaptureEvent, 2)
		events <- capsulad.CaptureEvent{Selected: false}
		events <- capsulad.CaptureEvent{Selected: true}
		if err := waitCaptureSelection(context.Background(), capsulad.CaptureInfo{Ready: ready}, events); err != nil {
			t.Fatalf("unselected grant with ready=%t did not wait for actual selection: %v", ready, err)
		}
	}
	events := make(chan capsulad.CaptureEvent)
	close(events)
	if err := waitCaptureSelection(context.Background(), capsulad.CaptureInfo{}, events); err == nil {
		t.Fatal("a capture that closed before becoming selected was accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitCaptureSelection(ctx, capsulad.CaptureInfo{}, nil); err != context.Canceled {
		t.Fatalf("canceled selection wait = %v", err)
	}
}

func TestIdleActivationCancelsAcquiringSurfaceButKeepsPublishedOutput(t *testing.T) {
	s := &session{a: &Assistant{}, turns: make(chan activationItem, 1)}
	ringCtx, cancelRing := context.WithCancel(context.Background())
	defer cancelRing()
	displayCtx, cancelDisplay := context.WithCancel(context.Background())
	defer cancelDisplay()
	ringOutput := &surfaceOutput{ctx: ringCtx, cancel: cancelRing, resource: ring.ResourceID}
	displayOutput := &surfaceOutput{ctx: displayCtx, cancel: cancelDisplay, resource: displayResource, presentation: new(capsulad.Presentation)}
	if err := s.surfaces.replace(ring.ResourceID, "", ringOutput, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.surfaces.replace(displayResource, "", displayOutput, 2); err != nil {
		t.Fatal(err)
	}
	if s.surfaces.next(ring.ResourceID) != ringOutput {
		t.Fatal("ring capture did not begin acquiring")
	}
	s.onActivation(activationItem{})
	if len(s.turns) != 1 || ringCtx.Err() == nil || displayCtx.Err() != nil {
		t.Fatal("accepted activation did not cancel acquiring output only")
	}
}

func TestTerminalFailureSerializesWithSurfaceCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{ctx: ctx, log: log.New(io.Discard, "", 0)}
	tr := &turn{session: s, ctx: ctx, id: "local", started: true}
	s.active = tr
	wireCtx, err := tr.pluginContext("local")
	if err != nil {
		t.Fatal(err)
	}
	outputCtx, outputCancel := context.WithCancel(context.Background())
	defer outputCancel()
	s.surfaces.display = &surfaceOutput{ctx: outputCtx, cancel: outputCancel, resource: displayResource}

	// Make reset pass its session/context check and block on the surface lock.
	s.surfaces.mu.Lock()
	commitDone := make(chan error, 1)
	go func() { commitDone <- s.commitSurface(wireCtx, tr, displayResource, "", nil, 1) }()
	deadline := time.Now().Add(time.Second)
	for {
		if !s.mu.TryLock() {
			break
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			s.surfaces.mu.Unlock()
			t.Fatal("surface commit did not acquire session lock")
		}
		time.Sleep(time.Millisecond)
	}
	failed := make(chan struct{})
	go func() {
		tr.fail("microphone stream ended")
		close(failed)
	}()
	select {
	case <-failed:
		s.surfaces.mu.Unlock()
		t.Fatal("failure fence passed a surface commit holding session lock")
	case <-time.After(20 * time.Millisecond):
	}
	s.surfaces.mu.Unlock()
	if err := <-commitDone; err != nil {
		t.Fatalf("earlier commit: %v", err)
	}
	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("failure fence deadlocked after surface commit")
	}
	if wireCtx.Err() == nil {
		t.Fatal("failure did not cancel wire context")
	}
	if ctx.Err() != nil {
		t.Fatal("terminal failure cancelled the parent needed for the error cue")
	}
	if _, err := tr.pluginContext("local"); err == nil {
		t.Fatal("failed turn admitted a new plugin command")
	}
	if err := s.commitSurface(wireCtx, tr, displayResource, "", nil, 2); err == nil {
		t.Fatal("surface reset committed after terminal failure")
	}
}

func TestBargeInCancelsBeforeSurfaceCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	entered, release := make(chan struct{}), make(chan struct{})
	a := New(ctx, capsulad.Env{}, nil, log.New(io.Discard, "", 0))
	s := &session{a: a, ctx: ctx, log: a.log, turns: make(chan activationItem, 1)}
	tr := &turn{session: s, ctx: turnCtx, id: "old", started: true}
	tr.cancel = func() {
		close(entered)
		<-release
		cancelTurn()
	}
	tr.setState(turnStateThinking)
	s.active = tr
	wireCtx, err := tr.pluginContext("old")
	if err != nil {
		t.Fatal(err)
	}
	outputCtx, outputCancel := context.WithCancel(ctx)
	defer outputCancel()
	output := &surfaceOutput{ctx: outputCtx, cancel: outputCancel, resource: displayResource}
	s.surfaces.display = output

	activationDone := make(chan struct{})
	go func() {
		s.onActivation(activationItem{activation: &capsulad.Activation{ID: "new"}})
		close(activationDone)
	}()
	<-entered // Cancellation has begun, but the turn context is not yet cancelled.
	commitDone := make(chan error, 1)
	go func() { commitDone <- s.commitSurface(wireCtx, tr, displayResource, "", nil, 1) }()
	select {
	case err := <-commitDone:
		close(release)
		t.Fatalf("surface commit escaped during barge-in cancellation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-activationDone:
	case <-time.After(time.Second):
		t.Fatal("barge-in cancellation deadlocked")
	}
	select {
	case err := <-commitDone:
		if err == nil {
			t.Fatal("old turn committed surface reset after barge-in")
		}
	case <-time.After(time.Second):
		t.Fatal("surface commit remained blocked")
	}
	if s.surfaces.display != output || outputCtx.Err() != nil {
		t.Fatal("barge-in let the old turn reset the existing surface")
	}
}
