package vkclient

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"time"

	"capsulad/apps/marusia/internal/vkproto/clientpb"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/websocket"
)

type controlSocket interface {
	ReadMessage(context.Context) (websocket.Opcode, []byte, error)
	WriteBinary(context.Context, []byte) error
	CloseNow() error
}

type controlDialer interface {
	openControl(context.Context, *url.URL, string) (controlSocket, error)
}

func (t *sdkTransport) openControl(ctx context.Context, endpoint *url.URL, secret string) (controlSocket, error) {
	port := endpoint.Port()
	if port == "" {
		if endpoint.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return nil, errors.New("vkclient: invalid control port")
	}
	t.mu.Lock()
	closed := t.closed
	ca := append([]byte(nil), t.caPEM...)
	t.mu.Unlock()
	if closed {
		return nil, ErrClosed
	}
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := capsulad.OpenTCP(dialCtx, capsulad.FromEnv(), endpoint.Hostname(), uint16(n), capsulad.TCPOptions{
		TLS: endpoint.Scheme == "https", Roots: "system", CAPEM: ca, ServerName: endpoint.Hostname(),
	})
	if err != nil {
		return nil, errors.New("vkclient: control connection failed")
	}
	conn, err := websocket.Dial(dialCtx, stream, websocket.Options{Host: endpoint.Host, Path: endpoint.RequestURI(), Token: secret})
	if err != nil {
		if errors.Is(err, websocket.ErrUnauthorized) {
			return nil, &StatusError{Op: "control", Code: CodeUnauthenticated}
		}
		return nil, errors.New("vkclient: control handshake failed")
	}
	return conn, nil
}

func (c *Client) WatchControl(ctx context.Context, capabilitiesHex string, connected func(context.Context), handle func(context.Context, Command) error) error {
	if handle == nil {
		return errors.New("vkclient: nil control handler")
	}
	dialer, ok := c.transport.(controlDialer)
	if !ok {
		return errors.New("vkclient: transport does not support control connections")
	}
	session := c.Session()
	endpoint := *c.base
	endpoint.Path = "/connect"
	query := url.Values{"session_id": {session.SessionID}, "device_id": {c.cfg.DeviceID}, "capabilities_hex": {capabilitiesHex}}
	if c.cfg.ClientVersion != "" {
		query.Set("device_ver", c.cfg.ClientVersion)
	}
	endpoint.RawQuery = query.Encode()
	conn, err := dialer.openControl(ctx, &endpoint, session.SessionSecret)
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	if connected != nil {
		link, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); connected(link) }()
		defer func() { cancel(); <-done }()
	}
	for {
		op, frame, err := conn.ReadMessage(ctx)
		if err != nil {
			return err
		}
		if op != websocket.OpBinary || len(frame) < 32 {
			return errors.New("vkclient: invalid control frame")
		}
		code := binary.BigEndian.Uint32(frame[:4])
		messageLen := uint64(binary.BigEndian.Uint32(frame[4:8]))
		dataLen := uint64(binary.BigEndian.Uint32(frame[8:12]))
		if messageLen+dataLen != uint64(len(frame)-32) {
			return errors.New("vkclient: invalid control frame length")
		}
		var processErr error
		if code == 10 {
			var body struct {
				Controls json.RawMessage `json:"controls"`
				Commands json.RawMessage `json:"commands"`
			}
			if err := json.Unmarshal(frame[32:], &body); err != nil {
				processErr = errors.New("vkclient: invalid control JSON")
			} else {
				for _, raw := range []json.RawMessage{body.Controls, body.Commands} {
					if len(raw) == 0 || string(raw) == "null" {
						continue
					}
					commands, err := c.DecodeCommands(raw)
					if err != nil {
						processErr = err
						break
					}
					for _, command := range commands {
						if err := handle(ctx, command); err != nil {
							processErr = err
							break
						}
					}
					if processErr != nil {
						break
					}
				}
			}
		} else {
			processErr = fmt.Errorf("vkclient: unsupported control message code %d", code)
		}
		ack := make([]byte, 32)
		if processErr == nil {
			binary.BigEndian.PutUint32(ack, 1)
		} else {
			binary.BigEndian.PutUint32(ack, 2)
		}
		copy(ack[16:], frame[16:32])
		if err := conn.WriteBinary(ctx, ack); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// SendEvent posts an event using the same snapshot as the voice turn.
func (c *Client) SendEvent(ctx context.Context, command Command, opts SpeechOptions) ([]Command, error) {
	if command.Event == "" {
		return nil, errors.New("vkclient: event name is empty")
	}
	session := c.Session()
	endpoint := *c.base
	endpoint.Path = "/phrase/create/event"
	query := url.Values{
		"device_id":        {c.cfg.DeviceID},
		"event":            {command.Event},
		"capabilities_hex": {CapabilitiesHex(opts.CapabilitiesJSON)},
		"safe_mode":        {"0"},
	}
	if session.SessionID != "" {
		query.Set("session_id", session.SessionID)
	}
	if c.cfg.ClientVersion != "" {
		query.Set("device_ver", c.cfg.ClientVersion)
	}
	if c.cfg.Latitude != "" && c.cfg.Longitude != "" {
		query.Set("lat", c.cfg.Latitude)
		query.Set("lon", c.cfg.Longitude)
	}
	endpoint.RawQuery = query.Encode()
	body := map[string]any{}
	if len(command.CallbackData) != 0 {
		body["callback_data"] = string(command.CallbackData)
	}
	if opts.State != nil {
		state := opts.State
		clientState := map[string]any{
			"mic_on":                 state.MicOn,
			"demo_mode":              state.DemoMode,
			"stereo_connected":       state.StereoConnected,
			"volume":                 int(math.Round(float64(state.Volume) * 100)),
			"has_unread_vk_messages": state.HasUnreadVkMessages,
			"clock_brightness":       state.ClockBrightness,
		}
		if state.PhraseExecuting != nil {
			executing := state.PhraseExecuting
			commandType := ""
			if executing.CurrentCommandType == clientpb.PhraseExecuting_COMMAND_TYPE_TTS {
				commandType = "tts"
			}
			clientState["phrase_executing"] = map[string]any{
				"phrase_id":            executing.PhraseId,
				"current_command_type": commandType,
				"commands_executed":    executing.CommandsExecuted,
				"commands_left":        executing.CommandsLeft,
			}
		}
		if len(state.Notifications) != 0 {
			notifications := make([]json.RawMessage, 0, len(state.Notifications))
			for _, notification := range state.Notifications {
				if notification != nil && json.Valid(notification.Json) {
					notifications = append(notifications, notification.Json)
				}
			}
			if len(notifications) != 0 {
				clientState["notifications"] = notifications
			}
		}
		body["client_state"] = clientState
	}
	if opts.Player != nil && opts.Player.PlaybackInfo != nil {
		info := opts.Player.PlaybackInfo
		if info.Runner != nil || info.TrackMeta != nil {
			player := map[string]any{}
			if info.MediaState == clientpb.MediaState_MEDIA_STATE_PLAY {
				player["state"] = "PLAY"
			} else {
				player["state"] = "PAUSE"
			}
			if meta := info.TrackMeta; meta != nil {
				player["artist"], player["album"], player["title"], player["genre"] = meta.Artist, meta.Album, meta.Title, meta.Genre
				if meta.Duration != nil {
					player["duration"] = meta.Duration.Value
				}
			}
			if seek := info.SeekableTrackState; seek != nil {
				player["elapsed"] = seek.Elapsed
				if seek.Duration != nil {
					player["duration"] = seek.Duration.Value
				}
			}
			if opts.Player.Volume != nil {
				player["volume"] = opts.Player.Volume.Value
			}
			body["player_data"] = player
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, errors.New("vkclient: cannot encode event")
	}
	response, err := c.transport.Do(ctx, HTTPRequest{
		Method: "POST", URL: endpoint.String(), Body: payload, NoRedirects: true,
		Header: map[string]string{
			"Accept": "application/json", "Content-Type": "application/json",
			"Authorization": bearer(session.SessionSecret),
		},
	}, phraseResultTimeout)
	if err != nil {
		return nil, errors.New("vkclient: event request failed")
	}
	if response.StatusCode == 401 {
		return nil, &StatusError{Op: "event", Code: CodeUnauthenticated}
	}
	if response.StatusCode == 403 {
		return nil, &StatusError{Op: "event", Code: CodePermissionDenied}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("vkclient: event request returned HTTP %d", response.StatusCode)
	}
	if len(response.Body) > phraseResultMaxBody {
		return nil, errors.New("vkclient: event response is too large")
	}
	var decoded struct {
		Result *struct {
			PhraseResult *struct {
				Controls json.RawMessage `json:"controls"`
				Commands json.RawMessage `json:"commands"`
			} `json:"phrase_result"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body, &decoded); err != nil || decoded.Result == nil || decoded.Result.PhraseResult == nil {
		return nil, errors.New("vkclient: invalid event response")
	}
	var commands []Command
	for _, raw := range []json.RawMessage{decoded.Result.PhraseResult.Controls, decoded.Result.PhraseResult.Commands} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		part, err := c.DecodeCommands(raw)
		if err != nil {
			return nil, err
		}
		commands = append(commands, part...)
	}
	return commands, nil
}
