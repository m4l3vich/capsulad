// Package protocol is the OpenCapsule v1 device stream: JSON text messages on
// the websocket control channel and raw PCM binary frames for audio.
package protocol

import (
	"encoding/json"
	"fmt"
)

// Version is the only wire protocol this app speaks.
const Version = 1

// Type discriminates the payload of a Message.
type Type string

const (
	TypeHello         Type = "hello"
	TypeReady         Type = "ready"
	TypeTurnStart     Type = "turn_start"
	TypeTurnEnd       Type = "turn_end"
	TypeTurnCancel    Type = "turn_cancel"
	TypeListenEnd     Type = "listen_end"
	TypeTranscript    Type = "transcript"
	TypeCommand       Type = "command"
	TypeCommandResult Type = "command_result"
	TypeInterrupted   Type = "interrupted"
	TypeTurnComplete  Type = "turn_complete"
	TypeError         Type = "error"
	TypeRemoteTurn    Type = "remote_turn"
	TypeAnnounce      Type = "announce"
	TypeAlarms        Type = "alarms"
	TypePlugin        Type = "plugin"
)

// FeaturePlugins identifies plugin-to-plugin message support. The app does
// not advertise it because it does not handle those messages.
const FeaturePlugins = "plugins"

// Encoding is a raw PCM encoding. The protocol only defines LINEAR16 for the
// device path in this app.
type Encoding string

// EncodingLinear16 is signed 16-bit little-endian PCM.
const EncodingLinear16 Encoding = "LINEAR16"

// AudioFormat describes a raw PCM stream.
type AudioFormat struct {
	Encoding        Encoding `json:"encoding"`
	SampleRateHertz int      `json:"sample_rate_hertz"`
	Channels        int      `json:"channels"`
}

// DeviceInputFormat is the microphone format this app sends.
var DeviceInputFormat = AudioFormat{Encoding: EncodingLinear16, SampleRateHertz: 16000, Channels: 1}

// Validate reports whether this app can carry the format, directly or through
// rate and channel adaptation.
func (f AudioFormat) Validate() error {
	if f.Encoding != EncodingLinear16 {
		return fmt.Errorf("unsupported encoding %q; only LINEAR16 is supported", f.Encoding)
	}
	if f.SampleRateHertz < 7350 || f.SampleRateHertz > 192000 {
		return fmt.Errorf("unsupported sample rate %d Hz; supported range is 7350 to 192000 Hz", f.SampleRateHertz)
	}
	if f.Channels < 1 || f.Channels > 32 {
		return fmt.Errorf("unsupported channel count %d; supported range is 1 to 32", f.Channels)
	}
	return nil
}

// BytesPerSecond is the byte rate of a 16-bit stream.
func (f AudioFormat) BytesPerSecond() int {
	return f.SampleRateHertz * f.Channels * 2
}

// Hello identifies the device and the actions it can execute.
type Hello struct {
	ProtocolVersion int         `json:"protocol_version"`
	DeviceID        string      `json:"device_id"`
	InputFormat     AudioFormat `json:"input_format"`
	Capabilities    []string    `json:"capabilities"`
	Language        string      `json:"language,omitempty"`
	Location        string      `json:"location,omitempty"`
	TimeZone        string      `json:"timezone,omitempty"`
	Features        []string    `json:"features,omitempty"`
	// PluginTools are the functions of the built-in plugin bridge. The server
	// offers them to the model; a call arrives as a Command whose Action is
	// the tool name.
	PluginTools  []PluginTool `json:"plugin_tools,omitempty"`
	AgentVersion string       `json:"agent_version,omitempty"`
}

// PluginTool is one function announced in the hello.
type PluginTool struct {
	Plugin      string        `json:"plugin"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Params      []PluginParam `json:"params,omitempty"`
}

// PluginParam is an argument of a PluginTool. The server accepts string,
// integer, number and boolean types.
type PluginParam struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Minimum     *float64 `json:"minimum,omitempty"`
	Maximum     *float64 `json:"maximum,omitempty"`
}

// PluginMessage carries data between the two halves of a plugin. The built-in
// bridge has no server half; it decodes the frame so the advertised plugin
// feature is wire-complete, and ignores data it has no handler for.
type PluginMessage struct {
	Plugin string          `json:"plugin"`
	Data   json.RawMessage `json:"data"`
}

// Ready is the server's acceptance of Hello.
type Ready struct {
	SessionID    string      `json:"session_id"`
	OutputFormat AudioFormat `json:"output_format"`
	ServerVAD    bool        `json:"server_vad,omitempty"`
}

// TranscriptRole identifies the author of a transcript fragment.
type TranscriptRole string

const (
	RoleUser  TranscriptRole = "user"
	RoleModel TranscriptRole = "model"
)

// Transcript is a piece of recognized or generated text.
type Transcript struct {
	Role  TranscriptRole `json:"role"`
	Text  string         `json:"text"`
	Final bool           `json:"final,omitempty"`
}

// Command asks the device to execute an action. Args is schema-less JSON.
type Command struct {
	ID     string         `json:"id"`
	Action string         `json:"action"`
	Args   map[string]any `json:"args,omitempty"`
}

// String returns a named string argument.
func (c *Command) String(key string) (string, bool) {
	if c == nil || c.Args == nil {
		return "", false
	}
	value, ok := c.Args[key].(string)
	return value, ok
}

// CommandResult answers a Command.
type CommandResult struct {
	ID    string         `json:"id"`
	OK    bool           `json:"ok"`
	Data  map[string]any `json:"data,omitempty"`
	Error string         `json:"error,omitempty"`
}

// Error is a non-fatal server error.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Announce describes a server-originated spoken notification or question.
type Announce struct {
	Text   string `json:"text,omitempty"`
	Listen bool   `json:"listen,omitempty"`
}

// Alarms replaces the complete list of upcoming rings.
type Alarms struct {
	Rings []AlarmRing `json:"rings"`
}

func (a *Alarms) UnmarshalJSON(data []byte) error {
	var fields struct {
		Rings json.RawMessage `json:"rings"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields.Rings == nil {
		return fmt.Errorf("alarm snapshot is missing rings")
	}
	// A nil Go slice is serialized as null by upstream, meaning no rings.
	return json.Unmarshal(fields.Rings, &a.Rings)
}

// AlarmRing is one occurrence; a repeating alarm can have multiple rings.
type AlarmRing struct {
	AlarmID string `json:"alarm_id"`
	InMS    int64  `json:"in_ms"`
	Label   string `json:"label,omitempty"`
	Music   string `json:"music,omitempty"`
	Volume  int    `json:"volume,omitempty"`
}

func (r *AlarmRing) UnmarshalJSON(data []byte) error {
	type fields AlarmRing
	decoded := struct {
		*fields
		InMS *int64 `json:"in_ms"`
	}{fields: (*fields)(r)}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.InMS == nil {
		return fmt.Errorf("alarm ring requires an integer in_ms")
	}
	r.InMS = *decoded.InMS
	return nil
}

func (a *Alarms) validate() error {
	const horizonMS = 30 * 24 * 60 * 60 * 1000
	if len(a.Rings) > 256 {
		return fmt.Errorf("too many alarm rings")
	}
	for i, r := range a.Rings {
		if len(r.AlarmID) == 0 || len(r.AlarmID) > 256 || len(r.Label) > 1024 ||
			len(r.Music) > 1024 || r.InMS < -120_000 || r.InMS > horizonMS ||
			r.Volume < 0 || r.Volume > 100 {
			return fmt.Errorf("invalid alarm ring at index %d", i)
		}
	}
	return nil
}

// Message is the envelope of every JSON text frame. Exactly one payload
// matching Type is expected to be set.
type Message struct {
	Type    Type   `json:"type"`
	TurnID  string `json:"turn_id,omitempty"`
	ReplyTo string `json:"reply_to,omitempty"`

	Hello         *Hello         `json:"hello,omitempty"`
	Ready         *Ready         `json:"ready,omitempty"`
	Transcript    *Transcript    `json:"transcript,omitempty"`
	Command       *Command       `json:"command,omitempty"`
	CommandResult *CommandResult `json:"command_result,omitempty"`
	Error         *Error         `json:"error,omitempty"`
	Announce      *Announce      `json:"announce,omitempty"`
	Alarms        *Alarms        `json:"alarms,omitempty"`
	Plugin        *PluginMessage `json:"plugin,omitempty"`
}

// Validate checks that the payload matches the message type.
func (m *Message) Validate() error {
	if m == nil {
		return fmt.Errorf("nil message")
	}
	var ok bool
	switch m.Type {
	case TypeHello:
		ok = m.Hello != nil
	case TypeReady:
		ok = m.Ready != nil
	case TypeTranscript:
		ok = m.Transcript != nil
	case TypeCommand:
		ok = m.Command != nil && m.Command.ID != "" && m.Command.Action != ""
	case TypeCommandResult:
		ok = m.CommandResult != nil && m.CommandResult.ID != ""
	case TypeError:
		ok = m.Error != nil
	case TypeRemoteTurn:
		ok = m.TurnID != ""
	case TypeAnnounce:
		ok = m.TurnID != "" && m.Announce != nil
	case TypeAlarms:
		if m.Alarms != nil {
			return m.Alarms.validate()
		}
	case TypePlugin:
		ok = m.Plugin != nil && m.Plugin.Plugin != ""
	case TypeTurnStart, TypeTurnEnd, TypeTurnCancel, TypeListenEnd, TypeInterrupted, TypeTurnComplete:
		ok = true
	default:
		return fmt.Errorf("unknown message type %q", m.Type)
	}
	if !ok {
		return fmt.Errorf("message of type %q has no payload", m.Type)
	}
	return nil
}

// Encode marshals and validates one message.
func Encode(m *Message) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	payload, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", m.Type, err)
	}
	return payload, nil
}

// Decode parses and validates one text frame.
func Decode(payload []byte) (*Message, error) {
	var message Message
	if err := json.Unmarshal(payload, &message); err != nil {
		return nil, fmt.Errorf("decode message: %w", err)
	}
	if err := message.Validate(); err != nil {
		return nil, err
	}
	return &message, nil
}
