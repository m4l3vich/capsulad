package webui

import (
	"testing"

	mediav1 "capsulad/gen/go/capsulad/contracts/media/v1"
	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	webv1 "capsulad/gen/go/capsulad/web/v1"
)

// Paused Now Playing rows. Interaction contract: trigger - Pause on the
// Overview card (or on the source itself); feedback - the row stays with its
// track, now PLAYBACK_PAUSED, so the card offers Play instead of Pause and the
// position stays at the paused value (the overview is rebuilt only on visible
// changes, never on a position tick); ownership - the row is the framework's
// projection of the source's own evidence, and Play is the public
// BluetoothMediaService/MediaPlayerService command; interruption - a Play the
// source has not acted on leaves the row paused, it does not become playing on
// the command alone; dismissal - the source stops, disconnects or loses its
// track; final state - playing again once playback is observed, or no row.

func pausedBluetoothSource() *frameworkv1.BluetoothMediaState {
	state := connectedBluetoothSource()
	state.Playing, state.DirectionPlaying, state.ObservedPlaying = false, false, false
	state.ObservedPaused = true
	return state
}

func bluetoothRowOf(overview *webv1.OverviewView) *webv1.MediaPlayerView {
	provider := overviewProvider(overview, webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_FRAMEWORK_BLUETOOTH_MEDIA)
	if provider == nil || len(provider.GetPlayers()) != 1 {
		return nil
	}
	return provider.GetPlayers()[0]
}

func sendBluetoothAction(t *testing.T, conn *wsTestConn, reqID uint64, action webv1.MediaAction) {
	t.Helper()
	conn.send(&webv1.ClientFrame{RequestId: reqID, Body: &webv1.ClientFrame_Command{Command: &webv1.Command{
		Op: &webv1.Command_Media{Media: &webv1.MediaCommand{
			Kind:     webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_FRAMEWORK_BLUETOOTH_MEDIA,
			PlayerId: frameworkBluetoothPlayerID,
			Action:   action,
		}},
	}}})
	if media := conn.waitResult(t, reqID).GetMedia(); media == nil || !media.GetAccepted() {
		t.Fatalf("%s was not accepted", action)
	}
}

// TestOverviewKeepsPausedBluetoothRowAndResumesIt is the owner's report at the
// Web UI boundary: the iPhone's playing row, Pause on the card, and the card
// still shows the track as paused; Play on the card sends BLUETOOTH_MEDIA_PLAY,
// the row stays paused until the phone reports playback, then it is playing
// again; a disconnect while paused removes it.
func TestOverviewKeepsPausedBluetoothRowAndResumesIt(t *testing.T) {
	env := newTestEnv(t)
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_STOPPED, "Aurora"))
	env.back.setBluetoothMedia(connectedBluetoothSource())
	conn, _, _ := connectSession(t, env)
	conn.send(&webv1.ClientFrame{RequestId: 90, Body: &webv1.ClientFrame_Subscribe{Subscribe: &webv1.Subscribe{
		Topic: webv1.Topic_TOPIC_OVERVIEW,
	}}})
	initial := conn.waitSnapshot(t, 90).GetOverview()
	if row := bluetoothRowOf(initial); row == nil || row.GetPlaybackState() != "PLAYBACK_PLAYING" {
		t.Fatalf("initial Bluetooth row = %v, want playing", row)
	}

	sendBluetoothAction(t, conn, 91, webv1.MediaAction_MEDIA_ACTION_PAUSE)
	paused := waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		row := bluetoothRowOf(overview)
		return row != nil && row.GetPlaybackState() == "PLAYBACK_PAUSED"
	})
	row := bluetoothRowOf(paused)
	if row.GetTitle() != "Scarlet Fire" || row.GetArtist() != "Otis McDonald" ||
		row.GetPositionMs() != 42000 || row.GetDurationMs() != 215000 || row.GetSourceName() != "Phone" {
		t.Fatalf("paused row lost its track: %v", row)
	}
	if !containsAction(row.GetSupportedActions(), "PLAY") {
		t.Fatalf("paused row has no PLAY action: %v", row.GetSupportedActions())
	}

	sendBluetoothAction(t, conn, 92, webv1.MediaAction_MEDIA_ACTION_PLAY)
	env.back.mu.Lock()
	commands := append([]frameworkv1.BluetoothMediaCommand(nil), env.back.btCommands...)
	env.back.mu.Unlock()
	want := []frameworkv1.BluetoothMediaCommand{
		frameworkv1.BluetoothMediaCommand_BLUETOOTH_MEDIA_PAUSE, frameworkv1.BluetoothMediaCommand_BLUETOOTH_MEDIA_PLAY,
	}
	if len(commands) != len(want) || commands[0] != want[0] || commands[1] != want[1] {
		t.Fatalf("Bluetooth commands = %v, want %v", commands, want)
	}
	// The command alone is not playback: a fresh snapshot still says paused.
	conn.send(&webv1.ClientFrame{RequestId: 93, Body: &webv1.ClientFrame_SnapshotRequest{
		SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_OVERVIEW},
	}})
	if row := bluetoothRowOf(conn.waitSnapshot(t, 93).GetOverview()); row == nil || row.GetPlaybackState() != "PLAYBACK_PAUSED" {
		t.Fatalf("row after an unobserved Play = %v, want still paused", row)
	}

	// The phone resumes; the framework observes it.
	env.back.setBluetoothMedia(connectedBluetoothSource())
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		row := bluetoothRowOf(overview)
		return row != nil && row.GetPlaybackState() == "PLAYBACK_PLAYING"
	})

	// Paused again, then the phone disconnects: no row, no error card.
	env.back.setBluetoothMedia(pausedBluetoothSource())
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		row := bluetoothRowOf(overview)
		return row != nil && row.GetPlaybackState() == "PLAYBACK_PAUSED"
	})
	env.back.setBluetoothMedia(&frameworkv1.BluetoothMediaState{Revision: 50})
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		return len(overview.GetProviders()) == 0
	})
}

func containsAction(actions []string, want string) bool {
	for _, action := range actions {
		if action == want {
			return true
		}
	}
	return false
}

// TestOverviewOmitsIdleConnectedBluetooth keeps the "no card for a phone that
// merely connected" rule: present with the previous session's track, but
// neither observed playing nor paused-and-resumable, it adds no row.
func TestOverviewOmitsIdleConnectedBluetooth(t *testing.T) {
	env := newTestEnv(t)
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_STOPPED, "Aurora"))
	idle := connectedBluetoothSource()
	idle.Playing, idle.DirectionPlaying, idle.ObservedPlaying, idle.ObservedPaused = false, false, false, false
	env.back.setBluetoothMedia(idle)
	conn, _, _ := connectSession(t, env)
	conn.send(&webv1.ClientFrame{RequestId: 94, Body: &webv1.ClientFrame_SnapshotRequest{
		SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_OVERVIEW},
	}})
	if providers := conn.waitSnapshot(t, 94).GetOverview().GetProviders(); len(providers) != 0 {
		t.Fatalf("providers = %v, want none for an idle connected phone", providers)
	}
}

// TestOverviewNowPlayingOrdersForDisplay: the card shows the first provider,
// ordered for display as a playing app player, a paused app player, the
// Bluetooth source, then any other app state. This is not a promise that the
// physical key selects the same provider: the key ranks players independently.
func TestOverviewNowPlayingOrdersForDisplay(t *testing.T) {
	env := newTestEnv(t)
	env.back.mu.Lock()
	env.back.runs = append(env.back.runs, &frameworkv1.AppRun{
		RunId: "run-3", AppId: "org.example.idle", Pid: 44, State: frameworkv1.AppRunState_APP_READY,
		Runtime: frameworkv1.ApplicationRuntime_RUNTIME_NATIVE,
	})
	env.back.mu.Unlock()
	conn, _, _ := connectSession(t, env)
	order := func(reqID uint64) []string {
		t.Helper()
		conn.send(&webv1.ClientFrame{RequestId: reqID, Body: &webv1.ClientFrame_SnapshotRequest{
			SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_OVERVIEW},
		}})
		var out []string
		for _, provider := range conn.waitSnapshot(t, reqID).GetOverview().GetProviders() {
			name := provider.GetAppId()
			if name == "" {
				name = "bluetooth"
			}
			out = append(out, name)
		}
		return out
	}
	check := func(reqID uint64, want ...string) {
		t.Helper()
		got := order(reqID)
		if len(got) != len(want) {
			t.Fatalf("provider order = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("provider order = %v, want %v", got, want)
			}
		}
	}

	// A paused app player is the key's target before a playing phone.
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("p", mediav1.PlaybackState_PLAYBACK_PAUSED, "Paused"))
	env.back.setMediaPlayers("org.example.idle",
		mediaPlayer("q", mediav1.PlaybackState_PLAYBACK_STOPPED, "Stopped"))
	env.back.setBluetoothMedia(connectedBluetoothSource())
	check(95, "org.example.player", "bluetooth")

	// A playing app player beats a paused one regardless of app id order.
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("p", mediav1.PlaybackState_PLAYBACK_PAUSED, "Paused"))
	env.back.setMediaPlayers("org.example.idle",
		mediaPlayer("q", mediav1.PlaybackState_PLAYBACK_PLAYING, "Playing"))
	env.back.setBluetoothMedia(pausedBluetoothSource())
	check(96, "org.example.idle", "org.example.player", "bluetooth")

	// A merely buffering app player comes after the Bluetooth source.
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("p", mediav1.PlaybackState_PLAYBACK_BUFFERING, "Buffering"))
	env.back.setMediaPlayers("org.example.idle",
		mediaPlayer("q", mediav1.PlaybackState_PLAYBACK_STOPPED, "Stopped"))
	check(97, "bluetooth", "org.example.player")
}

// TestAssistantOverviewListsPausedMediaWithItsState: the MCP overview is the
// same projection, so a paused source appears with an explicit
// PLAYBACK_PAUSED playback_state (an existing field, not a new meaning of an
// old one) and without its peer name for an assistant key.
func TestAssistantOverviewListsPausedMediaWithItsState(t *testing.T) {
	env := newTestEnv(t)
	key := assistantKey(t, env)
	session := mcpInitialize(t, env, key)
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_PAUSED, "Aurora"))
	env.back.setBluetoothMedia(pausedBluetoothSource())

	overview := requireToolResult(t, env, key, session, "get_state", map[string]any{"topic": "overview"})["overview"].(map[string]any)
	providers, _ := overview["providers"].([]any)
	if len(providers) != 2 {
		t.Fatalf("assistant now playing = %v, want the paused app and the paused source", providers)
	}
	for _, raw := range providers {
		player := raw.(map[string]any)["players"].([]any)[0].(map[string]any)
		if player["playback_state"] != "PLAYBACK_PAUSED" {
			t.Fatalf("assistant row = %v, want PLAYBACK_PAUSED", player)
		}
		requireAbsent(t, player, "source_name", "media_name")
	}
}
