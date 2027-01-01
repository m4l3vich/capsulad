package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"capsulad/sdk/capsulad"
	"capsulad/sdk/media"
)

func testWAV(rate, channels int, samples []int16) []byte {
	dataLen := len(samples) * 2
	buf := make([]byte, 0, 44+dataLen)
	appendU32 := func(v uint32) { buf = binary.LittleEndian.AppendUint32(buf, v) }
	appendU16 := func(v uint16) { buf = binary.LittleEndian.AppendUint16(buf, v) }
	buf = append(buf, "RIFF"...)
	appendU32(uint32(36 + dataLen))
	buf = append(buf, "WAVEfmt "...)
	appendU32(16)
	appendU16(1)
	appendU16(uint16(channels))
	appendU32(uint32(rate))
	appendU32(uint32(rate * channels * 2))
	appendU16(uint16(channels * 2))
	appendU16(16)
	buf = append(buf, "data"...)
	appendU32(uint32(dataLen))
	for _, sample := range samples {
		appendU16(uint16(sample))
	}
	return buf
}

func testToneWAV() []byte {
	samples := make([]int16, 3200)
	for i := 1920; i < len(samples); i++ {
		samples[i] = 9000
	}
	return testWAV(16000, 1, samples)
}

func testWait(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

type testMediaTransport struct {
	mu      sync.Mutex
	bodies  map[string]testMediaBody
	urls    []string
	headers []map[string]string
}

type testMediaBody struct {
	body        []byte
	contentType string
	status      int
	header      map[string]string
}

func (t *testMediaTransport) Do(_ context.Context, req media.HTTPRequest, _ time.Duration) (*media.HTTPResponse, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.urls = append(t.urls, req.URL)
	t.headers = append(t.headers, req.Header)
	item, ok := t.bodies[req.URL]
	if !ok {
		return nil, fmt.Errorf("unexpected media URL %s", req.URL)
	}
	header := map[string]string{}
	for key, value := range item.header {
		header[key] = value
	}
	if item.contentType != "" {
		header["Content-Type"] = item.contentType
	}
	status := item.status
	if status == 0 {
		status = 200
	}
	return &media.HTTPResponse{StatusCode: status, Header: header, Body: item.body}, nil
}

func (t *testMediaTransport) calls() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.urls)
}

type testMusicOutput struct {
	mu      sync.Mutex
	data    []byte
	aborted bool
	closed  bool
}

func (o *testMusicOutput) Write(p []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.aborted {
		return errors.New("output aborted")
	}
	o.data = append(o.data, p...)
	return nil
}

func (o *testMusicOutput) Close() error {
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
	return nil
}

func (o *testMusicOutput) Abort() error {
	o.mu.Lock()
	o.aborted = true
	o.mu.Unlock()
	return nil
}

func (o *testMusicOutput) snapshot() ([]byte, bool, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]byte(nil), o.data...), o.aborted, o.closed
}

type testMusicOutputs struct {
	mu  sync.Mutex
	all []*testMusicOutput
}

func (o *testMusicOutputs) open(context.Context, *capsulad.Client) (musicOutput, error) {
	out := &testMusicOutput{}
	o.mu.Lock()
	o.all = append(o.all, out)
	o.mu.Unlock()
	return out, nil
}

func (o *testMusicOutputs) list() []*testMusicOutput {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]*testMusicOutput(nil), o.all...)
}

func newTestMusicApp(t *testing.T, fetch *media.Fetch) *app {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	a := &app{ctx: ctx, fetch: fetch}
	t.Cleanup(func() {
		a.music.stop()
		cancel()
	})
	return a
}

func useMusicHooks(t *testing.T, probe func(context.Context, *media.Fetch, string, string) (musicProbeInfo, error), open func(context.Context, *capsulad.Client) (musicOutput, error)) {
	t.Helper()
	oldProbe, oldOpen := probeMusicTrack, openMusicOutput
	if probe != nil {
		probeMusicTrack = probe
	}
	if open != nil {
		openMusicOutput = open
	}
	t.Cleanup(func() {
		probeMusicTrack, openMusicOutput = oldProbe, oldOpen
	})
}

func TestMusicStateAndSeekValidation(t *testing.T) {
	p := &musicPlayer{
		tracks:     []musicTrack{{URL: "https://example.test/a.mp3", Title: "A", Artist: "B"}},
		cancel:     func() {},
		positionMS: 1200,
	}
	if s := p.snapshot(); len(s) != 1 {
		t.Fatalf("snapshot = %#v", s)
	}
	status := p.snapshot()[0].(map[string]any)
	actions := status["supportedActions"].([]string)
	for _, action := range actions {
		if action == "MEDIA_SEEK" {
			t.Fatalf("unconfirmed track advertised seek: %v", actions)
		}
	}
	if status["positionMs"] != "1200" {
		t.Fatalf("positionMs = %v", status["positionMs"])
	}
	if _, ok := status["durationMs"]; ok {
		t.Fatalf("unknown duration reported: %v", status["durationMs"])
	}
	if state := p.state(); state["seekable"] != false || state["positionMs"] != uint64(1200) {
		t.Fatalf("state = %#v", state)
	}
	if ok, _ := p.seek(100); ok {
		t.Fatal("unconfirmed track accepted seek")
	}
	p.seekable = true
	p.durationMS = 5000
	status = p.snapshot()[0].(map[string]any)
	actions = status["supportedActions"].([]string)
	found := false
	for _, action := range actions {
		if action == "MEDIA_SEEK" {
			found = true
		}
	}
	if !found || status["durationMs"] != "5000" {
		t.Fatalf("seekable status = %#v", status)
	}
	if state := p.state(); state["seekable"] != true || state["durationMs"] != uint64(5000) {
		t.Fatalf("seekable state = %#v", state)
	}
	before := p.revision
	if ok, detail := p.seek(1500); !ok || detail != "" {
		t.Fatalf("seek = %v %q", ok, detail)
	}
	if p.seekFromMS != 1500 || p.positionMS != 1500 || p.seekGen == 0 || p.revision <= before {
		t.Fatalf("seek state = from %d pos %d gen %d rev %d", p.seekFromMS, p.positionMS, p.seekGen, p.revision)
	}
	if ok, _ := p.seek(5001); ok {
		t.Fatal("seek beyond duration accepted")
	}
	if ok, _ := p.seek(maxMusicSeekMS + 1); ok {
		t.Fatal("seek beyond bound accepted")
	}
	if !p.control("stop") {
		t.Fatal("stop rejected")
	}
	if len(p.snapshot()) != 0 {
		t.Fatal("stopped player still present")
	}
	if ok, _ := p.seek(0); ok {
		t.Fatal("stopped player accepted seek")
	}
}

func TestParseMusicPosition(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    uint64
		wantErr bool
	}{
		{raw: `"150"`, want: 150},
		{raw: `150`, want: 150},
		{raw: `0`, want: 0},
		{raw: `"0"`, want: 0},
		{raw: `-1`, wantErr: true},
		{raw: `"1.5"`, wantErr: true},
		{raw: `null`, wantErr: true},
		{raw: ``, wantErr: true},
		{raw: `"abc"`, wantErr: true},
	} {
		got, err := parseMusicPosition([]byte(tc.raw))
		if tc.wantErr {
			if err == nil {
				t.Fatalf("%s: accepted %d", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("%s: got %d, %v", tc.raw, got, err)
		}
	}
}

func TestMusicSeekReplaysAndDiscards(t *testing.T) {
	body := testToneWAV()
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://media.example/clip.wav": {body: body, contentType: "audio/wav"},
	}}
	outputs := &testMusicOutputs{}
	useMusicHooks(t,
		func(context.Context, *media.Fetch, string, string) (musicProbeInfo, error) {
			return musicProbeInfo{Seekable: true, DurationMS: 200}, nil
		},
		outputs.open)
	a := newTestMusicApp(t, &media.Fetch{Transport: transport})
	if err := a.startMusic([]musicTrack{{URL: "https://media.example/clip.wav", Title: "clip"}}, false, nil); err != nil {
		t.Fatal(err)
	}
	testWait(t, "MEDIA_SEEK advertised", func() bool {
		s := a.music.snapshot()
		if len(s) == 0 {
			return false
		}
		for _, action := range s[0].(map[string]any)["supportedActions"].([]string) {
			if action == "MEDIA_SEEK" {
				return true
			}
		}
		return false
	})
	testWait(t, "first playback writes", func() bool {
		list := outputs.list()
		if len(list) == 0 {
			return false
		}
		data, _, _ := list[0].snapshot()
		return len(data) > 0
	})
	first := outputs.list()[0]
	firstData, _, _ := first.snapshot()
	if len(firstData) == 0 {
		t.Fatal("missing initial audio")
	}
	if ok, detail := a.music.seek(150); !ok || detail != "" {
		t.Fatalf("seek rejected: %q", detail)
	}
	testWait(t, "seek replay starts", func() bool {
		list := outputs.list()
		if len(list) < 2 {
			return false
		}
		data, _, _ := list[1].snapshot()
		return len(data) > 0
	})
	if _, aborted, _ := first.snapshot(); !aborted {
		t.Fatal("interrupted stream output was not aborted")
	}
	second := outputs.list()[1]
	secondData, _, _ := second.snapshot()
	if len(secondData) == 0 || len(secondData) >= len(body)-44 {
		t.Fatalf("seek output length = %d, full pcm = %d", len(secondData), len(body)-44)
	}
	peak := 0
	for i := 0; i+1 < min(len(secondData), 400); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(secondData[i:])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	if peak < 1000 {
		t.Fatalf("seek output starts in silence (peak %d)", peak)
	}
	if transport.calls() < 2 {
		t.Fatalf("seek did not restart the stream: calls=%d", transport.calls())
	}
	status := a.music.snapshot()[0].(map[string]any)
	if status["playbackState"] != "PLAYBACK_PLAYING" {
		t.Fatalf("state after seek = %v", status["playbackState"])
	}
	position := status["positionMs"].(string)
	if position < "150" {
		t.Fatalf("position did not move past seek target: %s", position)
	}
	a.music.stop()
	if len(a.music.snapshot()) != 0 {
		t.Fatal("stop did not clear player")
	}
}

func TestMusicLiveTrackCannotSeek(t *testing.T) {
	body := testToneWAV()
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://media.example/live.wav": {body: body, contentType: "audio/wav"},
	}}
	outputs := &testMusicOutputs{}
	useMusicHooks(t,
		func(context.Context, *media.Fetch, string, string) (musicProbeInfo, error) {
			return musicProbeInfo{Seekable: false}, nil
		},
		outputs.open)
	a := newTestMusicApp(t, &media.Fetch{Transport: transport})
	if err := a.startMusic([]musicTrack{{URL: "https://media.example/live.wav", Title: "live"}}, false, nil); err != nil {
		t.Fatal(err)
	}
	testWait(t, "playback starts", func() bool {
		list := outputs.list()
		return len(list) > 0
	})
	time.Sleep(10 * time.Millisecond)
	status := a.music.snapshot()[0].(map[string]any)
	for _, action := range status["supportedActions"].([]string) {
		if action == "MEDIA_SEEK" {
			t.Fatalf("live stream advertised seek: %v", status["supportedActions"])
		}
	}
	if ok, _ := a.music.seek(10); ok {
		t.Fatal("live stream accepted seek")
	}
	a.music.stop()
}

func TestMusicSeekPauseNextStopInterruption(t *testing.T) {
	body := testToneWAV()
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://media.example/one.wav": {body: body, contentType: "audio/wav"},
		"https://media.example/two.wav": {body: body, contentType: "audio/wav"},
	}}
	outputs := &testMusicOutputs{}
	useMusicHooks(t,
		func(context.Context, *media.Fetch, string, string) (musicProbeInfo, error) {
			return musicProbeInfo{Seekable: true, DurationMS: 200}, nil
		},
		outputs.open)
	a := newTestMusicApp(t, &media.Fetch{Transport: transport})
	err := a.startMusic([]musicTrack{
		{URL: "https://media.example/one.wav", Title: "one"},
		{URL: "https://media.example/two.wav", Title: "two"},
	}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	testWait(t, "first track plays", func() bool {
		list := outputs.list()
		if len(list) == 0 {
			return false
		}
		data, _, _ := list[0].snapshot()
		return len(data) > 0
	})
	if !a.music.control("pause") {
		t.Fatal("pause rejected")
	}
	testWait(t, "paused state", func() bool {
		s := a.music.snapshot()
		return len(s) == 1 && s[0].(map[string]any)["playbackState"] == "PLAYBACK_PAUSED"
	})
	if ok, detail := a.music.seek(100); !ok {
		t.Fatalf("paused seek rejected: %s", detail)
	}
	testWait(t, "paused seek restart opened", func() bool { return len(outputs.list()) >= 2 })
	time.Sleep(20 * time.Millisecond)
	if data, _, _ := outputs.list()[1].snapshot(); len(data) != 0 {
		t.Fatalf("paused seek wrote %d bytes", len(data))
	}
	status := a.music.snapshot()[0].(map[string]any)
	if status["playbackState"] != "PLAYBACK_PAUSED" || status["positionMs"] != "100" {
		t.Fatalf("paused seek status = %#v", status)
	}
	if !a.music.control("play") {
		t.Fatal("play rejected")
	}
	testWait(t, "resumed seek audio", func() bool {
		data, _, _ := outputs.list()[1].snapshot()
		return len(data) > 0
	})
	if !a.music.control("pause") {
		t.Fatal("second pause rejected")
	}
	testWait(t, "second paused state", func() bool {
		s := a.music.snapshot()
		return len(s) == 1 && s[0].(map[string]any)["playbackState"] == "PLAYBACK_PAUSED"
	})
	if ok, detail := a.music.seek(120); !ok {
		t.Fatalf("second seek rejected: %s", detail)
	}
	testWait(t, "second seek opened", func() bool { return len(outputs.list()) >= 3 })
	if !a.music.control("next") {
		t.Fatal("next rejected")
	}
	testWait(t, "next track active", func() bool {
		s := a.music.snapshot()
		return len(s) == 1 && s[0].(map[string]any)["title"] == "two"
	})
	testWait(t, "next aborts the in-flight seek pass", func() bool {
		_, aborted, _ := outputs.list()[2].snapshot()
		return aborted
	})
	testWait(t, "next track output opened", func() bool { return len(outputs.list()) >= 4 })
	time.Sleep(20 * time.Millisecond)
	if data, _, _ := outputs.list()[3].snapshot(); len(data) != 0 {
		t.Fatalf("paused next track wrote %d bytes", len(data))
	}
	status = a.music.snapshot()[0].(map[string]any)
	if status["positionMs"] != "0" {
		t.Fatalf("next track inherited seek position: %v", status["positionMs"])
	}
	if ok, detail := a.music.seek(50); !ok {
		t.Fatalf("next track seek rejected: %s", detail)
	}
	testWait(t, "track two seek opened", func() bool { return len(outputs.list()) >= 5 })
	if !a.music.control("stop") {
		t.Fatal("stop rejected")
	}
	testWait(t, "stop clears player", func() bool { return len(a.music.snapshot()) == 0 })
	a.music.stop()
	testWait(t, "stop aborts seek pass", func() bool {
		list := outputs.list()
		if len(list) < 5 {
			return false
		}
		_, aborted, _ := list[4].snapshot()
		return aborted
	})
	if _, aborted, _ := outputs.list()[0].snapshot(); !aborted {
		t.Fatal("initial output was not aborted")
	}
}

func TestMusicProbeSingleRequest(t *testing.T) {
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://vendor.example/stream": {body: []byte("abc"), contentType: "audio/mpeg", header: map[string]string{"Content-Length": "100"}},
	}}
	info, err := defaultMusicProbe(context.Background(), &media.Fetch{Transport: transport}, "https://vendor.example/stream", "Bearer secret")
	if err != nil || !info.Seekable {
		t.Fatalf("probe = %+v, %v", info, err)
	}
	if transport.calls() != 1 {
		t.Fatalf("requests = %d, want one GET", transport.calls())
	}
	header := transport.headers[0]
	if header["Authorization"] != "Bearer secret" {
		t.Fatalf("authorization missing: %v", header)
	}
	if _, ok := header["Range"]; ok {
		t.Fatalf("probe sent Range: %v", header)
	}
}

func TestMusicProbeContentRangeTotal(t *testing.T) {
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://vendor.example/clip": {body: []byte("abc"), contentType: "audio/mpeg", status: 206, header: map[string]string{"Content-Range": "bytes 0-65535/12345"}},
	}}
	info, err := defaultMusicProbe(context.Background(), &media.Fetch{Transport: transport}, "https://vendor.example/clip", "")
	if err != nil || !info.Seekable || info.DurationMS != 0 {
		t.Fatalf("probe = %+v, %v", info, err)
	}
}

func TestMusicProbeViaFetchTransport(t *testing.T) {
	body := testToneWAV()
	master := []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000\nvariant.m3u8\n")
	live := []byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.5,\nseg1.ts\n")
	vod := []byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:2.5,\nseg1.ts\n#EXTINF:1.5,\nseg2.ts\n#EXT-X-ENDLIST\n")
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://media.example/a.wav":          {body: body, contentType: "audio/wav"},
		"https://media.example/master.m3u8":    {body: master, contentType: "application/vnd.apple.mpegurl"},
		"https://media.example/variant.m3u8":   {body: live, contentType: "application/vnd.apple.mpegurl"},
		"https://media.example/vod.m3u8":       {body: vod, contentType: "application/vnd.apple.mpegurl"},
		"https://media.example/encrypted.m3u8": {body: []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\"\n#EXTINF:1,\na.ts\n#EXT-X-ENDLIST\n"), contentType: "application/vnd.apple.mpegurl"},
		"https://media.example/page.mp3":       {body: []byte("<!doctype html><html></html>"), contentType: "audio/mpeg"},
	}}
	fetch := &media.Fetch{Transport: transport}
	info, err := defaultMusicProbe(context.Background(), fetch, "https://media.example/a.wav", "")
	if err != nil || !info.Seekable || info.DurationMS != 200 {
		t.Fatalf("wav probe = %+v, %v", info, err)
	}
	info, err = defaultMusicProbe(context.Background(), fetch, "https://media.example/master.m3u8", "")
	if err != nil || info.Seekable {
		t.Fatalf("live master = %+v, %v", info, err)
	}
	info, err = defaultMusicProbe(context.Background(), fetch, "https://media.example/vod.m3u8", "")
	if err != nil || !info.Seekable || info.DurationMS != 4000 {
		t.Fatalf("vod = %+v, %v", info, err)
	}
	if _, err := defaultMusicProbe(context.Background(), fetch, "https://media.example/encrypted.m3u8", ""); err == nil {
		t.Fatal("encrypted HLS treated as seekable")
	}
	if _, err := defaultMusicProbe(context.Background(), fetch, "https://media.example/page.mp3", ""); err == nil {
		t.Fatal("HTML body treated as seekable")
	}
}

func TestMusicSeekDiscardBound(t *testing.T) {
	p := &musicPlayer{tracks: []musicTrack{{URL: "https://example.test/a.mp3"}}, cancel: func() {}, seekable: true}
	if ok, _ := p.seek(maxMusicSeekMS); ok {
		t.Fatal("accepted seek needing unbounded discard")
	}
	if ok, _ := p.seek(uint64(maxMusicDiscardBytes/musicBytesPerMS) + 1); ok {
		t.Fatal("accepted seek beyond discard bound")
	}
	if ok, detail := p.seek(uint64(maxMusicDiscardBytes / musicBytesPerMS)); !ok {
		t.Fatalf("boundary seek rejected: %s", detail)
	}
}

func TestMusicStopJoinsProbes(t *testing.T) {
	started := make(chan struct{}, 1)
	exited := make(chan struct{})
	var once sync.Once
	outputs := &testMusicOutputs{}
	useMusicHooks(t,
		func(ctx context.Context, _ *media.Fetch, _, _ string) (musicProbeInfo, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			time.Sleep(30 * time.Millisecond)
			once.Do(func() { close(exited) })
			return musicProbeInfo{}, ctx.Err()
		},
		outputs.open)
	body := testToneWAV()
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://media.example/join.wav": {body: body, contentType: "audio/wav"},
	}}
	a := newTestMusicApp(t, &media.Fetch{Transport: transport})
	if err := a.startMusic([]musicTrack{{URL: "https://media.example/join.wav", Title: "join"}}, false, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("probe did not start")
	}
	a.music.stop()
	select {
	case <-exited:
	default:
		t.Fatal("stop returned before probe exited")
	}
}

func TestMusicDurationParsers(t *testing.T) {
	streaming := testToneWAV()
	binary.LittleEndian.PutUint32(streaming[40:44], 0xffffffff)
	flac := make([]byte, 42)
	copy(flac, "fLaC")
	flac[4] = 0x00
	flac[5], flac[6], flac[7] = 0, 0, 34
	b := flac[8:]
	b[10] = 0x0b
	b[11] = 0xb8
	b[12] = 0x00
	b[13] = 0x00
	b[14] = 0x00
	b[15] = 0x01
	b[16] = 0x77
	b[17] = 0x00
	transport := &testMediaTransport{bodies: map[string]testMediaBody{
		"https://media.example/tone.wav":   {body: testToneWAV(), contentType: "audio/wav"},
		"https://media.example/stream.wav": {body: streaming, contentType: "audio/wav", header: map[string]string{"Content-Length": fmt.Sprint(len(streaming))}},
		"https://media.example/tone.flac":  {body: flac, contentType: "audio/flac"},
	}}
	fetch := &media.Fetch{Transport: transport}
	for raw, want := range map[string]uint64{
		"https://media.example/tone.wav":   200,
		"https://media.example/stream.wav": 200,
		"https://media.example/tone.flac":  2000,
	} {
		info, err := defaultMusicProbe(context.Background(), fetch, raw, "")
		if err != nil || !info.Seekable || info.DurationMS != want {
			t.Fatalf("%s duration = %+v, %v", raw, info, err)
		}
	}
}
