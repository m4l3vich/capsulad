package vkclient

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"capsulad/apps/marusia/internal/vkproto/clientpb"
	"capsulad/sdk/websocket"
)

type controlTestTransport struct {
	Transport
	socket   *controlTestSocket
	endpoint *url.URL
	secret   string
	request  HTTPRequest
	response *HTTPResponse
}

func (t *controlTestTransport) Do(_ context.Context, req HTTPRequest, _ time.Duration) (*HTTPResponse, error) {
	t.request = req
	return t.response, nil
}

func (t *controlTestTransport) openControl(_ context.Context, endpoint *url.URL, secret string) (controlSocket, error) {
	t.endpoint = endpoint
	t.secret = secret
	return t.socket, nil
}

type controlTestSocket struct {
	frames [][]byte
	writes [][]byte
	closed bool
}

func (s *controlTestSocket) ReadMessage(context.Context) (websocket.Opcode, []byte, error) {
	if len(s.frames) == 0 {
		return 0, nil, errors.New("end")
	}
	frame := s.frames[0]
	s.frames = s.frames[1:]
	return websocket.OpBinary, frame, nil
}

func (s *controlTestSocket) WriteBinary(_ context.Context, frame []byte) error {
	s.writes = append(s.writes, append([]byte(nil), frame...))
	return nil
}

func (s *controlTestSocket) CloseNow() error { s.closed = true; return nil }

func controlTestFrame(code uint32, body string) []byte {
	frame := make([]byte, 32+len(body))
	binary.BigEndian.PutUint32(frame, code)
	binary.BigEndian.PutUint32(frame[8:], uint32(len(body)))
	copy(frame[16:32], "0123456789abcdef")
	copy(frame[32:], body)
	return frame
}

func TestWatchControlRequestAndAcknowledgement(t *testing.T) {
	socket := &controlTestSocket{frames: [][]byte{controlTestFrame(10, `{"commands":[]}`)}}
	transport := &controlTestTransport{socket: socket}
	client, err := New(Config{BaseURL: "https://example.test", DeviceID: "device", Session: Session{SessionID: "session", SessionSecret: "secret"}, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	started := false
	err = client.WatchControl(context.Background(), "aabb", func(ctx context.Context) { started = true; <-ctx.Done() }, func(context.Context, Command) error { t.Fatal("unexpected command"); return nil })
	if !started {
		t.Fatal("no refresh on connection")
	}
	if err == nil || err.Error() != "end" {
		t.Fatalf("unexpected result: %v", err)
	}
	if !socket.closed {
		t.Fatal("connection not closed")
	}
	query := transport.endpoint.Query()
	if transport.endpoint.Path != "/connect" || query.Get("session_id") != "session" || query.Get("device_id") != "device" || query.Get("capabilities_hex") != "aabb" || query.Get("device_ver") != defaultClientVersion || transport.secret != "secret" {
		t.Fatal("incorrect control request")
	}
	if len(socket.writes) != 1 || binary.BigEndian.Uint32(socket.writes[0]) != 1 || string(socket.writes[0][16:]) != "0123456789abcdef" {
		t.Fatal("incorrect acknowledgement")
	}
}

func TestStockDeviceSettings(t *testing.T) {
	transport := &controlTestTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte(`{"qid":"opaque","result":[{"enabled":true,"revision":42}]}`)}}
	client, err := New(Config{BaseURL: "https://example.test", DeviceID: ":c:d:mini:example", Session: Session{SessionID: "sid", SessionSecret: "secret"}, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := client.DeviceSettings(context.Background(), "night_mode")
	if err != nil || len(rows) != 1 || string(rows[0]) != `{"enabled":true,"revision":42}` {
		t.Fatalf("settings: %s %v", rows, err)
	}
	req := transport.request
	u, err := url.Parse(req.URL)
	if err != nil || u.Path != "/device/settings/v1/:c:d:mini:example/night_mode" || u.Query().Get("device_id") != ":c:d:mini:example" || u.Query().Get("device_ver") != "44.91" || u.Query().Get("session_id") != "sid" || req.Header["Authorization"] != "Bearer secret" || !req.NoRedirects || req.Method != "GET" {
		t.Fatal("incorrect stock settings request")
	}
	for _, bad := range []string{`{}`, `{"result":null}`, `{"error":{"code":3},"result":[]}`, `{"result":[null]}`} {
		transport.response.Body = []byte(bad)
		if _, err := client.DeviceSettings(context.Background(), "alarms"); err == nil {
			t.Fatalf("accepted %s as alarm snapshot", bad)
		}
	}
	transport.response.Body = []byte(`{"result":[]}`)
	if rows, err := client.DeviceSettings(context.Background(), "alarms"); err != nil || rows == nil || len(rows) != 0 {
		t.Fatal("valid clear rejected")
	}
	transport.response.StatusCode = 401
	if _, err := client.DeviceSettings(context.Background(), "general"); !IsCode(err, CodeUnauthenticated) {
		t.Fatalf("auth: %v", err)
	}
}

func TestSendEventStockEnvelope(t *testing.T) {
	transport := &controlTestTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte(`{"result":{"phrase_id":"id","phrase_result":{"controls":[],"commands":[{"type":"text","text":"hello"}]}}}`)}}
	client, err := New(Config{BaseURL: "https://example.test", DeviceID: "device", Session: Session{SessionID: "session", SessionSecret: "secret"}, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	opts := SpeechOptions{CapabilitiesJSON: []byte(`{"capabilities_hex":"aabb"}`), State: &clientpb.PlatformSpecific_Capsula{MicOn: true, Volume: 0.42, ClockBrightness: 30}}
	opts.State.PhraseExecuting = &clientpb.PhraseExecuting{PhraseId: "current", CommandsExecuted: 1, CommandsLeft: 2}
	opts.Player = &clientpb.PlayerData{PlaybackInfo: &clientpb.PlayerPlaybackInfo{MediaState: clientpb.MediaState_MEDIA_STATE_PLAY, TrackMeta: &clientpb.PlayerTrackMeta{Title: "Other app"}}}
	commands, err := client.SendEvent(context.Background(), Command{Event: "next", CallbackData: []byte("token")}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0].Text != "hello" {
		t.Fatalf("unexpected commands: %+v", commands)
	}
	req := transport.request
	u, err := url.Parse(req.URL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if req.Method != "POST" || !req.NoRedirects || u.Path != "/phrase/create/event" || q.Get("event") != "next" || q.Get("capabilities_hex") != "aabb" || q.Get("session_id") != "session" || q.Get("device_id") != "device" || req.Header["Authorization"] != "Bearer secret" {
		t.Fatal("incorrect event request")
	}
	var body struct {
		CallbackData string                        `json:"callback_data"`
		Player       struct{ Title, State string } `json:"player_data"`
		ClientState  struct {
			Phrase struct {
				ID   string `json:"phrase_id"`
				Left int    `json:"commands_left"`
			} `json:"phrase_executing"`
			MicOn      bool `json:"mic_on"`
			Volume     int  `json:"volume"`
			Brightness int  `json:"clock_brightness"`
		} `json:"client_state"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || body.CallbackData != "token" || !body.ClientState.MicOn || body.ClientState.Volume != 42 || body.ClientState.Brightness != 30 {
		t.Fatalf("incorrect body: %s", req.Body)
	}
	if body.Player.Title != "Other app" || body.Player.State != "PLAY" || body.ClientState.Phrase.ID != "current" || body.ClientState.Phrase.Left != 2 {
		t.Fatalf("missing media or progress: %s", req.Body)
	}
}

func TestResolveAlarmMusicStockEnvelope(t *testing.T) {
	transport := &controlTestTransport{response: &HTTPResponse{StatusCode: 200, Body: []byte(`{"result":{"phrase_result":{"commands":[{"type":"alarm_media_url","url":"https://media.example/track?token=private"}]}}}`)}}
	client, err := New(Config{BaseURL: "https://example.test", DeviceID: "device", Session: Session{SessionID: "session", SessionSecret: "secret"}, Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.ResolveAlarmMusic(context.Background(), "ringtone", []byte(`{"capabilities_hex":"aabb"}`))
	if err != nil || got != "https://media.example/track?token=private" {
		t.Fatalf("unexpected result %q: %v", got, err)
	}
	req := transport.request
	u, err := url.Parse(req.URL)
	if err != nil || u.Path != "/phrase/create/event" || u.Query().Get("event") != "get_alarm_media_url" || u.Query().Get("capabilities_hex") != "aabb" || u.Query().Get("session_id") != "session" || req.Header["Authorization"] != "Bearer secret" || !req.NoRedirects {
		t.Fatal("incorrect alarm request")
	}
	var body struct {
		ClientData struct {
			ID string `json:"id"`
		} `json:"client_data"`
	}
	if err := json.Unmarshal(req.Body, &body); err != nil || body.ClientData.ID != "ringtone" {
		t.Fatal("incorrect alarm body")
	}
	transport.response.Body = []byte(`{"result":{"phrase_result":{"commands":[{"type":"play_url","url":"https://example.test"}]}}}`)
	if _, err := client.ResolveAlarmMusic(context.Background(), "ringtone", nil); err == nil {
		t.Fatal("accepted unrelated command")
	}
	for _, status := range []int{401, 403, 503} {
		transport.response.StatusCode = status
		if _, err := client.ResolveAlarmMusic(context.Background(), "ringtone", nil); err == nil {
			t.Fatalf("accepted alarm HTTP %d", status)
		}
	}
}

func TestWatchControlUnsupportedDoesNotDisconnect(t *testing.T) {
	socket := &controlTestSocket{frames: [][]byte{controlTestFrame(999, ""), controlTestFrame(10, `{"commands":[]}`)}}
	client, err := New(Config{BaseURL: "https://example.test", Transport: &controlTestTransport{socket: socket}})
	if err != nil {
		t.Fatal(err)
	}
	_ = client.WatchControl(context.Background(), "", nil, func(context.Context, Command) error { return nil })
	if len(socket.writes) != 2 || binary.BigEndian.Uint32(socket.writes[0]) != 2 || binary.BigEndian.Uint32(socket.writes[1]) != 1 {
		t.Fatal("incorrect control responses")
	}
}

func TestWatchControlRejectsBadLength(t *testing.T) {
	frame := controlTestFrame(10, `{}`)
	binary.BigEndian.PutUint32(frame[8:], 3)
	socket := &controlTestSocket{frames: [][]byte{frame}}
	client, err := New(Config{BaseURL: "https://example.test", Transport: &controlTestTransport{socket: socket}})
	if err != nil {
		t.Fatal(err)
	}
	if client.WatchControl(context.Background(), "", nil, func(context.Context, Command) error { return nil }) == nil {
		t.Fatal("accepted invalid frame")
	}
	if len(socket.writes) != 0 {
		t.Fatal("acknowledged malformed frame")
	}
}
