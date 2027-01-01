package vkclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// The gRPC Phrase/Speech stream ends with SpeechResponseFinish.result and no
// commands; the vendor's asynchronously-fetched phrase result carries them.
// The shipped agent's phrase_result_getter.cpp follows the same path: a
// GET /phrase/result with phrase_id, device_id, session_id and
// capabilities_hex, then a GET /stream?stream_id=... for the TTS body.
const (
	phraseResultPath    = "/phrase/result"
	phraseStreamPath    = "/stream"
	phraseResultTimeout = 10 * time.Second
	phraseResultMaxBody = 1 << 20
)

// phraseResultEnvelope is the subset of GET /phrase/result this app acts on.
type phraseResultEnvelope struct {
	Result *struct {
		Commands json.RawMessage `json:"commands"`
	} `json:"result"`
}

// phraseResultCommand is one JSON command. The result endpoint's command
// vocabulary is the same family as the protobuf CommandAny payloads, but the
// TTS command identifies its body by stream_id rather than by a URL.
type phraseResultCommand struct {
	Type         string          `json:"type"`
	Text         string          `json:"text"`
	URL          string          `json:"url"`
	StreamID     string          `json:"stream_id"`
	Event        string          `json:"event"`
	CallbackData json.RawMessage `json:"callback_data"`
	URLs         []string        `json:"urls"`
}

// Result retrieves the commands the service stored for the phrase the gRPC
// stream just finished. The turn calls it after receiving the terminal finish
// and gives it its own deadline, so a slow result fetch cannot be mistaken for
// a missing terminal frame. It is idempotent.
func (s *Speech) Result(ctx context.Context) ([]*Event, error) {
	s.mu.Lock()
	if s.client == nil || s.phraseID == "" || s.resultFetched {
		s.mu.Unlock()
		return nil, nil
	}
	s.resultFetched = true
	phraseID := s.phraseID
	s.mu.Unlock()
	commands, err := s.client.phraseCommands(ctx, phraseID, CapabilitiesHex(s.opts.CapabilitiesJSON), "")
	if err != nil || len(commands) == 0 {
		return nil, err
	}
	var events []*Event
	for i := len(commands) - 1; i >= 0; i-- {
		if commands[i].Kind == CommandShowText && commands[i].Text != "" {
			events = append(events, &Event{Kind: EventTextSoFar, Text: commands[i].Text})
			break
		}
	}
	return append(events, &Event{Kind: EventCommands, Commands: commands}), nil
}

// PlaylistCommands fetches a lazy result or a continuation page. Only the
// regular phrase result includes capabilities; page tokens go in the POST body.
func (c *Client) PlaylistCommands(ctx context.Context, phraseID, token string) ([]Command, error) {
	if phraseID == "" {
		return nil, errors.New("missing playlist phrase id")
	}
	return c.phraseCommands(ctx, phraseID, "", token)
}

func (c *Client) phraseCommands(ctx context.Context, phraseID, capabilities, token string) ([]Command, error) {
	session := c.Session()
	endpoint := *c.base
	endpoint.Path = phraseResultPath
	query := url.Values{"phrase_id": {phraseID}, "device_id": {c.cfg.DeviceID}, "session_id": {session.SessionID}}
	if capabilities != "" {
		query.Set("capabilities_hex", capabilities)
	}
	endpoint.RawQuery = query.Encode()
	req := HTTPRequest{Method: "GET", Header: map[string]string{"Accept": "application/json", "Authorization": bearer(session.SessionSecret)}, NoRedirects: true}
	if token != "" {
		endpoint.Path = "/phrase/commands"
		req.Method = "POST"
		req.Header["Content-Type"] = "application/json"
		req.Body, _ = json.Marshal(map[string]string{"page_token": token})
	}
	req.URL = endpoint.String()
	response, err := c.transport.Do(ctx, req, phraseResultTimeout)
	if err != nil {
		return nil, errors.New("the phrase result request failed")
	}
	switch response.StatusCode {
	case 401:
		return nil, &StatusError{Op: "phrase result", Code: CodeUnauthenticated}
	case 403:
		return nil, &StatusError{Op: "phrase result", Code: CodePermissionDenied}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, fmt.Errorf("the phrase result request returned HTTP %d", response.StatusCode)
	}
	if len(response.Body) > phraseResultMaxBody {
		return nil, fmt.Errorf("the phrase result exceeds %d MiB", phraseResultMaxBody>>20)
	}
	var decoded phraseResultEnvelope
	if json.Unmarshal(response.Body, &decoded) != nil {
		return nil, errors.New("the phrase result is not valid JSON")
	}
	if decoded.Result == nil || len(decoded.Result.Commands) == 0 {
		return nil, nil
	}
	commands, err := c.DecodeCommands(decoded.Result.Commands)
	for i := range commands {
		commands[i].PhraseID = phraseID
	}
	return commands, err
}

// CapabilitiesHex is the raw token the result and control endpoints expect. The init field
// is JSON; the result endpoint takes the same token under its own query key.
// An operator-provided payload without that key falls back to the model default
// rather than sending an empty capability string.
func CapabilitiesHex(raw []byte) string {
	var payload struct {
		CapabilitiesHex string `json:"capabilities_hex"`
	}
	if json.Unmarshal(raw, &payload) == nil && payload.CapabilitiesHex != "" {
		return payload.CapabilitiesHex
	}
	return DefaultCapabilitiesHex
}

// streamURL turns a TTS command's stream_id into the body URL the media fetcher
// downloads. The vendor's media_fetcher identifies the body the same way.
func (c *Client) streamURL(streamID string) string {
	endpoint := *c.base
	endpoint.Path = phraseStreamPath
	query := url.Values{}
	query.Set("stream_id", streamID)
	endpoint.RawQuery = query.Encode()
	return endpoint.String()
}

// DecodeCommands keeps the original object for device-specific payloads. Control
// pushes, event replies and phrase results use the same command vocabulary.
func (c *Client) DecodeCommands(raw json.RawMessage) ([]Command, error) {
	var objects []json.RawMessage
	if json.Unmarshal(raw, &objects) != nil || len(objects) > 256 {
		return nil, errors.New("invalid phrase command array")
	}
	commands := make([]Command, 0, len(objects))
	for _, object := range objects {
		var command phraseResultCommand
		if json.Unmarshal(object, &command) != nil || command.Type == "" {
			return nil, errors.New("invalid phrase command")
		}
		mapped := Command{TypeURL: command.Type, Payload: object}
		if len(command.CallbackData) > 0 && string(command.CallbackData) != "null" {
			if command.CallbackData[0] == '"' {
				var value string
				if json.Unmarshal(command.CallbackData, &value) != nil {
					return nil, errors.New("invalid callback")
				}
				mapped.CallbackData = []byte(value)
			} else {
				mapped.CallbackData = command.CallbackData
			}
		}
		switch strings.ToLower(command.Type) {
		case "text", "show_text":
			mapped.Kind = CommandShowText
			mapped.Text = command.Text
		case "tts":
			mapped.Kind = CommandPlayURL
			mapped.Text = command.Text
			if command.StreamID != "" {
				mapped.URL = c.streamURL(command.StreamID)
			} else {
				mapped.URL = command.URL
			}
		case "play_url":
			mapped.Kind = CommandPlayURL
			mapped.URL = command.URL
		case "play_urls_preload":
			mapped.Kind = CommandPlayURLsPreload
			mapped.URL = command.URL
			mapped.URLs = command.URLs
		case "bg_music":
			mapped.Kind = CommandBgMusic
			mapped.URL = command.URL
		case "bg_music_preload":
			mapped.Kind = CommandBgMusicPreload
			mapped.URL = command.URL
			mapped.URLs = command.URLs
		case "send_event", "send_event_data":
			mapped.Kind = CommandSendEvent
			mapped.Event = command.Event
		case "listen":
			mapped.Kind = CommandListen
		case "volume_control", "timer", "set_timers_table", "reminder", "reminder_cancel", "reminder_stop_ringing",
			"general_settings_v1", "alarms_settings_v1", "alarm_music_settings_v1", "night_mode_settings_v1", "night_light_settings_v1",
			"led_animation", "led_digits_animation", "bluetooth_pair", "enter_flowmode":
			mapped.Kind = CommandDevice
		case "media":
			mapped.Kind, mapped.Media, mapped.URL = CommandDevice, true, command.URL
		case "playlist", "pause_control", "resume_control", "stop_control", "next_control", "previous_control", "repeat_control",
			"repeat_playlist_control", "go_to_track_in_playlist_control", "rewind_control", "shuffle_control", "vk_lazy_playlist":
			mapped.Kind, mapped.Media = CommandDevice, true
		default:
			mapped.Kind = CommandUnknown
		}
		commands = append(commands, mapped)
	}
	return commands, nil
}
