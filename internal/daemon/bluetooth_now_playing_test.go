package daemon

import (
	"context"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/bluetooth"
)

// Paused Bluetooth Now Playing, as reported from the device: an iPhone plays,
// the Web UI's pause pauses it, and the card was replaced by "Nothing is
// playing" because the projection listed only observed playback.
//
// Interaction contract: trigger - the Web UI's Pause or Play on the Bluetooth
// row, which is BluetoothMediaService.Command(PAUSE/PLAY) over the daemon's
// socket (exactly what internal/webui's opFrameworkMedia sends); feedback - the
// framework keeps publishing the source with observed_paused and its track
// while it is paused, and observed_playing once the phone has actually
// resumed (its status or the re-acquired transport), never on the strength of
// the command alone; ownership - the 5b25888 A2DP path: a suspend ends the
// stream and releases its transport once, a start re-acquires; interruption -
// a Play the phone never acts on leaves the row paused; dismissal - a
// disconnect removes the source; final state - after pause/play round trips one
// stream on the current transport, no leaked readers, descriptors or
// ownership.

// holdPlay makes the fake source behave like a phone whose AVRCP Play is
// acknowledged but acted on only when the test says so (resume) — the order a
// real source follows: status and A2DP START arrive after the passthrough.
func (f *fakeA2DPSource) Command(ctx context.Context, cmd bluetooth.Command) error {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	hold := f.holdPlay
	f.mu.Unlock()
	if hold && cmd == bluetooth.CommandPlay {
		media, err := f.Memory.Media(ctx)
		if err != nil {
			return err
		}
		if !media.Present {
			return bluetooth.ErrNoSource
		}
		return nil
	}
	return f.Memory.Command(ctx, cmd)
}

func (f *fakeA2DPSource) sentCommands() []bluetooth.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bluetooth.Command(nil), f.commands...)
}

const nowPlayingTitle = "Scarlet Fire"

func nowPlayingMedia(playing bool) bluetooth.MediaState {
	return bluetooth.MediaState{
		Present: true, Playing: playing, DeviceAddress: resumeTestAddress, DeviceName: "Test Phone",
		Title: nowPlayingTitle, Artist: "Otis McDonald", Album: "Single",
		DurationMS: 215000, PositionMS: 42000,
	}
}

// bluetoothRow is the projection internal/webui renders from one framework
// state: playing, paused, or no row.
func bluetoothRow(state *frameworkv1.BluetoothMediaState) string {
	switch {
	case !state.GetPresent():
		return "none"
	case state.GetObservedPlaying():
		return "playing"
	case state.GetObservedPaused():
		return "paused"
	default:
		return "none"
	}
}

func waitBluetoothRow(t *testing.T, client frameworkv1.BluetoothMediaServiceClient, want, what string) *frameworkv1.BluetoothMediaState {
	t.Helper()
	var last *frameworkv1.BluetoothMediaState
	waitFor(t, 3*time.Second, what, func() bool {
		state, err := client.GetState(context.Background(), &frameworkv1.GetBluetoothMediaStateRequest{})
		if err != nil {
			return false
		}
		last = state
		return bluetoothRow(state) == want
	})
	if last.GetObservedPlaying() && last.GetObservedPaused() {
		t.Fatalf("%s: state is both playing and paused: %v", what, last)
	}
	return last
}

func command(t *testing.T, client frameworkv1.BluetoothMediaServiceClient, cmd frameworkv1.BluetoothMediaCommand) {
	t.Helper()
	if _, err := client.Command(context.Background(), &frameworkv1.BluetoothMediaCommandRequest{Command: cmd}); err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
}

// TestBluetoothNowPlayingPauseAndResumeFromTheWebUI is the owner's report end
// to end on the host: playing row -> Web UI pause -> the row stays, paused,
// with its track -> Web UI play -> AVRCP play sent, the row stays paused until
// the phone actually starts -> the new transport is acquired and the row is
// playing again; a second round trip leaks and double-releases nothing; a Play
// the phone ignores leaves the row paused; disconnecting while paused removes
// it.
func TestBluetoothNowPlayingPauseAndResumeFromTheWebUI(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, _ := startA2DPSinkDaemon(t, sink)
	frames := sbcTestFrames(t)
	conn := d.localClientConn()
	t.Cleanup(func() { _ = conn.Close() })
	client := frameworkv1.NewBluetoothMediaServiceClient(conn)

	// A live watcher (the Web UI's change feed) sees every transition too.
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	watch, err := client.WatchState(watchCtx, &frameworkv1.WatchBluetoothMediaStateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	rows := make(chan string, 64)
	go func() {
		for {
			state, err := watch.Recv()
			if err != nil {
				close(rows)
				return
			}
			rows <- bluetoothRow(state)
		}
	}()
	waitWatchedRow := func(want, what string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case row, ok := <-rows:
				if !ok {
					t.Fatalf("%s: watch ended", what)
				}
				if row == want {
					return
				}
			case <-deadline:
				t.Fatalf("%s: the watch never published %q", what, want)
			}
		}
	}

	sink.SetMedia(nowPlayingMedia(true))
	paths := []string{
		"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0",
		"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd1",
		"/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd2",
	}
	sink.configure(paths[0])
	sink.start(paths[0])
	stream := waitStreamOn(t, d, paths[0], "stream on the first transport")
	play := feedSource(t, sink, paths[0], frames)
	waitAudible(t, d, "first transport")
	waitBluetoothRow(t, client, "playing", "playing row")
	waitWatchedRow("playing", "watched playing row")

	sink.mu.Lock()
	sink.holdPlay = true
	sink.mu.Unlock()
	for cycle, next := range paths[1:] {
		prev := paths[cycle]

		// Web UI pause: the phone pauses and suspends its stream.
		command(t, client, frameworkv1.BluetoothMediaCommand_BLUETOOTH_MEDIA_PAUSE)
		play.halt()
		sink.suspend(prev, true)
		waitFor(t, 3*time.Second, "stream ended after the suspend", func() bool {
			return installedA2DPStream(d) == nil
		})
		paused := waitBluetoothRow(t, client, "paused", "row kept as paused")
		waitWatchedRow("paused", "watched paused row")
		if paused.GetTitle() != nowPlayingTitle || paused.GetArtist() != "Otis McDonald" ||
			paused.GetPositionMs() != 42000 || paused.GetDurationMs() != 215000 {
			t.Fatalf("paused row lost its track or position: %v", paused)
		}
		checkA2DPOwnership(t, d, sink, nil)

		// Web UI play: AVRCP play is sent; until the phone acts the row
		// stays paused rather than claiming playback.
		before := len(sink.sentCommands())
		command(t, client, frameworkv1.BluetoothMediaCommand_BLUETOOTH_MEDIA_PLAY)
		if sent := sink.sentCommands(); len(sent) != before+1 || sent[before] != bluetooth.CommandPlay {
			t.Fatalf("commands after Play = %v, want one AVRCP play", sent)
		}
		if row := bluetoothRow(waitBluetoothRow(t, client, "paused", "pending play")); row != "paused" {
			t.Fatalf("row before the phone started = %s", row)
		}

		// The phone resumes: status playing, then A2DP START on a
		// reconfigured transport, which the daemon acquires.
		sink.SetMedia(nowPlayingMedia(true))
		sink.remove(prev)
		sink.configure(next)
		sink.start(next)
		stream = waitStreamOn(t, d, next, "stream on the resumed transport")
		play = feedSource(t, sink, next, frames)
		waitAudible(t, d, "resumed transport")
		waitBluetoothRow(t, client, "playing", "row playing again")
		waitWatchedRow("playing", "watched row playing again")
		if n := sink.acquiredFrom(next); n != 1 {
			t.Fatalf("%s acquired %d time(s), want 1", next, n)
		}
		checkA2DPOwnership(t, d, sink, stream)
	}
	if n := activePlaybacks(d); n != 1 {
		t.Fatalf("%d Bluetooth playback stream(s) after two round trips, want 1", n)
	}

	// A Play the phone never acts on: the row stays paused (with Play
	// available) instead of showing playback that is not happening.
	command(t, client, frameworkv1.BluetoothMediaCommand_BLUETOOTH_MEDIA_PAUSE)
	play.halt()
	sink.suspend(paths[2], true)
	waitBluetoothRow(t, client, "paused", "paused before an ignored play")
	command(t, client, frameworkv1.BluetoothMediaCommand_BLUETOOTH_MEDIA_PLAY)
	time.Sleep(300 * time.Millisecond)
	if row := bluetoothRow(waitBluetoothRow(t, client, "paused", "ignored play")); row != "paused" {
		t.Fatalf("row after an ignored play = %s", row)
	}
	if installedA2DPStream(d) != nil {
		t.Fatal("a stream was installed although the phone never started")
	}

	// Disconnect while paused removes the row.
	sink.SimulateDisconnect(resumeTestAddress)
	waitBluetoothRow(t, client, "none", "row removed on disconnect")
	waitWatchedRow("none", "watched row removed on disconnect")
	checkA2DPOwnership(t, d, sink, nil)
}

// TestBluetoothNowPlayingRowRules pins which framework states are rows: a phone
// that only connected (even one carrying the previous session's track) is not,
// a stopped player is not, and a reconnect starts unlatched.
func TestBluetoothNowPlayingRowRules(t *testing.T) {
	mem := bluetooth.NewMemory()
	service := &bluetoothMediaService{d: &Daemon{bt: mem}}
	row := func(what string) *frameworkv1.BluetoothMediaState {
		t.Helper()
		media, err := mem.Media(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		state := service.stateProto(context.Background(), media)
		if state.GetObservedPlaying() && state.GetObservedPaused() {
			t.Fatalf("%s: both playing and paused: %v", what, state)
		}
		return state
	}
	dev := bluetooth.Device{Address: resumeTestAddress, Name: "Test Phone"}
	mem.SimulateConnect(dev, nowPlayingMedia(false))
	if got := bluetoothRow(row("connected paused")); got != "none" {
		t.Fatalf("connected-but-never-played phone row = %s, want none", got)
	}
	if err := mem.Command(context.Background(), bluetooth.CommandPlay); err != nil {
		t.Fatal(err)
	}
	if got := bluetoothRow(row("playing")); got != "playing" {
		t.Fatalf("playing row = %s", got)
	}
	if err := mem.Command(context.Background(), bluetooth.CommandPause); err != nil {
		t.Fatal(err)
	}
	if got := bluetoothRow(row("paused")); got != "paused" {
		t.Fatalf("paused row = %s", got)
	}
	mem.SimulateStop()
	if got := bluetoothRow(row("stopped")); got != "none" {
		t.Fatalf("stopped row = %s, want none", got)
	}
	if err := mem.Command(context.Background(), bluetooth.CommandPlay); err != nil {
		t.Fatal(err)
	}
	mem.SimulateDisconnect(resumeTestAddress)
	if got := bluetoothRow(row("disconnected")); got != "none" {
		t.Fatalf("disconnected row = %s, want none", got)
	}
	mem.SimulateConnect(dev, nowPlayingMedia(false))
	if got := bluetoothRow(row("reconnected paused")); got != "none" {
		t.Fatalf("reconnected paused row = %s, want none until it plays", got)
	}
}

// TestBluetoothObservedPausedWithResolvedDirection covers the BlueZ shape: a
// remembered Play the phone has not acted on keeps a resumable source paused,
// and the phone's own evidence (Confirmed) flips it to playing without waiting
// for the memory window; a remembered Pause over a stale "playing" status is
// already paused.
func TestBluetoothObservedPausedWithResolvedDirection(t *testing.T) {
	fake := &directionFake{Memory: bluetooth.NewMemory()}
	fake.Memory.SimulateConnect(bluetooth.Device{Address: resumeTestAddress, Name: "Test Phone"}, nowPlayingMedia(true))
	if err := fake.Memory.Command(context.Background(), bluetooth.CommandPause); err != nil {
		t.Fatal(err)
	}
	service := &bluetoothMediaService{d: &Daemon{bt: fake}}
	state := func() *frameworkv1.BluetoothMediaState {
		t.Helper()
		media, err := fake.Memory.Media(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return service.stateProto(context.Background(), media)
	}

	fake.direction = bluetooth.Direction{Present: true, Playing: true, Evidence: bluetooth.EvidenceMemory}
	if got := bluetoothRow(state()); got != "paused" {
		t.Fatalf("unconfirmed remembered Play row = %s, want paused", got)
	}
	fake.direction.Confirmed = true
	if got := bluetoothRow(state()); got != "playing" {
		t.Fatalf("confirmed remembered Play row = %s, want playing", got)
	}
	fake.direction = bluetooth.Direction{Present: true, Playing: false, Evidence: bluetooth.EvidenceMemory}
	if got := bluetoothRow(state()); got != "paused" {
		t.Fatalf("remembered Pause row = %s, want paused", got)
	}
}

// TestBluetoothNowPlayingFollowsAPauseMadeOnThePhone is the phone-side path:
// no command from this daemon; the phone reports paused (with the position it
// paused at) while its A2DP stream is still active and still delivering audio.
// The framework's change feed - what the Web UI's card follows - must publish
// the paused row on that report with the position frozen where the phone put
// it, keep the stream (the phone owns its suspend), and publish playing again
// when the phone resumes. The ordering of the phone's status against the
// sink's receipts on BlueZ is pinned in internal/bluetooth
// (TestPhoneSidePauseWinsOverReceiptsOfTheSameRun); the simulator's manager
// publishes the peer's status directly.
func TestBluetoothNowPlayingFollowsAPauseMadeOnThePhone(t *testing.T) {
	sink := newFakeA2DPSource(t)
	d, _ := startA2DPSinkDaemon(t, sink)
	frames := sbcTestFrames(t)
	conn := d.localClientConn()
	t.Cleanup(func() { _ = conn.Close() })
	client := frameworkv1.NewBluetoothMediaServiceClient(conn)

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	watch, err := client.WatchState(watchCtx, &frameworkv1.WatchBluetoothMediaStateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	states := make(chan *frameworkv1.BluetoothMediaState, 64)
	go func() {
		defer close(states)
		for {
			state, err := watch.Recv()
			if err != nil {
				return
			}
			states <- state
		}
	}()
	waitWatched := func(want, what string) *frameworkv1.BluetoothMediaState {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case state, ok := <-states:
				if !ok {
					t.Fatalf("%s: watch ended", what)
				}
				if bluetoothRow(state) == want {
					return state
				}
			case <-deadline:
				t.Fatalf("%s: the watch never published %q", what, want)
			}
		}
	}

	const path = "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF/fd0"
	sink.SetMedia(nowPlayingMedia(true))
	sink.configure(path)
	sink.start(path)
	stream := waitStreamOn(t, d, path, "stream on the transport")
	play := feedSource(t, sink, path, frames)
	defer play.halt()
	waitAudible(t, d, "playing")
	waitWatched("playing", "watched playing row")

	// Paused on the phone: status and position change, the transport and its
	// packets do not (yet).
	pausedAt := nowPlayingMedia(false)
	pausedAt.PositionMS = 61000
	sink.SetMedia(pausedAt)
	paused := waitWatched("paused", "watched row paused by the phone")
	if paused.GetPositionMs() != 61000 || paused.GetTitle() != nowPlayingTitle || paused.GetDurationMs() != 215000 {
		t.Fatalf("phone-side paused row = %v, want its track at the reported position", paused)
	}
	if got := installedA2DPStream(d); got != stream {
		t.Fatal("a phone-side pause ended or replaced the stream the phone still owns")
	}
	if sent := sink.sentCommands(); len(sent) != 0 {
		t.Fatalf("the daemon sent %v for a pause made on the phone", sent)
	}
	state, err := client.GetState(context.Background(), &frameworkv1.GetBluetoothMediaStateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if bluetoothRow(state) != "paused" || state.GetPositionMs() != 61000 {
		t.Fatalf("snapshot after a phone-side pause = %v", state)
	}

	// Resumed on the phone.
	sink.SetMedia(nowPlayingMedia(true))
	waitWatched("playing", "watched row resumed by the phone")
}
