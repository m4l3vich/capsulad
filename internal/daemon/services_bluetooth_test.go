package daemon

import (
	"context"
	"testing"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/bluetooth"
)

// directionFake is a manager whose resolved direction and exact media state can
// disagree, which is the stale-status case a now-playing projection must not
// turn into a row.
type directionFake struct {
	*bluetooth.Memory
	direction bluetooth.Direction
}

func (f *directionFake) PlaybackDirection(context.Context) (bluetooth.Direction, error) {
	return f.direction, nil
}

// TestBluetoothMediaStateProjection pins BluetoothMediaService.stateProto's
// observed_playing and observed_paused rules:
//   - receipt/transport/status playback is observed playing; command memory is
//     not until Confirmed by the peer's own evidence;
//   - a stale AVRCP status after a Pause command is not observed playing and,
//     when resumable, reports observed_paused;
//   - a phone that merely connected (even carrying stale metadata), a stopped
//     player, or a reconnect before new playback produces no Now Playing row.
func TestBluetoothMediaStateProjection(t *testing.T) {
	t.Run("direction-evidence-and-confirmation", func(t *testing.T) {
		const address = "AA:BB:CC:DD:EE:40"
		fake := &directionFake{Memory: bluetooth.NewMemory()}
		fake.Memory.SimulateConnect(bluetooth.Device{Address: address, Name: "Phone"},
			bluetooth.MediaState{Present: true, Playing: false, DeviceAddress: address, DeviceName: "Phone"})
		service := &bluetoothMediaService{d: &Daemon{bt: fake}}
		state := func() *frameworkv1.BluetoothMediaState {
			t.Helper()
			media, err := fake.Memory.Media(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			return service.stateProto(context.Background(), media)
		}

		// A MediaControl1-only source publishes no AVRCP status; sink receipts
		// are the observation that keeps it visible.
		fake.direction = bluetooth.Direction{Present: true, Playing: true, Evidence: bluetooth.EvidenceReceipt}
		if got := state().GetObservedPlaying(); !got {
			t.Fatal("receipt-backed playback is not observed")
		}

		// A command this daemon sent is not evidence the peer acted on it.
		fake.direction = bluetooth.Direction{Present: true, Playing: true, Evidence: bluetooth.EvidenceMemory}
		if got := state().GetObservedPlaying(); got {
			t.Fatal("command-memory direction reported as observed playback")
		}

		// The stale-status case: state.Playing still true after this daemon paused
		// the source, while the resolved direction is command memory saying paused.
		fake.Memory.SimulateConnect(bluetooth.Device{Address: address, Name: "Phone"},
			bluetooth.MediaState{Present: true, Playing: true, Title: nowPlayingTitle, DeviceAddress: address, DeviceName: "Phone"})
		fake.direction = bluetooth.Direction{Present: true, Playing: false, Evidence: bluetooth.EvidenceMemory}
		if got := state().GetObservedPlaying(); got {
			t.Fatal("stale AVRCP status reported as observed playback after a pause command")
		}

		// Once paused from observed playback, an unconfirmed remembered Play
		// keeps the row paused, peer confirmation flips it to playing, and a
		// remembered Pause over stale status is already paused.
		if err := fake.Memory.Command(context.Background(), bluetooth.CommandPause); err != nil {
			t.Fatal(err)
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
	})

	t.Run("resumable-row-lifecycle", func(t *testing.T) {
		mem := bluetooth.NewMemory()
		service := &bluetoothMediaService{d: &Daemon{bt: mem}}
		row := func(what string) string {
			t.Helper()
			media, err := mem.Media(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			state := service.stateProto(context.Background(), media)
			if state.GetObservedPlaying() && state.GetObservedPaused() {
				t.Fatalf("%s: both playing and paused: %v", what, state)
			}
			return bluetoothRow(state)
		}
		dev := bluetooth.Device{Address: resumeTestAddress, Name: "Test Phone"}
		mem.SimulateConnect(dev, nowPlayingMedia(false))
		if got := row("connected paused"); got != "none" {
			t.Fatalf("connected-but-never-played phone row = %s, want none", got)
		}
		if err := mem.Command(context.Background(), bluetooth.CommandPlay); err != nil {
			t.Fatal(err)
		}
		if got := row("playing"); got != "playing" {
			t.Fatalf("playing row = %s", got)
		}
		if err := mem.Command(context.Background(), bluetooth.CommandPause); err != nil {
			t.Fatal(err)
		}
		if got := row("paused"); got != "paused" {
			t.Fatalf("paused row = %s", got)
		}
		mem.SimulateStop()
		if got := row("stopped"); got != "none" {
			t.Fatalf("stopped row = %s, want none", got)
		}
		if err := mem.Command(context.Background(), bluetooth.CommandPlay); err != nil {
			t.Fatal(err)
		}
		mem.SimulateDisconnect(resumeTestAddress)
		if got := row("disconnected"); got != "none" {
			t.Fatalf("disconnected row = %s, want none", got)
		}
		mem.SimulateConnect(dev, nowPlayingMedia(false))
		if got := row("reconnected paused"); got != "none" {
			t.Fatalf("reconnected paused row = %s, want none until it plays", got)
		}
	})
}
