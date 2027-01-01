package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"capsulad/apps/marusia/internal/settings"
	"capsulad/apps/marusia/internal/turn"
	"capsulad/apps/marusia/internal/vkclient"
	"capsulad/apps/marusia/internal/vkproto/clientpb"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/speech"
)

// fakeDeviceService is the DeviceService.GetInfo caller used instead of the
// SDK, so identity resolution is testable without a daemon.
type fakeDeviceService struct {
	deviceID       string
	hardwareSerial string
	err            error
	calls          int
}

func (f *fakeDeviceService) CallJSON(_ context.Context, targetAppID, service, rpc string,
	_ any, response any, _ time.Duration) error {
	f.calls++
	if targetAppID != "" || service != deviceService || rpc != "GetInfo" {
		return errors.New("unexpected call " + service + "/" + rpc)
	}
	if f.err != nil {
		return f.err
	}
	info, ok := response.(*deviceInfo)
	if !ok {
		return errors.New("unexpected response type")
	}
	info.DeviceID = f.deviceID
	info.HardwareSerial = f.hardwareSerial
	return nil
}

// unreadableProc reproduces the stock sandbox: no PID namespace, so /proc is
// absent and the SoC serial cannot be read.
func unreadableProc(t *testing.T) {
	t.Helper()
	t.Setenv(capsulad.DeviceSerialEnv, "")
	previous := cpuSerialReader
	cpuSerialReader = func() string { return "" }
	t.Cleanup(func() { cpuSerialReader = previous })
}

func TestIdentityAndSerialPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		envSerial      string
		cpuSerial      string
		frameworkID    string
		frameworkSN    string
		settingSerial  string
		settingID      string
		wantSerial     string
		wantSource     string
		wantDeviceID   string
		wantFallbackSN string
		wantWarnSubstr string
		checkGenerated bool
	}{
		{
			name:           "fallback to framework device ID",
			frameworkID:    "device-from-framework",
			wantDeviceID:   "device-from-framework",
			wantWarnSubstr: "device serial is missing",
			checkGenerated: true,
		},
		{
			name:          "explicit settings override framework fallback",
			frameworkID:   "device-from-framework",
			settingSerial: "SN-setting",
			settingID:     "id-setting",
			wantSerial:    "SN-setting",
			wantSource:    settings.SerialSourceSettings,
			wantDeviceID:  "id-setting",
		},
		{
			name:         "cpuinfo reaches config",
			cpuSerial:    "11bfcbc5d63d55fc",
			frameworkID:  "device-from-framework",
			wantSerial:   "11bfcbc5d63d55fc",
			wantSource:   settings.SerialSourceCPUInfo,
			wantDeviceID: "device-from-framework",
		},
		{
			name:         "framework serial wins over local cpuinfo",
			cpuSerial:    "local-cpuinfo-serial",
			frameworkID:  "device-from-framework",
			frameworkSN:  "11bfcbc5d63d55fc",
			wantSerial:   "11bfcbc5d63d55fc",
			wantSource:   settings.SerialSourceFramework,
			wantDeviceID: "device-from-framework",
		},
		{
			name:          "serial setting wins over framework serial",
			frameworkID:   "device-from-framework",
			frameworkSN:   "11bfcbc5d63d55fc",
			settingSerial: "SN-setting",
			wantSerial:    "SN-setting",
			wantSource:    settings.SerialSourceSettings,
			wantDeviceID:  "device-from-framework",
		},
		{
			name:         "env serial wins over framework and cpuinfo",
			envSerial:    "env-serial",
			cpuSerial:    "local-cpuinfo-serial",
			frameworkID:  "device-from-framework",
			frameworkSN:  "11bfcbc5d63d55fc",
			wantSerial:   "env-serial",
			wantSource:   settings.SerialSourceEnv,
			wantDeviceID: "device-from-framework",
		},
		{
			name:           "env serial survives empty framework serial",
			envSerial:      "env-serial",
			frameworkID:    "device-from-framework",
			wantSerial:     "env-serial",
			wantSource:     settings.SerialSourceEnv,
			wantDeviceID:   "device-from-framework",
			wantFallbackSN: "env-serial",
		},
		{
			name:           "empty env serial falls through to framework",
			envSerial:      "  ",
			frameworkID:    "device-from-framework",
			frameworkSN:    "11bfcbc5d63d55fc",
			wantSerial:     "11bfcbc5d63d55fc",
			wantSource:     settings.SerialSourceFramework,
			wantDeviceID:   "device-from-framework",
			wantFallbackSN: "11bfcbc5d63d55fc",
		},
		{
			name:          "serial setting wins over env serial",
			envSerial:     "env-serial",
			frameworkID:   "device-from-framework",
			settingSerial: "SN-setting",
			wantSerial:    "SN-setting",
			wantSource:    settings.SerialSourceSettings,
			wantDeviceID:  "device-from-framework",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(capsulad.DeviceSerialEnv, "")
			prevEnv, prevCPU := envSerialReader, cpuSerialReader
			envSerialReader = func() string { return tc.envSerial }
			cpuSerialReader = func() string { return tc.cpuSerial }
			t.Cleanup(func() { envSerialReader, cpuSerialReader = prevEnv, prevCPU })

			client := &fakeDeviceService{deviceID: tc.frameworkID, hardwareSerial: tc.frameworkSN}
			fallback := loadIdentity(context.Background(), client)
			if client.calls != 1 {
				t.Fatalf("GetInfo calls = %d", client.calls)
			}
			if tc.checkGenerated && fallback.Generated == "" {
				t.Fatal("a process-local id must still be prepared")
			}
			if tc.wantFallbackSN != "" && (fallback.Serial != tc.wantFallbackSN || fallback.SerialSource != tc.wantSource) {
				t.Fatalf("fallback = %+v, want serial=%q source=%q", fallback, tc.wantFallbackSN, tc.wantSource)
			}

			values := settings.Default()
			values.Serial = tc.settingSerial
			values.DeviceID = tc.settingID
			config, warnings, err := settings.Build(values, fallback)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if config.Serial != tc.wantSerial || config.SerialSource != tc.wantSource {
				t.Fatalf("serial = %q source = %q, want %q / %q", config.Serial, config.SerialSource, tc.wantSerial, tc.wantSource)
			}
			if config.DeviceID != tc.wantDeviceID {
				t.Fatalf("device id = %q, want %q", config.DeviceID, tc.wantDeviceID)
			}
			if tc.wantWarnSubstr != "" {
				if !strings.Contains(strings.Join(warnings, "\n"), tc.wantWarnSubstr) {
					t.Fatalf("warnings = %v, want %q", warnings, tc.wantWarnSubstr)
				}
			} else if len(warnings) != 0 {
				t.Fatalf("warnings = %v, want none", warnings)
			}
		})
	}
}

func TestSerialSourceLoggedOnceWithoutValue(t *testing.T) {
	var logbuf bytes.Buffer
	log.SetOutput(&logbuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	a := &app{}
	a.logSerialSource(settings.Config{Serial: "11bfcbc5d63d55fc", SerialSource: settings.SerialSourceCPUInfo})
	a.logSerialSource(settings.Config{Serial: "SN-other", SerialSource: settings.SerialSourceSettings})

	output := logbuf.String()
	if count := strings.Count(output, "device serial source=cpuinfo"); count != 1 {
		t.Fatalf("source logged %d times, want once:\n%s", count, output)
	}
	if strings.Contains(output, "source=settings") {
		t.Fatalf("the source must be logged once, not on every revision:\n%s", output)
	}
	if strings.Contains(output, "11bfcbc5d63d55fc") || strings.Contains(output, "SN-other") {
		t.Fatalf("the serial value must never be logged:\n%s", output)
	}
}

func TestIdentitySurvivesDeviceInfoFailure(t *testing.T) {
	unreadableProc(t)
	const failure = "GetInfo unavailable"
	var logbuf bytes.Buffer
	log.SetOutput(&logbuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	fallback := loadIdentity(context.Background(), &fakeDeviceService{err: errors.New(failure)})
	if fallback.DeviceID != "" {
		t.Fatalf("fallback = %+v", fallback)
	}
	if fallback.Generated == "" {
		t.Fatal("the app needs a usable identity even when GetInfo fails")
	}
	config, warnings, err := settings.Build(settings.Default(), fallback)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if config.DeviceID != fallback.Generated {
		t.Fatalf("device id = %q, generated = %q", config.DeviceID, fallback.Generated)
	}
	if !strings.Contains(logbuf.String(), failure) {
		t.Fatalf("the failure must be logged once: %q", logbuf.String())
	}
	if strings.Count(logbuf.String(), "device info unavailable") != 1 {
		t.Fatalf("the failure must be logged exactly once: %q", logbuf.String())
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "device_id is empty") {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestLogsNeverContainMaskedSettings(t *testing.T) {
	const masked = "dev-5f0c9a71c2"
	var logbuf bytes.Buffer
	log.SetOutput(&logbuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	a := &app{
		fallback: settings.Fallback{DeviceID: "framework-identity", Generated: "process-identity"},
		values:   settings.Default(),
		queue:    make(chan activationJob, 1),
	}
	a.applySettings(&capsulad.SettingsChanged{Revision: 2, Values: []capsulad.SettingValue{
		{Key: settings.KeyDeviceID, ValueJSON: `"` + masked + `"`},
		{Key: settings.KeyXToken, ValueJSON: `"xtoken-secret"`},
	}})
	if a.config().DeviceID != masked {
		t.Fatalf("settings were not applied: %+v", a.config())
	}
	output := logbuf.String()
	if !strings.Contains(output, "settings applied") {
		t.Fatalf("the settings update was not logged: %q", output)
	}

	logbuf.Reset()
	log.Printf("marusia: ready; %s", a.summary())
	output += logbuf.String()
	if !strings.Contains(output, "endpoint=") {
		t.Fatalf("the ready line lost its diagnostic content: %q", output)
	}
	for _, secret := range []string{masked, "xtoken-secret", "framework-identity", "process-identity"} {
		if strings.Contains(output, secret) {
			t.Fatalf("log leaked %q:\n%s", secret, output)
		}
	}
}

// --- microphone logging -----------------------------------------------------

func TestPumpMicPreservesSpeechBoundariesAndFatalNotice(t *testing.T) {
	a := &app{}
	in := make(chan capsulad.MicChunk, 5)
	out := make(chan turn.AudioFrame, 5)
	failures := make(chan error, 1)
	format := &capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1}
	const activation = uint64(2 * time.Second)
	for _, ns := range []uint64{activation - uint64(500*time.Millisecond), activation - uint64(100*time.Millisecond), activation} {
		in <- capsulad.MicChunk{Format: format, Chunk: &capsulad.AudioChunk{PCM: make([]byte, 640), MonotonicTimeNS: ns, Discontinuity: ns == activation}}
	}
	in <- capsulad.MicChunk{Notice: &capsulad.AudioNotice{Code: "MICROPHONE_MUTED"}}
	close(in)
	a.pumpMic(context.Background(), in, nil, nil, nil, pumpOptions{frames: out, failures: failures, activationNS: activation})
	for _, want := range []speech.Feed{speech.FeedCalibrate, speech.FeedWarm, speech.FeedLive} {
		frame, ok := <-out
		if !ok || frame.Feed != want || (frame.Gap != (want == speech.FeedLive)) {
			t.Fatalf("frame = %+v, want feed %v", frame, want)
		}
	}
	if err := <-failures; err == nil || !strings.Contains(err.Error(), "MICROPHONE_MUTED") {
		t.Fatalf("fatal notice = %v", err)
	}
	ended := make(chan capsulad.MicChunk)
	close(ended)
	failures = make(chan error, 1)
	frames := make(chan turn.AudioFrame, 1)
	a.pumpMic(context.Background(), ended, nil, nil, nil, pumpOptions{
		frames: frames, failures: failures, terminal: func() error { return errors.New("capture revoked") },
	})
	if err := <-failures; err == nil || !strings.Contains(err.Error(), "capture revoked") {
		t.Fatalf("terminal capture error = %v", err)
	}
}

// TestPumpMicLogsFormatOncePerStream guards the log flood: the SDK attaches the
// capture format to every chunk, so a naive implementation logs at 50 lines/s.
func TestPumpMicLogsFormatOncePerStream(t *testing.T) {
	var logbuf bytes.Buffer
	log.SetOutput(&logbuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	a := &app{}
	in := make(chan capsulad.MicChunk, 64)
	out := make(chan []byte, 64)
	format := capsulad.AudioFormat{
		SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1,
	}
	in <- capsulad.MicChunk{StreamID: "mic_1", Format: &format}
	for range 40 {
		in <- capsulad.MicChunk{
			Format: &format,
			Chunk:  &capsulad.AudioChunk{PCM: make([]byte, 640)},
		}
	}
	close(in)

	done := make(chan struct{})
	go func() {
		a.pumpMic(context.Background(), in, out, nil, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpMic did not finish")
	}
	if got := len(out); got != 40 {
		t.Fatalf("forwarded chunks = %d, want 40", got)
	}
	output := logbuf.String()
	if count := strings.Count(output, "microphone format"); count != 1 {
		t.Fatalf("format logged %d times, want once per stream:\n%s", count, output)
	}
	if !strings.Contains(output, "PCM_S16LE 16000 Hz/1 ch") {
		t.Fatalf("format line = %q", output)
	}
}

// TestPumpMicStopsAfterCancel makes sure a finished turn cannot deliver audio to
// a later one: the pump exits on cancellation and closes its output exactly once.
func TestPumpMicStopsAfterCancel(t *testing.T) {
	a := &app{}
	in := make(chan capsulad.MicChunk)
	out := make(chan []byte, 4)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		a.pumpMic(ctx, in, out, nil, nil)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpMic ignored cancellation")
	}
	if _, open := <-out; open {
		t.Fatal("pumpMic must close its output when it returns")
	}
	select {
	case in <- capsulad.MicChunk{Chunk: &capsulad.AudioChunk{PCM: make([]byte, 640)}}:
		t.Fatal("the pump still accepts audio after it returned")
	default:
	}
}

func TestThirdPartyPlayerSnapshot(t *testing.T) {
	choice := musicChoice{app: "other", id: "radio", state: "PLAYBACK_PLAYING", title: "News", artist: "Station", album: "Morning", position: 1250, duration: 9000}
	var info clientpb.PlayerPlaybackInfo
	choice.report(&info)
	if info.Runner != nil || info.MediaState != clientpb.MediaState_MEDIA_STATE_PLAY || info.TrackMeta.Title != "News" || info.TrackMeta.Album != "Morning" || info.SeekableTrackState.Elapsed != 1.25 || info.SeekableTrackState.Duration.Value != 9 {
		t.Fatalf("incorrect player snapshot: %v", &info)
	}
	choice.state = "PLAYBACK_PAUSED"
	choice.app, choice.id = "org.capsulad.marusia", musicID
	choice.report(&info)
	if info.GetPhrasePlaylist() == nil || info.MediaState != clientpb.MediaState_MEDIA_STATE_STOP {
		t.Fatalf("paused owner not preserved: %v", &info)
	}
}

// Only a wake-word capture begins with the keyword. Touch and API turns
// always send no_kw, even with pre-roll.
func TestSpeechOptionsKeywordPolicy(t *testing.T) {
	config := settings.Config{
		Format:      vkclient.FormatWave,
		Keyword:     "marusya",
		HWID:        "9F25725B",
		KeywordMode: settings.KeywordModeParams,
	}
	wake := &capsulad.Activation{Origin: capsulad.ActivationOriginWakeword, MatchedModelID: "word"}
	init := vkclient.BuildInit(speechOptionsFor(config, wake), "serial", "version")
	params := init.GetKeywordOptions().GetKwParams()
	if params == nil || params.GetKeyword() != "marusya" || params.GetHwId() != "9F25725B" {
		t.Fatalf("wake-word kw_params = %+v", params)
	}
	if params.GetMediaState() != clientpb.MediaState_MEDIA_STATE_STOP {
		t.Fatalf("media_state = %v, want STOP", params.GetMediaState())
	}

	for name, activation := range map[string]*capsulad.Activation{
		"touch":       {Origin: capsulad.ActivationOriginTouch},
		"api":         {Origin: capsulad.ActivationOriginAPI},
		"nil":         nil,
		"unspecified": {},
	} {
		options := speechOptionsFor(config, activation)
		if options.Keyword != "" || options.KeywordInAudio {
			t.Fatalf("%s: options claim a keyword (%+v); only a wake-word activation may", name, options)
		}
		got := vkclient.BuildInit(options, "serial", "version").GetKeywordOptions()
		if got.GetNoKw() == nil || got.GetKwParams() != nil {
			t.Fatalf("%s: keyword_options = %+v, want no_kw", name, got)
		}
	}

	// no_kw (the default) never claims a keyword, even for a wake-word turn.
	config.KeywordMode = settings.KeywordModeNoKeyword
	options := speechOptionsFor(config, wake)
	if options.Keyword != "" || options.KeywordInAudio {
		t.Fatalf("no_kw options claim a keyword: %+v", options)
	}

	a := &app{}
	cmd := vkclient.Command{Kind: vkclient.CommandDevice, TypeURL: "enter_flowmode", CallbackData: []byte("token")}
	if err := (&device{a: a}).execute(context.Background(), cmd); err == nil {
		t.Fatal("control push requested microphone access")
	}
	d := newDevice(a, nil, config, "conversation")
	if err := d.execute(context.Background(), cmd); err != nil || !d.listen {
		t.Fatalf("flow mode: %v", err)
	}
	follow := vkclient.SpeechOptions{ActivationType: "listen_command"}
	a.applyDialog(&follow)
	if follow.ActivationType != "flowmode" || follow.Flow == nil || string(follow.CallbackData) != "token" {
		t.Fatalf("missing flow: %v", follow)
	}
	again := vkclient.SpeechOptions{ActivationType: "listen_command"}
	a.applyDialog(&again)
	if again.Flow != nil || len(again.CallbackData) > 0 {
		t.Fatal("stale follow-up data")
	}
}

// The capability payload travels from settings into the init unchanged, and a
// configuration with no payload still falls back to the documented model
// default instead of opening a phrase without capabilities.
func TestSpeechOptionsCarryCapabilities(t *testing.T) {
	defaults := settings.Default()
	config, _, err := settings.Build(defaults, settings.Fallback{Serial: "serial", DeviceID: "device"})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	init := vkclient.BuildInit(speechOptionsFor(config, nil), "serial", "version")
	if got := string(init.GetClientOptions().GetCapabilities().GetJson()); got != settings.DefaultCapabilitiesJSON {
		t.Fatalf("capabilities = %q, want the model default %q", got, settings.DefaultCapabilitiesJSON)
	}

	custom := `{"capabilities_hex":"deadbeef"}`
	config.CapabilitiesJSON = []byte(custom)
	init = vkclient.BuildInit(speechOptionsFor(config, nil), "serial", "version")
	if got := string(init.GetClientOptions().GetCapabilities().GetJson()); got != custom {
		t.Fatalf("capabilities = %q, want %q", got, custom)
	}
}

// micChunk makes one forwarded 20 ms capture chunk carrying its index, so a
// test can tell which audio survived the queue.
func micChunk(index int) capsulad.MicChunk {
	pcm := make([]byte, 640)
	pcm[0] = byte(index)
	pcm[1] = byte(index >> 8)
	return capsulad.MicChunk{
		StreamID: "mic_1",
		Format:   &capsulad.AudioFormat{SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1},
		Chunk:    &capsulad.AudioChunk{PCM: pcm},
	}
}

// TestPumpMicHoldsUtteranceDuringSlowOpen covers the measured phrase-open
// latency: capture begins before the stream is authorized and opened, so the
// queue must hold the first 500 ms of speech (25 chunks) while the opener is
// in flight. At the old depth of 8 chunks most of that head was lost.
func TestPumpMicHoldsUtteranceDuringSlowOpen(t *testing.T) {
	var logbuf bytes.Buffer
	log.SetOutput(&logbuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	a := &app{}
	in := make(chan capsulad.MicChunk, 64)
	out := make(chan []byte, captureQueue)

	done := make(chan struct{})
	go func() {
		a.pumpMic(context.Background(), in, out, nil, nil)
		close(done)
	}()

	const held = 25 // 500 ms of 20 ms chunks
	for i := range held {
		in <- micChunk(i)
		time.Sleep(20 * time.Millisecond) // model capture arriving while OpenSpeech stalls
	}
	// The opener is still in flight: nothing has read `out` yet.
	deadline := time.Now().Add(2 * time.Second)
	for len(out) < held {
		if time.Now().After(deadline) {
			t.Fatalf("queued chunks = %d, want %d; audio was dropped before the phrase opened",
				len(out), held)
		}
		time.Sleep(time.Millisecond)
	}
	close(in)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpMic did not finish")
	}
	if got := len(out); got != held {
		t.Fatalf("surviving chunks = %d, want %d", got, held)
	}
	if first := <-out; first[0] != 0 || first[1] != 0 {
		t.Fatalf("the first chunk was not the first captured one: %d", int(first[0])|int(first[1])<<8)
	}
	if output := logbuf.String(); strings.Contains(output, "pre-open") {
		t.Fatalf("a turn with no drops must not report truncation:\n%s", output)
	}
}

// TestPumpMicReportsDroppedPreOpenChunks simulates a stalled opener: 150
// chunks (3 s of 20 ms audio) arrive with nothing draining the bounded queue,
// so the oldest 50 are discarded and counted for the turn's audio summary.
func TestPumpMicReportsDroppedPreOpenChunks(t *testing.T) {
	a := &app{}
	in := make(chan capsulad.MicChunk, 256)
	out := make(chan []byte, captureQueue)
	var preOpenDropped atomic.Int64

	const captured = 150 // 3 s of 20 ms chunks
	for i := range captured {
		in <- micChunk(i)
	}
	close(in)

	done := make(chan struct{})
	go func() {
		a.pumpMic(context.Background(), in, out, nil, &preOpenDropped)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("pumpMic did not finish")
	}

	if got := len(out); got != captureQueue {
		t.Fatalf("queued chunks = %d, want %d", got, captureQueue)
	}
	dropped := captured - captureQueue
	if first := <-out; int(first[0])|int(first[1])<<8 != dropped {
		t.Fatalf("the first surviving chunk = %d, want %d; the oldest chunks must be the dropped ones",
			int(first[0])|int(first[1])<<8, dropped)
	}
	if got := preOpenDropped.Load(); got != int64(dropped) {
		t.Fatalf("pre-open dropped = %d, want %d", got, dropped)
	}
}

// --- session resolution -----------------------------------------------------

func TestResolveSessionPrecedence(t *testing.T) {
	dir := t.TempDir()
	vendorPath := filepath.Join(dir, "session.json")
	if err := os.WriteFile(vendorPath,
		[]byte(`{"session":"vendor-session","secret":"vendor-secret","account_id":"acct"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "device_settings.json"),
		[]byte(`{"general":{"id":":c:d:capsula_mini:vendor-device"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	base := settings.Config{BaseURL: "https://vc.go.mail.ru", SessionFile: vendorPath}

	// Masked settings win over the file.
	explicit := base
	explicit.SessionID, explicit.SessionSecret = "setting-session", "setting-secret"
	got, source, err := resolveSession(explicit)
	if err != nil {
		t.Fatalf("explicit: %v", err)
	}
	if source != "settings" || got.SessionID != "setting-session" || got.SessionSecret != "setting-secret" {
		t.Fatalf("explicit result = %+v (%s)", got, source)
	}

	// Without settings the vendor file supplies the session and device id.
	got, source, err = resolveSession(base)
	if err != nil {
		t.Fatalf("file: %v", err)
	}
	if source != "vendor session file" || got.SessionID != "vendor-session" ||
		got.SessionSecret != "vendor-secret" || got.DeviceID != ":c:d:capsula_mini:vendor-device" {
		t.Fatalf("file result = %+v (%s)", got, source)
	}
	if !got.HasSession() {
		t.Fatal("HasSession must report the file session")
	}

	for _, fallback := range []bool{false, true} {
		cfg := base
		cfg.DeviceID = "operator"
		cfg.DeviceIDFallback = fallback
		got, _, err := resolveSession(cfg)
		if err != nil || (got.DeviceID == ":c:d:capsula_mini:vendor-device") != fallback {
			t.Fatalf("file device fallback=%t: %v", fallback, err)
		}
	}
	// An unreadable file leaves no session and reports a redacted cause.
	denied := base
	denied.SessionFile = filepath.Join(dir, "denied", "session.json")
	if err := os.MkdirAll(filepath.Join(dir, "denied"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(denied.SessionFile, []byte(`{"session":"x","secret":"y"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(denied.SessionFile, 0o000); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveSession(denied); err == nil {
		t.Skip("running as a user that can read a 000 file; EACCES not reproducible here")
	} else if strings.Contains(err.Error(), "y") && !strings.Contains(err.Error(), "cannot read") {
		t.Fatalf("the error is not the redacted form: %v", err)
	}

	// A missing file simply means "no session": the attach path stays possible.
	absent := base
	absent.SessionFile = filepath.Join(dir, "absent.json")
	got, source, err = resolveSession(absent)
	if err != nil {
		t.Fatalf("absent: %v", err)
	}
	if source != "" || got.HasSession() {
		t.Fatalf("absent result = %+v (%s)", got, source)
	}
}

// --- log redaction ----------------------------------------------------------

// captureLog swaps the process log output for a buffer and restores it after
// the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&buffer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &buffer
}

// TestAttachSuccessLogRedactsIdentifiers covers the one line an operator gets
// for a successful attach: the account id is shortened and the session id is
// not in this line at all.
func TestAttachSuccessLogRedactsIdentifiers(t *testing.T) {
	const account = "account-0123456789"
	const session = "session-0123456789abcdef"
	buffer := captureLog(t)

	a := &app{}
	a.cfg = settings.Config{BaseURL: "https://vc.go.mail.ru", XTokenID: "provisioned-xtoken"}
	a.logSession(vkclient.Session{SessionID: session, SessionSecret: "secret-value", AccountID: account})

	output := buffer.String()
	if !strings.Contains(output, "account=account-…") {
		t.Fatalf("the log must keep a correlation prefix: %q", output)
	}
	for _, hidden := range []string{account, session, "secret-value", "provisioned-xtoken"} {
		if strings.Contains(output, hidden) {
			t.Fatalf("the attach log leaked %q: %q", hidden, output)
		}
	}
}

// TestReauthSuccessLogRedactsCredentials covers the reauth line that used to
// print the full session id and the full account id.
func TestReauthSuccessLogRedactsCredentials(t *testing.T) {
	const session = "session-0123456789abcdef"
	const account = "account-0123456789"
	buffer := captureLog(t)

	logReauthSuccess("the provisioning attach", vkclient.Session{
		SessionID: session, SessionSecret: "secret-value", AccountID: account,
	})

	output := buffer.String()
	if !strings.Contains(output, "session=session-…") || !strings.Contains(output, "account=account-…") {
		t.Fatalf("the reauth log must shorten both identifiers: %q", output)
	}
	for _, hidden := range []string{session, account, "secret-value"} {
		if strings.Contains(output, hidden) {
			t.Fatalf("the reauth log leaked %q: %q", hidden, output)
		}
	}
}

// TestCompletedTurnLogDropsSignedQuery covers the success line: the vendor
// signs the TTS URL in its query string, so only scheme://host/path may appear.
func TestCompletedTurnLogDropsSignedQuery(t *testing.T) {
	buffer := captureLog(t)

	logTurnCompleted("act-1", turn.Result{
		Text:      "погода",
		PlayedURL: "https://tts.example/voice/a.wav?X-Amz-Signature=deadbeef&X-Amz-Credential=secret#frag",
	})

	output := buffer.String()
	if !strings.Contains(output, `played="https://tts.example/voice/a.wav"`) {
		t.Fatalf("the completed line must keep scheme://host/path: %q", output)
	}
	for _, hidden := range []string{"deadbeef", "X-Amz", "?", "#"} {
		if strings.Contains(output, hidden) {
			t.Fatalf("the completed line leaked %q: %q", hidden, output)
		}
	}
}

// TestPlaintextWarningFiresOnce covers the startup decision: an http:// base
// that carries a credential is announced exactly once, and an https base is
// silent.
func TestPlaintextWarningFiresOnce(t *testing.T) {
	plaintext := settings.Config{
		BaseURL:   "http://voice-test2.ngx.openstack.go.devmail.ru",
		SessionID: "sid", SessionSecret: "secret",
	}

	buffer := captureLog(t)
	a := &app{}
	a.logPlaintextWarning(plaintext)
	a.logPlaintextWarning(plaintext)
	output := buffer.String()
	if count := strings.Count(output, "WARN endpoint http://voice-test2"); count != 1 {
		t.Fatalf("the plaintext warning fired %d times, want one: %q", count, output)
	}
	if !strings.Contains(output, "unencrypted bearer token") {
		t.Fatalf("the warning must state the consequence: %q", output)
	}
	if strings.Contains(output, "secret") && !strings.Contains(output, "bearer token") {
		t.Fatalf("unexpected content: %q", output)
	}

	// An https configuration is silent and must not consume the once.
	secure := captureLog(t)
	other := &app{}
	other.logPlaintextWarning(settings.Config{BaseURL: "https://vc.go.mail.ru", SessionID: "sid", SessionSecret: "s"})
	if output := secure.String(); output != "" {
		t.Fatalf("an https endpoint must not warn: %q", output)
	}
	other.logPlaintextWarning(plaintext)
	if output := secure.String(); strings.Count(output, "WARN endpoint") != 1 {
		t.Fatalf("the first plaintext configuration after an https one must warn once: %q", output)
	}

	// No credential source at all means nothing is sent in clear.
	quiet := captureLog(t)
	(&app{}).logPlaintextWarning(settings.Config{BaseURL: "http://voice-test2.example"})
	if output := quiet.String(); output != "" {
		t.Fatalf("a plaintext endpoint without any credential must not warn: %q", output)
	}
}

func TestMediaAuthorizationScopesToVendorOrigin(t *testing.T) {
	const auth = "Bearer session-1"
	origin := vendorOrigin("https://vc.go.mail.ru")
	if got := mediaAuthorization("https://vc.go.mail.ru/stream?stream_id=1", origin, auth); got != auth {
		t.Fatalf("vendor stream authorization = %q, want %q", got, auth)
	}
	if got := mediaAuthorization("https://vc.go.mail.ru:443/stream?stream_id=1", origin, auth); got != auth {
		t.Fatalf("vendor stream authorization with explicit :443 = %q, want %q", got, auth)
	}
	if got := mediaAuthorization("http://vc.go.mail.ru/stream?stream_id=1", origin, auth); got != "" {
		t.Fatalf("plaintext same-host authorization = %q, want empty", got)
	}
	if got := mediaAuthorization("https://vc.go.mail.ru:8443/stream?stream_id=1", origin, auth); got != "" {
		t.Fatalf("different-port authorization = %q, want empty", got)
	}
	if got := mediaAuthorization("https://vc.go.mail.ru/reply.wav", origin, auth); got != "" {
		t.Fatalf("non-stream vendor path authorization = %q, want empty", got)
	}
	if got := mediaAuthorization("https://media.example/stream?stream_id=1", origin, auth); got != "" {
		t.Fatalf("third-party media authorization = %q, want empty", got)
	}
	if got := mediaAuthorization("https://vc.go.mail.ru/stream", nil, auth); got != "" {
		t.Fatalf("nil origin authorization = %q, want empty", got)
	}
}

func TestAuthorizationReadsCurrentProvisionedSession(t *testing.T) {
	client, err := vkclient.New(vkclient.Config{BaseURL: "https://vc.go.mail.ru"})
	if err != nil {
		t.Fatal(err)
	}
	if got := authorization(client); got != "" {
		t.Fatalf("authorization before provisioning = %q, want empty", got)
	}
	client.SetSession(vkclient.Session{SessionID: "session-1", SessionSecret: "secret-1"})
	if got := authorization(client); got != "Bearer secret-1" {
		t.Fatalf("authorization after provisioning = %q", got)
	}
}
