package assistant

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"capsulad/apps/opencapsula/internal/protocol"
)

type mediaFake struct {
	method  string
	target  string
	replies map[string]string
}

func (f *mediaFake) CallJSON(_ context.Context, target, _, method string, _ any, response any, _ time.Duration) error {
	f.method, f.target = method, target
	return json.Unmarshal([]byte(f.replies[target+"/"+method]), response)
}

func TestMediaSelectsPlayingOverPausedAndRoutesToggle(t *testing.T) {
	f := &mediaFake{replies: map[string]string{
		"/ListInterfaces": `{"interfaces":[{"appId":"a","grpcService":"capsulad.contracts.media.v1.MediaPlayerService","available":true},{"appId":"b","grpcService":"capsulad.contracts.media.v1.MediaPlayerService","available":true}]}`,
		"a/ListPlayers":   `{"players":[{"playerId":"p1","playbackState":"PLAYBACK_PAUSED"}]}`,
		"b/ListPlayers":   `{"players":[{"playerId":"p2","playbackState":"PLAYBACK_BUFFERING","title":"Song","mediaName":"Track","sourceName":"Station"}]}`,
		"b/Pause":         `{"accepted":true}`,
	}}
	p, err := selectMediaPlayer(context.Background(), f)
	if err != nil || p == nil || p.appID != "b" {
		t.Fatalf("player=%+v error=%v", p, err)
	}
	data, err := p.command(context.Background(), f, "toggle")
	if err != nil || f.target != "b" || f.method != "Pause" || data["playing"] != true || data["media_name"] != "Track" || data["source_name"] != "Station" {
		t.Fatalf("result=%v target=%s method=%s error=%v", data, f.target, f.method, err)
	}
}

func TestMediaRejectsUnsupportedAndRefusedCommands(t *testing.T) {
	f := &mediaFake{replies: map[string]string{"a/Play": `{"accepted":false,"detail":"unavailable"}`}}
	p := &selectedPlayer{appID: "a", mediaPlayer: mediaPlayer{PlayerID: "p"}}
	if _, err := p.command(context.Background(), f, "unsupported"); err == nil {
		t.Fatal("unsupported command accepted")
	}
	if _, err := p.command(context.Background(), f, "play"); err == nil {
		t.Fatal("refusal accepted")
	}
}

func TestMediaProviderSnapshotAndNotifications(t *testing.T) {
	a := &Assistant{}
	s := &session{a: a}
	a.alarmSession = s
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cur := &serverPlayback{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), title: "Song", duration: 5 * time.Second, buffering: true}
	s.media.current = cur
	s.media.notify = a.notifyMedia
	state := a.mediaWatchState()
	updates := make(chan struct{}, 1)
	state.watchers = map[chan struct{}]struct{}{updates: {}}
	player := a.mediaSnapshot()[0].(map[string]any)
	if player["playbackState"] != "PLAYBACK_BUFFERING" || player["durationMs"] != "5000" {
		t.Fatalf("initial status: %v", player)
	}
	if _, ok, err := s.media.control("pause"); !ok || err != nil {
		t.Fatalf("pause: %v %v", ok, err)
	}
	select {
	case <-updates:
	case <-time.After(time.Second):
		t.Fatal("pause did not notify watchers")
	}
	player = a.mediaSnapshot()[0].(map[string]any)
	if player["playbackState"] != "PLAYBACK_PAUSED" {
		t.Fatalf("paused status: %v", player)
	}
	if _, ok, err := s.media.control("stop"); !ok || err != nil {
		t.Fatalf("stop: %v %v", ok, err)
	}
	if len(a.mediaSnapshot()) != 0 {
		t.Fatal("stopped player remained visible")
	}
}

func TestServerPlayerStopRetainsPlaybackUntilFinished(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cur := &serverPlayback{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
	p := &serverPlayer{current: cur}
	p.wg.Add(1)
	if _, ok, err := p.control("pause"); !ok || err != nil {
		t.Fatalf("pause: %v %v", ok, err)
	}
	if data, ok := p.status(); !ok || data["playing"] != false {
		t.Fatalf("status: %v %v", data, ok)
	}
	if _, ok, err := p.control("stop"); !ok || err != nil {
		t.Fatalf("stop: %v %v", ok, err)
	}
	if ctx.Err() == nil || p.current != cur {
		t.Fatal("stop must cancel but retain the stream until cleanup")
	}
	if _, ok := p.status(); ok {
		t.Fatal("canceled playback reported active")
	}
	p.finish(cur)
	p.stop()
}

func TestServerMediaRejectsMissingSelectionsAndStoppedSession(t *testing.T) {
	s := &session{ctx: context.Background()}
	for _, action := range []string{"media.play_url", "media.play_search"} {
		if _, err := s.executeCommand(context.Background(), nil, &protocol.Command{Action: action}, 0); err == nil {
			t.Fatalf("%s accepted missing argument", action)
		}
	}
	s.media.stop()
	if _, err := s.startServerMedia(context.Background(), "q", "song"); err == nil {
		t.Fatal("stopped session accepted playback")
	}
}

func TestServerMediaReplacementHonorsCommandCancellation(t *testing.T) {
	s := &session{ctx: context.Background(), a: &Assistant{}}
	previousCtx, previousCancel := context.WithCancel(context.Background())
	previous := &serverPlayback{ctx: previousCtx, cancel: previousCancel, done: make(chan struct{})}
	s.media.current = previous
	s.media.wg.Add(1)
	commandCtx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := s.startServerMedia(commandCtx, "q", "song"); result <- err }()
	<-previousCtx.Done()
	cancel()
	select {
	case err := <-result:
		if err != context.Canceled {
			t.Fatalf("got %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled replacement waited for previous playback")
	}
	s.media.finish(previous)
	s.media.stop()
}

func TestServerMediaReplacementCanceledDuringShutdown(t *testing.T) {
	s := &session{ctx: context.Background(), a: &Assistant{}}
	ctx, cancel := context.WithCancel(context.Background())
	previous := &serverPlayback{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	s.media.current = previous
	s.media.wg.Add(1)
	result := make(chan error, 1)
	go func() {
		_, err := s.startServerMedia(context.Background(), "invalid", "value")
		result <- err
	}()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("replacement did not cancel previous playback")
	}
	stopped := make(chan struct{})
	go func() { s.media.stop(); close(stopped) }()
	for {
		s.media.mu.Lock()
		stopping := s.media.stopping
		s.media.mu.Unlock()
		if stopping {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.media.finish(previous)
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("canceled replacement succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("replacement did not complete")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown leaked a startup")
	}
}
