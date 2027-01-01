package device

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"time"

	cadencev2 "capsulad/apps/cadence/internal/proto/cadencev2"
	"capsulad/sdk/capsulad"
)

const emptySchema = `{"type":"object","properties":{},"additionalProperties":false}`
const noArgs = `{"type":"object","additionalProperties":false}`

type Bridge struct {
	client *capsulad.Client
	alarms *Alarms
	urls   urlPlayer
}

func New(client *capsulad.Client) *Bridge { return &Bridge{client: client, alarms: NewAlarms(client)} }

func (b *Bridge) Descriptors() []*cadencev2.Descriptor {
	return []*cadencev2.Descriptor{
		{Id: "audio.output", Version: 1, ConfigSchema: emptySchema, StateSchema: `{"type":"object","properties":{"level":{"type":"integer"},"channels":{"type":"integer"},"maxBitrate":{"type":"integer"}},"required":["level","channels","maxBitrate"]}`, Commands: map[string]string{
			"set_level":    `{"type":"object","properties":{"level":{"type":"integer","minimum":0,"maximum":100},"sessionId":{"type":"string","minLength":1,"maxLength":63}},"required":["level"],"additionalProperties":false}`,
			"change_level": `{"type":"object","properties":{"delta":{"type":"integer","minimum":-100,"maximum":100},"sessionId":{"type":"string","minLength":1,"maxLength":63}},"required":["delta"],"additionalProperties":false}`,
		}},
		{Id: "audio.input", Version: 1, ConfigSchema: emptySchema, StateSchema: `{"type":"object","properties":{"muted":{"type":"boolean"},"wake":{"type":"boolean"}},"required":["muted","wake"],"additionalProperties":false}`},
		{Id: "display.lights", Version: 1, ConfigSchema: `{"type":"object","properties":{"lights":{"type":"boolean"},"clock":{"type":"boolean"}},"additionalProperties":false}`, StateSchema: `{"type":"object","properties":{"lights":{"type":"boolean"},"clock":{"type":"boolean"}},"required":["lights","clock"],"additionalProperties":false}`},
		{Id: "media.player", Version: 1, ConfigSchema: emptySchema, StateSchema: `{"type":"object","properties":{"duckMode":{"enum":["duck"]}},"required":["duckMode"],"additionalProperties":false}`, Commands: map[string]string{"pause": noArgs, "resume": noArgs, "stop": noArgs, "seek": `{"type":"object","properties":{"positionMs":{"type":"integer","minimum":0}},"required":["positionMs"],"additionalProperties":false}`, "next": noArgs, "previous": noArgs}},
		urlDescriptor(),
		b.alarms.Descriptor(),
	}
}

func delta(capability string, value any) *cadencev2.StateDelta {
	raw, _ := json.Marshal(value)
	return &cadencev2.StateDelta{Capability: capability, Json: string(raw)}
}
func audioDeltas(s capsulad.AudioState) []*cadencev2.StateDelta {
	return []*cadencev2.StateDelta{delta("audio.output", map[string]any{"level": int(math.Round(float64(s.MasterVolume) * 100)), "channels": 2, "maxBitrate": 128000}), delta("audio.input", map[string]any{"muted": s.MicrophoneMuted, "wake": s.WakewordEnabled})}
}
func lightsDelta(s capsulad.AssistantLights) *cadencev2.StateDelta {
	return delta("display.lights", map[string]bool{"lights": s.Lights, "clock": s.Clock})
}
func (b *Bridge) States(ctx context.Context) []*cadencev2.StateDelta {
	states := []*cadencev2.StateDelta{delta("media.player", map[string]string{"duckMode": "duck"})}
	if s, e := b.client.AudioState(ctx); e == nil {
		states = append(states, audioDeltas(s)...)
	}
	if s, e := b.client.AssistantLights(ctx); e == nil {
		states = append(states, lightsDelta(s))
	}
	if s, e := b.alarms.State(ctx); e == nil && s != nil {
		states = append(states, s)
	}
	return states
}
func (b *Bridge) Watch(ctx context.Context, send func(*cadencev2.Envelope) error) {
	publish := func(s *cadencev2.StateDelta) {
		_ = send(&cadencev2.Envelope{Body: &cadencev2.Envelope_StateDelta{StateDelta: s}})
	}
	go func() {
		_ = b.client.WatchAudioState(ctx, func(s capsulad.AudioState) {
			for _, d := range audioDeltas(s) {
				publish(d)
			}
		})
	}()
	go func() {
		_ = b.client.WatchAssistantLights(ctx, func(s capsulad.AssistantLights) { publish(lightsDelta(s)) })
	}()
	go b.watchMedia(ctx, send)
	b.alarms.Watch(ctx, publish)
}
func decode(raw string, dst any) bool {
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil {
		return false
	}
	var extra any
	return d.Decode(&extra) == io.EOF
}
func result(cmd *cadencev2.CapabilityCommand, code string, value any) *cadencev2.CommandResult {
	r := &cadencev2.CommandResult{RequestId: cmd.GetRequestId(), Code: code}
	if value != nil {
		raw, _ := json.Marshal(value)
		r.Json = string(raw)
	}
	return r
}
func (b *Bridge) ApplyConfig(ctx context.Context, cs *cadencev2.ConfigSet) *cadencev2.ConfigApplied {
	out := &cadencev2.ConfigApplied{Capability: cs.GetCapability(), Generation: cs.GetGeneration()}
	if len(cs.GetSecrets()) > 0 {
		out.ErrorCode = "invalid"
		return out
	}
	raw := cs.GetJson()
	if raw == "" {
		raw = "{}"
	}
	if cs.GetCapability() == "display.lights" {
		var v struct {
			Lights *bool `json:"lights"`
			Clock  *bool `json:"clock"`
		}
		var fields map[string]json.RawMessage
		if !decode(raw, &v) || !decode(raw, &fields) || fields == nil || string(fields["lights"]) == "null" || string(fields["clock"]) == "null" {
			out.ErrorCode = "invalid"
			return out
		}
		if _, err := b.client.SetAssistantLights(ctx, v.Lights, v.Clock); err != nil {
			out.ErrorCode = "failed"
		}
		return out
	}
	for _, d := range b.Descriptors() {
		if d.Id == cs.GetCapability() {
			var v map[string]json.RawMessage
			if !decode(raw, &v) || v == nil || len(v) != 0 {
				out.ErrorCode = "unsupported"
			}
			return out
		}
	}
	out.ErrorCode = "unknown_capability"
	return out
}
func (b *Bridge) Handle(ctx context.Context, cmd *cadencev2.CapabilityCommand, sessionID, activationID, conversationID string, followUp bool) *cadencev2.CommandResult {
	if cmd == nil {
		return &cadencev2.CommandResult{Code: "invalid"}
	}
	switch cmd.GetCapability() {
	case "audio.output":
		var args struct {
			Level     *int    `json:"level"`
			Delta     *int    `json:"delta"`
			SessionID *string `json:"sessionId"`
		}
		if !decode(cmd.GetJson(), &args) {
			return result(cmd, "invalid", nil)
		}
		var key string
		var val int
		switch cmd.GetName() {
		case "set_level":
			if args.Level == nil || args.Delta != nil || *args.Level < 0 || *args.Level > 100 {
				return result(cmd, "invalid", nil)
			}
			key = "setVolume"
			val = *args.Level
		case "change_level":
			if args.Delta == nil || args.Level != nil || *args.Delta < -100 || *args.Delta > 100 {
				return result(cmd, "invalid", nil)
			}
			key = "adjustVolume"
			val = *args.Delta
		default:
			return result(cmd, "unsupported", nil)
		}
		if args.SessionID == nil || *args.SessionID == "" || len(*args.SessionID) > 63 || *args.SessionID != sessionID || activationID == "" || conversationID == "" {
			return result(cmd, "wake_required", nil)
		}
		var state capsulad.AudioState
		if err := b.client.CallJSON(ctx, "", "capsulad.framework.v1.AssistantService", "ControlSpeaker", map[string]any{"conversationId": conversationID, key: float64(val) / 100}, &state, 5*time.Second); err != nil {
			return result(cmd, "refused", nil)
		}
		return result(cmd, "", map[string]int{"level": int(math.Round(float64(state.MasterVolume) * 100))})
	case "alarms":
		var raw map[string]json.RawMessage
		if !decode(cmd.GetJson(), &raw) || raw == nil {
			return result(cmd, "invalid", nil)
		}
		var id string
		sessionRaw, supplied := raw["sessionId"]
		if supplied && (json.Unmarshal(sessionRaw, &id) != nil || id == "" || len(id) > 63) {
			return result(cmd, "invalid", nil)
		}
		requiresSession := cmd.GetName() == "set_alarm" || cmd.GetName() == "cancel_alarm"
		if cmd.GetName() == "set_reminder" {
			_, requiresSession = raw["level"]
		}
		if (requiresSession || (supplied && cmd.GetName() != "snooze" && cmd.GetName() != "stop_ring")) && (id == "" || id != sessionID || activationID == "") {
			return result(cmd, "wake_required", nil)
		}
		if followUp && (cmd.GetName() == "set_alarm" || (cmd.GetName() == "set_reminder" && requiresSession)) {
			return result(cmd, "follow_up", nil)
		}
		return b.alarms.Handle(ctx, cmd)
	case "media.player":
		return b.handleMedia(ctx, cmd)
	default:
		return result(cmd, "unsupported", nil)
	}
}
