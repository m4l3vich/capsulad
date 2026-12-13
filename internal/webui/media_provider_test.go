package webui

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	mediav1 "capsulad/gen/go/capsulad/contracts/media/v1"
	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	webv1 "capsulad/gen/go/capsulad/web/v1"
)

// connectedBluetoothSource is a playing phone that exposes AVRCP metadata, as
// the framework's BluetoothMediaService reports it. The resolved direction is
// what a source exposing only MediaControl1 can never publish as `playing`.
func connectedBluetoothSource() *frameworkv1.BluetoothMediaState {
	return &frameworkv1.BluetoothMediaState{
		Present:          true,
		Playing:          false,
		DeviceAddress:    "AA:BB:CC:DD:EE:FF",
		DeviceName:       "Phone",
		Title:            "Scarlet Fire",
		Artist:           "Otis McDonald",
		Album:            "Single",
		DurationMs:       215000,
		PositionMs:       42000,
		Revision:         7,
		DirectionKnown:   true,
		DirectionPlaying: true,
		// The sink's own packet receipts prove playback; Playing stays false
		// because a MediaControl1-only source publishes no AVRCP status.
		ObservedPlaying: true,
	}
}

// TestOverviewRendersConnectedBluetoothSource is the regression for the field
// report: a connected phone was playing while the Web UI said "Nothing is
// playing", because the only Bluetooth provider was a bundled application whose
// discovery depended on the app registry and a live run. The source is now a
// framework provider read from BluetoothMediaService, so a connected source
// renders one player with its metadata and transport actions.
func TestOverviewRendersConnectedBluetoothSource(t *testing.T) {
	env := newTestEnv(t)
	env.back.mu.Lock()
	env.back.btMedia = connectedBluetoothSource()
	env.back.mu.Unlock()
	conn, _, _ := connectSession(t, env)

	conn.send(&webv1.ClientFrame{RequestId: 70, Body: &webv1.ClientFrame_SnapshotRequest{
		SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_OVERVIEW},
	}})
	overview := conn.waitSnapshot(t, 70).GetOverview()

	var bluetooth *webv1.MediaProviderView
	for _, provider := range overview.GetProviders() {
		if provider.GetKind() == webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_FRAMEWORK_BLUETOOTH_MEDIA {
			bluetooth = provider
		}
	}
	if bluetooth == nil {
		t.Fatalf("overview has no framework Bluetooth provider: %v", overview.GetProviders())
	}
	if bluetooth.GetAppId() != "" {
		t.Fatalf("framework provider pretends to be an app: app_id %q", bluetooth.GetAppId())
	}
	if bluetooth.GetName() != "Bluetooth" {
		t.Fatalf("framework provider name = %q", bluetooth.GetName())
	}
	players := bluetooth.GetPlayers()
	if len(players) != 1 {
		t.Fatalf("framework provider players = %v, want one", players)
	}
	player := players[0]
	if player.GetPlayerId() != "bluetooth" {
		t.Fatalf("player id = %q", player.GetPlayerId())
	}
	// The source publishes no AVRCP status (Playing=false); the resolved
	// direction is playing, and that is what the transport buttons must show.
	if player.GetPlaybackState() != "PLAYBACK_PLAYING" {
		t.Fatalf("playback state = %q, want PLAYBACK_PLAYING from the resolved direction", player.GetPlaybackState())
	}
	if player.GetTitle() != "Scarlet Fire" || player.GetArtist() != "Otis McDonald" ||
		player.GetAlbum() != "Single" {
		t.Fatalf("metadata = %q/%q/%q", player.GetTitle(), player.GetArtist(), player.GetAlbum())
	}
	if player.GetSourceName() != "Phone" || player.GetAppName() != "Bluetooth" {
		t.Fatalf("identity = %q/%q", player.GetAppName(), player.GetSourceName())
	}
	if player.GetDurationMs() != 215000 || player.GetPositionMs() != 42000 || player.GetRevision() != 7 {
		t.Fatalf("position/revision = %d/%d/%d",
			player.GetPositionMs(), player.GetDurationMs(), player.GetRevision())
	}
	wantActions := []string{"PLAY", "PAUSE", "SKIP_NEXT", "SKIP_PREVIOUS"}
	got := player.GetSupportedActions()
	if len(got) != len(wantActions) {
		t.Fatalf("supported actions = %v", got)
	}
	for i, want := range wantActions {
		if got[i] != want {
			t.Fatalf("supported actions = %v, want %v", got, wantActions)
		}
	}

	// The browser boundary: the source's address never crosses the socket.
	raw, err := proto.Marshal(overview)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("AA:BB:CC:DD:EE:FF")) {
		t.Fatalf("overview leaks the Bluetooth address: %q", raw)
	}

	// A third-party provider keeps its application identity and is still
	// listed exactly as before.
	var app *webv1.MediaProviderView
	for _, provider := range overview.GetProviders() {
		if provider.GetAppId() == "org.example.player" {
			app = provider
		}
	}
	if app == nil || app.GetKind() != webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_APP {
		t.Fatalf("application provider = %v", overview.GetProviders())
	}
}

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

func containsAction(actions []string, want string) bool {
	for _, action := range actions {
		if action == want {
			return true
		}
	}
	return false
}

var errUnreadable = errors.New("player list unavailable")

func overviewProvider(overview *webv1.OverviewView, kind webv1.MediaProviderKind) *webv1.MediaProviderView {
	for _, provider := range overview.GetProviders() {
		if provider.GetKind() == kind {
			return provider
		}
	}
	return nil
}

func mediaPlayer(id string, state mediav1.PlaybackState, title string) *mediav1.PlayerStatus {
	return &mediav1.PlayerStatus{
		PlayerId: id, PlaybackState: state, Title: protoString(title),
		SupportedActions: []mediav1.MediaAction{
			mediav1.MediaAction_MEDIA_PLAY, mediav1.MediaAction_MEDIA_PAUSE,
			mediav1.MediaAction_MEDIA_SKIP_NEXT, mediav1.MediaAction_MEDIA_SKIP_PREVIOUS,
		},
	}
}

// waitOverview reads overview events until check accepts one. The read
// deadline turns a missing live update into a test failure instead of a hung
// suite.
func waitOverview(t *testing.T, conn *wsTestConn, check func(*webv1.OverviewView) bool) *webv1.OverviewView {
	t.Helper()
	if err := conn.conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.conn.SetReadDeadline(time.Time{}) }()
	for {
		frame := conn.read()
		if overview := frame.GetEvent().GetOverview(); overview != nil && check(overview) {
			return overview
		}
	}
}

// TestOverviewNowPlayingProjection pins the snapshot projection rules on one
// shared Web UI environment:
//   - resumable paused app players stay visible while stopped/unresumable ones
//     are omitted;
//   - visible providers order for display (playing app, paused app, Bluetooth,
//     buffering app);
//   - unreadable providers, command-memory-only Bluetooth direction, and an
//     unavailable run table yield no providers rather than error/ghost cards.
func TestOverviewNowPlayingProjection(t *testing.T) {
	env := newTestEnv(t)
	env.back.mu.Lock()
	env.back.runs = append(env.back.runs, &frameworkv1.AppRun{
		RunId: "run-3", AppId: "org.example.idle", Pid: 44, State: frameworkv1.AppRunState_APP_READY,
		Runtime: frameworkv1.ApplicationRuntime_RUNTIME_NATIVE,
	})
	env.back.mu.Unlock()
	conn, _, _ := connectSession(t, env)
	var nextReq uint64 = 80
	snapshot := func(t *testing.T) *webv1.OverviewView {
		t.Helper()
		id := nextReq
		nextReq++
		conn.send(&webv1.ClientFrame{RequestId: id, Body: &webv1.ClientFrame_SnapshotRequest{
			SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_OVERVIEW},
		}})
		return conn.waitSnapshot(t, id).GetOverview()
	}
	resetBackend := func() {
		env.back.mu.Lock()
		env.back.mediaErr = nil
		env.back.runsErr = nil
		env.back.btMedia = nil
		env.back.mu.Unlock()
		env.back.setMediaPlayers("org.example.player",
			mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_STOPPED, "Aurora"))
		env.back.setMediaPlayers("org.example.idle",
			mediaPlayer("q", mediav1.PlaybackState_PLAYBACK_STOPPED, "Stopped"))
	}

	t.Run("resumable-paused-players", func(t *testing.T) {
		resetBackend()
		unresumable := mediaPlayer("unresumable", mediav1.PlaybackState_PLAYBACK_PAUSED, "Cannot resume")
		unresumable.SupportedActions = []mediav1.MediaAction{mediav1.MediaAction_MEDIA_PAUSE}
		env.back.setMediaPlayers("org.example.player",
			mediaPlayer("paused", mediav1.PlaybackState_PLAYBACK_PAUSED, "Paused track"),
			mediaPlayer("playing", mediav1.PlaybackState_PLAYBACK_PLAYING, "Playing track"),
			mediaPlayer("buffering", mediav1.PlaybackState_PLAYBACK_BUFFERING, "Buffering track"),
			mediaPlayer("stopped", mediav1.PlaybackState_PLAYBACK_STOPPED, "Stopped track"),
			unresumable,
		)
		overview := snapshot(t)
		if len(overview.GetProviders()) != 1 || overview.GetProviders()[0].GetAppId() != "org.example.player" {
			t.Fatalf("providers = %v, want the one provider", overview.GetProviders())
		}
		got := map[string]string{}
		for _, player := range overview.GetProviders()[0].GetPlayers() {
			got[player.GetPlayerId()] = player.GetPlaybackState()
		}
		want := map[string]string{
			"paused": "PLAYBACK_PAUSED", "playing": "PLAYBACK_PLAYING", "buffering": "PLAYBACK_BUFFERING",
		}
		if len(got) != len(want) {
			t.Fatalf("rows = %v, want %v", got, want)
		}
		for id, state := range want {
			if got[id] != state {
				t.Fatalf("rows = %v, want %v", got, want)
			}
		}
		raw, err := proto.Marshal(overview)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("Stopped track")) || bytes.Contains(raw, []byte("Cannot resume")) {
			t.Fatalf("overview carries a stopped or unresumable player: %q", raw)
		}

		// Everything paused: the paused rows keep the provider on the card.
		env.back.setMediaPlayers("org.example.player",
			mediaPlayer("paused", mediav1.PlaybackState_PLAYBACK_PAUSED, "Paused track"),
			mediaPlayer("playing", mediav1.PlaybackState_PLAYBACK_PAUSED, "Playing track"),
		)
		overview = snapshot(t)
		if len(overview.GetProviders()) != 1 || len(overview.GetProviders()[0].GetPlayers()) != 2 {
			t.Fatalf("providers = %v, want both paused players kept", overview.GetProviders())
		}

		// Everything stopped: nothing to resume, nothing on the card.
		env.back.setMediaPlayers("org.example.player",
			mediaPlayer("paused", mediav1.PlaybackState_PLAYBACK_STOPPED, "Paused track"),
		)
		if overview = snapshot(t); len(overview.GetProviders()) != 0 {
			t.Fatalf("providers = %v, want none after the player stopped", overview.GetProviders())
		}
	})

	t.Run("display-order", func(t *testing.T) {
		resetBackend()
		check := func(want ...string) {
			t.Helper()
			var got []string
			for _, provider := range snapshot(t).GetProviders() {
				name := provider.GetAppId()
				if name == "" {
					name = "bluetooth"
				}
				got = append(got, name)
			}
			if len(got) != len(want) {
				t.Fatalf("provider order = %v, want %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("provider order = %v, want %v", got, want)
				}
			}
		}

		// Paused app player before playing Bluetooth source.
		env.back.setMediaPlayers("org.example.player",
			mediaPlayer("p", mediav1.PlaybackState_PLAYBACK_PAUSED, "Paused"))
		env.back.setBluetoothMedia(connectedBluetoothSource())
		check("org.example.player", "bluetooth")

		// Playing app player beats paused app regardless of app id order.
		env.back.setMediaPlayers("org.example.idle",
			mediaPlayer("q", mediav1.PlaybackState_PLAYBACK_PLAYING, "Playing"))
		env.back.setBluetoothMedia(pausedBluetoothSource())
		check("org.example.idle", "org.example.player", "bluetooth")

		// Buffering app player comes after Bluetooth.
		env.back.setMediaPlayers("org.example.player",
			mediaPlayer("p", mediav1.PlaybackState_PLAYBACK_BUFFERING, "Buffering"))
		env.back.setMediaPlayers("org.example.idle",
			mediaPlayer("q", mediav1.PlaybackState_PLAYBACK_STOPPED, "Stopped"))
		check("bluetooth", "org.example.player")
	})

	t.Run("omits-unavailable-or-non-playing", func(t *testing.T) {
		cases := []struct {
			name  string
			setup func()
			runs  bool
		}{
			{
				name: "unreadable-media-provider",
				setup: func() {
					env.back.mu.Lock()
					env.back.mediaErr = map[string]error{"org.example.player": errUnreadable}
					env.back.mu.Unlock()
				},
				runs: true,
			},
			{
				name: "bluetooth-command-inference-only",
				setup: func() {
					env.back.setBluetoothMedia(&frameworkv1.BluetoothMediaState{
						Present: true, Playing: false, DeviceName: "Phone", Title: "Scarlet Fire",
						DirectionKnown: true, DirectionPlaying: true, ObservedPlaying: false,
						Revision: 9,
					})
				},
				runs: true,
			},
			{
				name: "unknown-runs",
				setup: func() {
					env.back.mu.Lock()
					env.back.runsErr = status.Error(codes.Unavailable, "run table unavailable")
					env.back.mu.Unlock()
				},
				runs: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetBackend()
				tc.setup()
				overview := snapshot(t)
				if len(overview.GetProviders()) != 0 {
					t.Fatalf("providers = %v, want none", overview.GetProviders())
				}
				if !tc.runs && len(overview.GetRuns()) != 0 {
					t.Fatalf("runs = %v, want none", overview.GetRuns())
				}
			})
		}
	})
}

// TestOverviewNowPlayingFollowsProviderPlayback covers the dev-media flow and
// the radio/AirPlay lifecycle: a READY provider with no playing player is
// absent, starts playing outside the browser, stays as paused when it pauses,
// stays through buffering when it resumes, and disappears when it stops. The
// WatchPlayers feed is the only trigger; no polling rebuilds the page.
func TestOverviewNowPlayingFollowsProviderPlayback(t *testing.T) {
	env := newTestEnv(t)
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_STOPPED, "Aurora"))
	conn, _, _ := connectSession(t, env)
	conn.send(&webv1.ClientFrame{RequestId: 85, Body: &webv1.ClientFrame_Subscribe{Subscribe: &webv1.Subscribe{
		Topic: webv1.Topic_TOPIC_OVERVIEW,
	}}})
	initial := conn.waitSnapshot(t, 85).GetOverview()
	if len(initial.GetProviders()) != 0 {
		t.Fatalf("initial providers = %v, want none while the fixture is stopped", initial.GetProviders())
	}

	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_PLAYING, "Aurora"))
	playing := waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		provider := overviewProvider(overview, webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_APP)
		return provider != nil && len(provider.GetPlayers()) == 1 &&
			provider.GetPlayers()[0].GetPlaybackState() == "PLAYBACK_PLAYING"
	})
	if title := playing.GetProviders()[0].GetPlayers()[0].GetTitle(); title != "Aurora" {
		t.Fatalf("live player title = %q, want Aurora", title)
	}

	// Paused: the row stays, as paused, with its title.
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_PAUSED, "Aurora"))
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		provider := overviewProvider(overview, webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_APP)
		return provider != nil && len(provider.GetPlayers()) == 1 &&
			provider.GetPlayers()[0].GetPlaybackState() == "PLAYBACK_PAUSED" &&
			provider.GetPlayers()[0].GetTitle() == "Aurora"
	})

	// Play resumes through buffering without the row disappearing.
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_BUFFERING, "Aurora"))
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		provider := overviewProvider(overview, webv1.MediaProviderKind_MEDIA_PROVIDER_KIND_APP)
		return provider != nil && len(provider.GetPlayers()) == 1 &&
			provider.GetPlayers()[0].GetPlaybackState() == "PLAYBACK_BUFFERING"
	})

	// Stopped: the row goes away.
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_STOPPED, "Aurora"))
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		return len(overview.GetProviders()) == 0
	})
}

// TestOverviewKeepsPausedBluetoothRowAndResumesIt covers the Bluetooth Now
// Playing lifecycle over the WebSocket boundary: an idle connected phone shows
// no row, starting playback publishes a playing row, Pause routes to
// BluetoothMediaService and keeps the paused row with its track and PLAY
// action, Play stays paused until the phone actually reports playback, and
// stopping or disconnecting removes the row.
func TestOverviewKeepsPausedBluetoothRowAndResumesIt(t *testing.T) {
	env := newTestEnv(t)
	env.back.setMediaPlayers("org.example.player",
		mediaPlayer("local.player", mediav1.PlaybackState_PLAYBACK_STOPPED, "Aurora"))
	idle := connectedBluetoothSource()
	idle.Playing, idle.DirectionPlaying, idle.ObservedPlaying, idle.ObservedPaused = false, false, false, false
	env.back.setBluetoothMedia(idle)

	conn, _, _ := connectSession(t, env)
	conn.send(&webv1.ClientFrame{RequestId: 90, Body: &webv1.ClientFrame_Subscribe{Subscribe: &webv1.Subscribe{
		Topic: webv1.Topic_TOPIC_OVERVIEW,
	}}})
	if providers := conn.waitSnapshot(t, 90).GetOverview().GetProviders(); len(providers) != 0 {
		t.Fatalf("initial providers = %v, want none for an idle connected phone", providers)
	}

	// Phone starts playing without a browser command.
	env.back.setBluetoothMedia(connectedBluetoothSource())
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		row := bluetoothRowOf(overview)
		return row != nil && row.GetPlaybackState() == "PLAYBACK_PLAYING"
	})

	// Browser Pause reaches BluetoothMediaService and keeps the paused row.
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

	// Browser Play sends BLUETOOTH_MEDIA_PLAY; row stays paused until observed.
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
	conn.send(&webv1.ClientFrame{RequestId: 93, Body: &webv1.ClientFrame_SnapshotRequest{
		SnapshotRequest: &webv1.SnapshotRequest{Topic: webv1.Topic_TOPIC_OVERVIEW},
	}})
	if row := bluetoothRowOf(conn.waitSnapshot(t, 93).GetOverview()); row == nil || row.GetPlaybackState() != "PLAYBACK_PAUSED" {
		t.Fatalf("row after an unobserved Play = %v, want still paused", row)
	}

	// Phone resumes; framework observes it.
	env.back.setBluetoothMedia(connectedBluetoothSource())
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		row := bluetoothRowOf(overview)
		return row != nil && row.GetPlaybackState() == "PLAYBACK_PLAYING"
	})

	// Stopped while still connected removes the row.
	stopped := connectedBluetoothSource()
	stopped.ObservedPlaying, stopped.ObservedPaused, stopped.Playing, stopped.DirectionPlaying = false, false, false, false
	env.back.setBluetoothMedia(stopped)
	waitOverview(t, conn, func(overview *webv1.OverviewView) bool {
		return len(overview.GetProviders()) == 0
	})

	// Paused again, then phone disconnects: no row, no error card.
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
