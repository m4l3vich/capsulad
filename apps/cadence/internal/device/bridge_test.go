package device

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/apps/cadence/internal/settings"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/media"
)

type fakeCaller struct{}

func (fakeCaller) CallJSON(_ context.Context, app, service, method string, _ any, out any, _ time.Duration) error {
	var raw string
	if method == "ListInterfaces" {
		raw = `{"interfaces":[{"appId":"b","grpcService":"capsulad.contracts.media.v1.MediaPlayerService","available":true},{"appId":"a","grpcService":"capsulad.contracts.media.v1.MediaPlayerService","available":true}]}`
	} else if app == "a" {
		raw = `{"players":[{"playerId":"paused","playbackState":"PLAYBACK_PAUSED"}]}`
	} else {
		raw = `{"players":[{"playerId":"playing","playbackState":"PLAYBACK_BUFFERING"}]}`
	}
	return json.Unmarshal([]byte(raw), out)
}
func TestBridgeSchemasAndSelection(t *testing.T) {
	for _, s := range audioDeltas(capsulad.AudioState{MasterVolume: .42, MicrophoneMuted: true, WakewordEnabled: true}) {
		var m map[string]any
		if json.Unmarshal([]byte(s.Json), &m) != nil {
			t.Fatal(s.Json)
		}
		if s.Capability == "audio.output" && m["level"] != float64(42) {
			t.Fatal(m)
		}
		if s.Capability == "audio.input" && (m["muted"] != true || m["wake"] != true) {
			t.Fatal(m)
		}
	}
	p, err := selectMedia(context.Background(), fakeCaller{})
	if err != nil || p == nil || p.PlayerID != "playing" {
		t.Fatalf("selection %v %v", p, err)
	}
	state := mediaSession(p)
	if state.State != cadencev2.PlaybackState_PLAYBACK_STATE_BUFFERING || state.SessionId != "b:playing" {
		t.Fatal(state)
	}
	for _, tc := range []struct {
		raw   string
		valid bool
	}{{`{}`, true}, {`{"unknown":1}`, false}, {`{} {}`, false}, {`null`, true}} {
		var v struct{}
		if got := decode(tc.raw, &v); got != tc.valid {
			t.Fatalf("decode %s: %v", tc.raw, got)
		}
	}
}
func TestFollowUpCannotCreateAlarmOrLeveledReminder(t *testing.T) {
	b := &Bridge{}
	for _, tc := range []struct{ name, json string }{
		{"set_alarm", `{"sessionId":"s"}`},
		{"set_reminder", `{"sessionId":"s","level":20}`},
	} {
		cmd := &cadencev2.CapabilityCommand{Capability: "alarms", Name: tc.name, Json: tc.json}
		if r := b.Handle(context.Background(), cmd, "s", "a", "c", true); r.Code != "follow_up" {
			t.Fatalf("%s: %s", tc.name, r.Code)
		}
	}
}

type audioFixture struct{}

func wavFixture(ms int) []byte {
	samples := 16000 * ms / 1000
	dataLen := samples * 2
	buf := make([]byte, 0, 44+dataLen)
	buf = append(buf, "RIFF"...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(36+dataLen))
	buf = append(buf, "WAVEfmt "...)
	buf = binary.LittleEndian.AppendUint32(buf, 16)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint16(buf, 1)
	buf = binary.LittleEndian.AppendUint32(buf, 16000)
	buf = binary.LittleEndian.AppendUint32(buf, 32000)
	buf = binary.LittleEndian.AppendUint16(buf, 2)
	buf = binary.LittleEndian.AppendUint16(buf, 16)
	buf = append(buf, "data"...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(dataLen))
	for i := 0; i < samples; i++ {
		buf = binary.LittleEndian.AppendUint16(buf, 0x1234)
	}
	return buf
}

func (audioFixture) Do(ctx context.Context, req media.HTTPRequest, _ time.Duration) (*media.HTTPResponse, error) {
	content := "audio/l16;rate=16000;channels=1"
	var body []byte
	switch req.URL {
	case "https://radio.example/live":
		body = bytes.Repeat([]byte{0x12, 0x34}, 160000)
	case "https://radio.example/finite.wav":
		content = "audio/wav"
		body = wavFixture(6000)
	case "https://radio.example/chime.wav":
		content = "audio/wav"
		body = wavFixture(60)
	case "https://radio.example/broken.wav":
		content = "audio/wav"
		broken := wavFixture(1000)
		binary.LittleEndian.PutUint32(broken[24:28], 192000)
		binary.LittleEndian.PutUint32(broken[28:32], 192000*2)
		body = broken[:44+8192]
	case "https://radio.example/page":
		content = "text/html"
		body = []byte("<html>not an audio stream</html>")
	case "https://radio.example/mp4":
		body = []byte("\x00\x00\x00\x18ftypisom")
	case "https://radio.example/webm":
		body = []byte("\x1a\x45\xdf\xa3not-audio")
	case "https://radio.example/locked":
		body = []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"secret\"\n#EXTINF:1,\nx.ts\n")
		content = "application/vnd.apple.mpegurl"
	case "https://radio.example/wait":
		<-ctx.Done()
		return nil, ctx.Err()
	default:
		return &media.HTTPResponse{StatusCode: 404}, nil
	}
	return &media.HTTPResponse{StatusCode: 200, Header: map[string]string{"content-type": content}, Body: body}, nil
}

type capturedAudio struct {
	bytes.Buffer
	mu   sync.Mutex
	done chan string
}

func (a *capturedAudio) Write(buf []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, err := a.Buffer.Write(buf)
	return err
}
func (a *capturedAudio) Len() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Buffer.Len()
}
func (a *capturedAudio) Bytes() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Buffer.Bytes()
}
func (a *capturedAudio) Abort() error { a.done <- "abort"; return nil }
func (a *capturedAudio) Close() error { a.done <- "drain"; return nil }

func awaitMedia(t *testing.T, reply <-chan *cadencev2.CommandResult, want string) {
	t.Helper()
	select {
	case r := <-reply:
		if r.Code != want || r.RequestId != "id" {
			t.Fatalf("want %q, got %v", want, r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no command result")
	}
}

func mediaRequest(name, raw string) *cadencev2.CapabilityCommand {
	cap := "media.player"
	if name == "play" {
		cap = "media.url"
	}
	return &cadencev2.CapabilityCommand{Capability: cap, Name: name, Json: raw, RequestId: "id"}
}

func TestURLPlayback(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	b := &Bridge{}
	defer b.CloseMedia()
	streams := make(chan *capturedAudio, 4)
	b.urls.fetch = func() *media.Fetch { return &media.Fetch{Transport: audioFixture{}} }
	b.urls.open = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		streams <- out
		return out, nil
	}
	run := func(name, raw, want string) {
		t.Helper()
		awaitMedia(t, b.DispatchMedia(ctx, mediaRequest(name, raw)), want)
	}
	live := `{"url":"https://radio.example/live","mode":"session","metadata":{"title":"Field recording","artist":"Test"}}`
	run("play", live, "")
	first := <-streams
	run("pause", `{}`, "")
	for _, raw := range []string{
		`{"url":"file:///etc/hosts"}`, `{"url":"https://user:pass@radio.example/live"}`,
		`{"url":"https://radio.example/page"}`, `{"url":"https://radio.example/webm"}`,
		`{"url":"https://radio.example/mp4"}`, `{"url":"https://radio.example/locked"}`,
		`{"url":"https://radio.example/live","startMs":5}`,
	} {
		run("play", raw, "unsupported")
	}
	run("play", `{"url":"https://radio.example/live","mode":"bogus"}`, "invalid")
	run("play", `{"url":"https://radio.example/missing"}`, "failed")
	run("play", `{"url":"https://radio.example/live","extra":true}`, "invalid")
	run("seek", `{"positionMs":2}`, "unsupported")
	p, _ := b.currentMedia(ctx)
	state := mediaSession(p)
	if state.Source != cadencev2.MediaSource_MEDIA_SOURCE_URL || state.State != cadencev2.PlaybackState_PLAYBACK_STATE_PAUSED || state.Metadata.Title != "Field recording" || len(streams) != 0 {
		t.Fatalf("rejected media disturbed playback: %v", state)
	}
	run("resume", `{}`, "")
	if b.urlStatus().PlaybackState != "PLAYBACK_PLAYING" {
		t.Fatal("not resumed")
	}
	run("play", live, "")
	second := <-streams
	stopped := func(out *capturedAudio) {
		t.Helper()
		select {
		case how := <-out.done:
			if how != "abort" || !bytes.HasPrefix(out.Bytes(), []byte{0x34, 0x12}) {
				t.Fatalf("terminal=%s bytes=%d", how, out.Len())
			}
		case <-time.After(time.Second):
			t.Fatal("playback was not aborted")
		}
	}
	stopped(first)
	run("stop", `{}`, "")
	stopped(second)
	b.urls.workers.Wait()
	pending := b.DispatchMedia(ctx, mediaRequest("play", `{"url":"https://radio.example/wait"}`))
	if b.urlStatus().PlaybackState != "PLAYBACK_BUFFERING" {
		t.Fatal("missing buffering feedback")
	}
	run("play", live, "busy")
	run("stop", `{}`, "")
	awaitMedia(t, pending, "cancelled")
	run("play", live, "")
	disconnect()
	stopped(<-streams)
	b.CloseMedia()
	if b.urlStatus() != nil {
		t.Fatal("stale player after disconnect")
	}
}

func TestURLOriginAndDrain(t *testing.T) {
	cfg := settings.Config{BaseURL: "https://speaker.example:8443/base", CAPEM: []byte("trusted")}
	for raw, public := range map[string]bool{"https://speaker.example:8443/audio": false, "http://speaker.example:8443/audio": true, "https://speaker.example:8444/audio": true, "https://speaker.example.evil:8443/audio": true} {
		u, _ := url.Parse(raw)
		var opts capsulad.TCPOptions
		if err := mediaPolicy(cfg)(u, &opts); err != nil || opts.PublicOnly != public || (len(opts.CAPEM) > 0) == public {
			t.Fatalf("unexpected media policy for %s: %+v %v", raw, opts, err)
		}
	}
	if os.Getenv("CAPSULAD_LIBRARY") == "" {
		t.Skip("set CAPSULAD_LIBRARY for native loopback media")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("sent device token")
		}
		w.Header().Set("Content-Type", "audio/l16;rate=16000;channels=1")
		_, _ = w.Write(bytes.Repeat([]byte{0x12, 0x34}, 320))
	}))
	defer server.Close()
	b := &Bridge{}
	defer b.CloseMedia()
	b.ConfigureMedia(func() settings.Config { return settings.Config{BaseURL: server.URL, Token: "private"} })
	out := &capturedAudio{done: make(chan string, 1)}
	b.urls.open = func(context.Context) (urlOutput, error) { return out, nil }
	awaitMedia(t, b.DispatchMedia(context.Background(), mediaRequest("play", `{"url":"`+server.URL+`/audio"}`)), "")
	select {
	case how := <-out.done:
		if how != "drain" || out.Len() != 640 {
			t.Fatalf("end=%s bytes=%d", how, out.Len())
		}
	case <-time.After(time.Second):
		t.Fatal("did not drain")
	}
}

func TestURLSeekFiniteAndRefusals(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	b := &Bridge{}
	defer b.CloseMedia()
	streams := make(chan *capturedAudio, 8)
	b.urls.fetch = func() *media.Fetch { return &media.Fetch{Transport: audioFixture{}} }
	b.urls.open = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		streams <- out
		return out, nil
	}
	run := func(name, raw, want string) {
		t.Helper()
		awaitMedia(t, b.DispatchMedia(ctx, mediaRequest(name, raw)), want)
	}
	run("play", `{"url":"https://radio.example/finite.wav","startMs":4000}`, "")
	first := <-streams
	st := b.urlStatus()
	if st == nil || st.DurationMS != 6000 || st.PositionMS < 4000 || st.PositionMS >= 6000 {
		t.Fatalf("finite status = %+v", st)
	}
	hasSeek := false
	for _, a := range st.SupportedActions {
		if a == "MEDIA_SEEK" {
			hasSeek = true
		}
	}
	if !hasSeek {
		t.Fatalf("finite media lacks MEDIA_SEEK: %v", st.SupportedActions)
	}
	time.Sleep(40 * time.Millisecond)
	run("seek", `{"positionMs":2000}`, "")
	select {
	case how := <-first.done:
		if how != "abort" {
			t.Fatalf("seek terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("seek did not abort old output")
	}
	var second *capturedAudio
	select {
	case second = <-streams:
	case <-time.After(time.Second):
		t.Fatal("seek did not open a new output")
	}
	deadline := time.Now().Add(time.Second)
	for {
		st = b.urlStatus()
		if st != nil && st.PositionMS >= 2000 && st.PositionMS < 4000 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("position after seek = %+v", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
	run("seek", `{"positionMs":6000}`, "unsupported")
	run("seek", `{"positionMs":18446744073709551615}`, "unsupported")
	run("seek", `{"positionMs":-1}`, "invalid")
	select {
	case how := <-second.done:
		t.Fatalf("rejected seek disturbed playback: %s", how)
	default:
	}
	run("pause", `{}`, "")
	run("seek", `{"positionMs":3000}`, "")
	select {
	case how := <-second.done:
		if how != "abort" {
			t.Fatalf("paused seek terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("paused seek did not abort old output")
	}
	if st = b.urlStatus(); st == nil || st.PlaybackState != "PLAYBACK_PAUSED" || st.PositionMS != 3000 {
		t.Fatalf("paused seek status = %+v", st)
	}
	run("resume", `{}`, "")
	var third *capturedAudio
	select {
	case third = <-streams:
	case <-time.After(time.Second):
		t.Fatal("resume after seek did not open output")
	}
	run("stop", `{}`, "")
	select {
	case how := <-third.done:
		if how != "abort" {
			t.Fatalf("stop terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("stop did not abort")
	}
	for _, raw := range []string{
		`{"url":"https://radio.example/live","startMs":5}`,
		`{"url":"https://radio.example/finite.wav","startMs":6000}`,
		`{"url":"https://radio.example/finite.wav","startMs":18446744073709551615}`,
		`{"url":"https://radio.example/live","startMs":5,"mode":"overlay"}`,
	} {
		run("play", raw, "unsupported")
	}
	run("play", `{"url":"https://radio.example/live"}`, "")
	liveOut := <-streams
	run("seek", `{"positionMs":2}`, "unsupported")
	select {
	case how := <-liveOut.done:
		t.Fatalf("live seek disturbed playback: %s", how)
	default:
	}
	run("stop", `{}`, "")
	<-liveOut.done
}

func TestURLOverlayMode(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	b := &Bridge{}
	defer b.CloseMedia()
	sessions := make(chan *capturedAudio, 8)
	overlays := make(chan *capturedAudio, 8)
	b.urls.fetch = func() *media.Fetch { return &media.Fetch{Transport: audioFixture{}} }
	b.urls.open = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		sessions <- out
		return out, nil
	}
	b.urls.openOverlay = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		overlays <- out
		return out, nil
	}
	run := func(name, raw, want string) {
		t.Helper()
		awaitMedia(t, b.DispatchMedia(ctx, mediaRequest(name, raw)), want)
	}
	run("play", `{"url":"https://radio.example/chime.wav","startMs":20,"mode":"overlay"}`, "")
	firstOverlay := <-overlays
	select {
	case how := <-firstOverlay.done:
		if how != "drain" || firstOverlay.Len() == 0 {
			t.Fatalf("overlay-only end = %s bytes=%d", how, firstOverlay.Len())
		}
	case <-time.After(time.Second):
		t.Fatal("overlay-only playback did not drain")
	}
	if b.urlStatus() != nil {
		t.Fatal("overlay-only playback published a session")
	}
	run("play", `{"url":"https://radio.example/finite.wav","startMs":5000,"mode":"session","metadata":{"title":"Track"}}`, "")
	sessionOut := <-sessions
	if st := b.urlStatus(); st == nil || st.Title != "Track" || st.PositionMS < 5000 {
		t.Fatalf("session status = %+v", st)
	}
	run("play", `{"url":"https://radio.example/live","mode":"overlay"}`, "")
	overlayOut := <-overlays
	if st := b.urlStatus(); st == nil || st.Title != "Track" || st.PositionMS < 5000 {
		t.Fatalf("overlay disturbed session: %+v", st)
	}
	if len(sessions) != 0 {
		t.Fatal("overlay replaced or opened a session output")
	}
	run("play", `{"url":"https://radio.example/chime.wav","mode":"overlay"}`, "")
	select {
	case how := <-overlayOut.done:
		if how != "abort" {
			t.Fatalf("replaced overlay terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("new overlay did not cut the old one")
	}
	chimeOut := <-overlays
	select {
	case how := <-chimeOut.done:
		if how != "drain" || chimeOut.Len() == 0 {
			t.Fatalf("overlay end = %s bytes=%d", how, chimeOut.Len())
		}
	case <-time.After(time.Second):
		t.Fatal("overlay did not drain")
	}
	if b.urlStatus() == nil || b.urlStatus().Title != "Track" {
		t.Fatal("overlay end disturbed session")
	}
	run("stop", `{}`, "")
	select {
	case how := <-sessionOut.done:
		if how != "abort" {
			t.Fatalf("session stop = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("session did not stop")
	}
	if b.urlStatus() != nil {
		t.Fatal("overlay left a media player")
	}
	// A pending overlay replaced before its first write reports replaced.
	pending := b.DispatchMedia(ctx, mediaRequest("play", `{"url":"https://radio.example/wait","mode":"overlay"}`))
	run("play", `{"url":"https://radio.example/chime.wav","mode":"overlay"}`, "")
	awaitMedia(t, pending, "replaced")
	select {
	case out := <-overlays:
		<-out.done
	case <-time.After(time.Second):
		t.Fatal("replacement overlay did not start")
	}
	if b.urlStatus() != nil {
		t.Fatal("overlay-only playback published a session")
	}
	run("play", `{"url":"https://radio.example/broken.wav","mode":"overlay"}`, "")
	brokenOut := <-overlays
	select {
	case how := <-brokenOut.done:
		if how != "abort" {
			t.Fatalf("failed overlay terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("failed overlay did not abort")
	}
	if b.urlStatus() != nil {
		t.Fatal("failed overlay published a session")
	}
	disconnect()
}

func TestURLDefaultPlayKeepsProbeMetadata(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	b := &Bridge{}
	defer b.CloseMedia()
	streams := make(chan *capturedAudio, 4)
	b.urls.fetch = func() *media.Fetch { return &media.Fetch{Transport: audioFixture{}} }
	b.urls.open = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		streams <- out
		return out, nil
	}
	run := func(name, raw, want string) {
		t.Helper()
		awaitMedia(t, b.DispatchMedia(ctx, mediaRequest(name, raw)), want)
	}
	run("play", `{"url":"https://radio.example/finite.wav"}`, "")
	out := <-streams
	st := b.urlStatus()
	if st == nil || st.DurationMS != 6000 || st.PlaybackState != "PLAYBACK_PLAYING" {
		t.Fatalf("default finite status = %+v", st)
	}
	found := false
	for _, action := range st.SupportedActions {
		if action == "MEDIA_SEEK" {
			found = true
		}
	}
	if !found {
		t.Fatalf("default finite media lacks MEDIA_SEEK: %v", st.SupportedActions)
	}
	run("seek", `{"positionMs":2000}`, "")
	select {
	case how := <-out.done:
		if how != "abort" {
			t.Fatalf("seek terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("seek did not restart default playback")
	}
	var second *capturedAudio
	select {
	case second = <-streams:
	case <-time.After(time.Second):
		t.Fatal("seek did not open a new output")
	}
	run("stop", `{}`, "")
	select {
	case <-second.done:
	case <-time.After(time.Second):
		t.Fatal("stop did not abort restarted output")
	}
}

func TestURLProbeSeekOverLoopback(t *testing.T) {
	if os.Getenv("CAPSULAD_LIBRARY") == "" {
		t.Skip("set CAPSULAD_LIBRARY for native loopback media")
	}
	fixture := wavFixture(1000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("sent device token")
		}
		switch r.URL.Path {
		case "/finite.wav":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(fixture)
		case "/live":
			w.Header().Set("Content-Type", "audio/l16;rate=16000;channels=1")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			_, _ = w.Write(bytes.Repeat([]byte{0x12, 0x34}, 100000))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	b := &Bridge{}
	defer b.CloseMedia()
	b.ConfigureMedia(func() settings.Config { return settings.Config{BaseURL: server.URL, Token: "private"} })
	streams := make(chan *capturedAudio, 8)
	b.urls.open = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		streams <- out
		return out, nil
	}
	run := func(name, raw, want string) {
		t.Helper()
		awaitMedia(t, b.DispatchMedia(context.Background(), mediaRequest(name, raw)), want)
	}
	run("play", `{"url":"`+server.URL+`/finite.wav","startMs":500}`, "")
	first := <-streams
	st := b.urlStatus()
	if st == nil || st.DurationMS != 1000 || st.PositionMS < 500 {
		t.Fatalf("loopback finite status = %+v", st)
	}
	run("seek", `{"positionMs":250}`, "")
	select {
	case how := <-first.done:
		if how != "abort" {
			t.Fatalf("loopback seek terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("loopback seek did not abort")
	}
	second := <-streams
	run("stop", `{}`, "")
	<-second.done
	run("play", `{"url":"`+server.URL+`/live","startMs":5}`, "unsupported")
	run("play", `{"url":"`+server.URL+`/live"}`, "")
	live := <-streams
	run("seek", `{"positionMs":2}`, "unsupported")
	run("stop", `{}`, "")
	<-live.done
}

func TestURLSeekRestartsStalledRead(t *testing.T) {
	if os.Getenv("CAPSULAD_LIBRARY") == "" {
		t.Skip("set CAPSULAD_LIBRARY for native loopback media")
	}
	fixture := wavFixture(1000)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("sent device token")
		}
		w.Header().Set("Content-Type", "audio/wav")
		switch requests.Add(1) {
		case 1:
			_, _ = w.Write(fixture)
			return
		case 2:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(fixture[:44+8192])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write(fixture)
	}))
	defer server.Close()
	b := &Bridge{}
	defer b.CloseMedia()
	b.ConfigureMedia(func() settings.Config { return settings.Config{BaseURL: server.URL, Token: "private"} })
	streams := make(chan *capturedAudio, 8)
	b.urls.open = func(context.Context) (urlOutput, error) {
		out := &capturedAudio{done: make(chan string, 1)}
		streams <- out
		return out, nil
	}
	awaitMedia(t, b.DispatchMedia(context.Background(), mediaRequest("play", `{"url":"`+server.URL+`/slow.wav"}`)), "")
	first := <-streams
	deadline := time.Now().Add(2 * time.Second)
	for first.Len() < 8000 {
		if time.Now().After(deadline) {
			t.Fatalf("stalled stream wrote %d bytes", first.Len())
		}
		time.Sleep(5 * time.Millisecond)
	}
	awaitMedia(t, b.DispatchMedia(context.Background(), mediaRequest("seek", `{"positionMs":800}`)), "")
	select {
	case how := <-first.done:
		if how != "abort" {
			t.Fatalf("stalled seek terminal = %s", how)
		}
	case <-time.After(time.Second):
		t.Fatal("stalled seek did not abort old output")
	}
	var second *capturedAudio
	select {
	case second = <-streams:
	case <-time.After(time.Second):
		t.Fatal("stalled read error did not restart playback")
	}
	awaitMedia(t, b.DispatchMedia(context.Background(), mediaRequest("stop", `{}`)), "")
	select {
	case <-second.done:
	case <-time.After(time.Second):
		t.Fatal("stop did not abort restarted output")
	}
}

func TestVolumeRejectsUnauthorised(t *testing.T) {
	b := &Bridge{}
	for _, tc := range []struct{ json, session, activation, conversation, code string }{
		{`{"level":50}`, "s", "a", "c", "wake_required"},
		{`{"level":50,"sessionId":"other"}`, "s", "a", "c", "wake_required"},
		{`{"level":101,"sessionId":"s"}`, "s", "a", "c", "invalid"},
		{`{"level":50,"sessionId":"s"}`, "s", "a", "", "wake_required"},
	} {
		r := b.Handle(context.Background(), &cadencev2.CapabilityCommand{Capability: "audio.output", Name: "set_level", Json: tc.json}, tc.session, tc.activation, tc.conversation, false)
		if r.Code != tc.code {
			t.Fatalf("%s: %s", tc.json, r.Code)
		}
	}
}
