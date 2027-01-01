package device

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/sdk/capsulad"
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
