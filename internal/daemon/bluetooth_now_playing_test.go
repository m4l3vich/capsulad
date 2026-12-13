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
// to end on the host:
//   - phone-side pause/resume while the transport stays active: watch and
//     snapshot publish the paused row at the reported position, keep the
//     installed stream, send no AVRCP commands, and resume on the phone's report;
//   - Web UI pause -> row stays paused with its track -> Web UI play -> AVRCP
//     play sent, row stays paused until the phone starts -> new transport
//     acquired and row is playing again across two round trips without leaks;
//   - ignored Play leaves the row paused; disconnect while paused removes it.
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
	waitWatched("playing", "watched playing row")

	// Phone-side pause while transport and packets continue: watch and snapshot
	// publish paused at the reported position, keep the stream, and send no
	// AVRCP command; phone-side resume flips back to playing.
	pausedAt := nowPlayingMedia(false)
	pausedAt.PositionMS = 61000
	sink.SetMedia(pausedAt)
	phonePaused := waitWatched("paused", "watched row paused by the phone")
	if phonePaused.GetPositionMs() != 61000 || phonePaused.GetTitle() != nowPlayingTitle || phonePaused.GetDurationMs() != 215000 {
		t.Fatalf("phone-side paused row = %v, want its track at the reported position", phonePaused)
	}
	if got := installedA2DPStream(d); got != stream {
		t.Fatal("a phone-side pause ended or replaced the stream the phone still owns")
	}
	if sent := sink.sentCommands(); len(sent) != 0 {
		t.Fatalf("the daemon sent %v for a pause made on the phone", sent)
	}
	if snap := waitBluetoothRow(t, client, "paused", "snapshot after a phone-side pause"); snap.GetPositionMs() != 61000 {
		t.Fatalf("snapshot after a phone-side pause = %v", snap)
	}
	sink.SetMedia(nowPlayingMedia(true))
	waitWatched("playing", "watched row resumed by the phone")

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
		waitWatched("paused", "watched paused row")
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
		waitWatched("playing", "watched row playing again")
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
	waitWatched("none", "watched row removed on disconnect")
	checkA2DPOwnership(t, d, sink, nil)
}
