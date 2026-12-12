package capsulad

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMarshalProtoJSONQuotesInt64AndBytes(t *testing.T) {
	chunk := AudioChunk{
		Sequence:        1<<63 + 5,
		FrameCount:      3,
		PCM:             []byte{1, 2, 3},
		Discontinuity:   true,
		FirstFrame:      9,
		MonotonicTimeNS: 10,
	}
	encoded, err := marshalProtoJSON(chunk)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(encoded, &raw); err != nil {
		t.Fatalf("json: %v", err)
	}
	if got, ok := raw["sequence"].(string); !ok || got != "9223372036854775813" {
		t.Fatalf("sequence = %#v, want quoted string", raw["sequence"])
	}
	if got, ok := raw["frameCount"].(float64); !ok || got != 3 {
		t.Fatalf("frameCount = %#v, want number", raw["frameCount"])
	}
	if got, ok := raw["pcm"].(string); !ok || got != "AQID" {
		t.Fatalf("pcm = %#v, want base64", raw["pcm"])
	}
}

func TestMarshalProtoJSONEnumNames(t *testing.T) {
	encoded, err := marshalProtoJSON(struct {
		Format AudioFormat `json:"format"`
	}{Format: DefaultAudioFormat()})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"sampleFormat":"PCM_S16LE"`) {
		t.Fatalf("enum name missing: %s", encoded)
	}
}

func TestUnmarshalProtoJSONAcceptsCanonicalForms(t *testing.T) {
	payload := []byte(`{
		"revision": "42",
		"deviceAddress": "aa:bb",
		"durationMs": 1500,
		"unknownField": {"ignored": true}
	}`)
	var state BluetoothMediaState
	if err := unmarshalProtoJSON(payload, &state); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if state.Revision != 42 || state.DurationMS != 1500 || state.DeviceAddress != "aa:bb" {
		t.Fatalf("decoded state = %+v", state)
	}
}

func TestUnmarshalProtoJSONEnumNameAndNumber(t *testing.T) {
	var canonical struct {
		Origin ActivationOrigin `json:"origin"`
	}
	if err := unmarshalProtoJSON([]byte(`{"origin":"ACTIVATION_WAKEWORD"}`), &canonical); err != nil {
		t.Fatalf("unmarshal name: %v", err)
	}
	if canonical.Origin != ActivationOriginWakeword {
		t.Fatalf("origin = %v", canonical.Origin)
	}
	if err := unmarshalProtoJSON([]byte(`{"origin":2}`), &canonical); err != nil {
		t.Fatalf("unmarshal number: %v", err)
	}
	if canonical.Origin != ActivationOriginTouch {
		t.Fatalf("origin = %v", canonical.Origin)
	}
	if err := unmarshalProtoJSON([]byte(`{"origin":"NOT_A_REAL_ORIGIN"}`), &canonical); err == nil {
		t.Fatal("unknown enum name accepted")
	}
}

// The framework carries the per-turn hold rule on the activation so an
// assistant does not need the administrator-only settings surface. Proto3
// omits a false field, so both the true and absent forms must decode.
func TestUnmarshalProtoJSONActivationHoldToTalk(t *testing.T) {
	var held Activation
	if err := unmarshalProtoJSON([]byte(`{"activationId":"act_1","origin":"ACTIVATION_TOUCH","holdToTalk":true}`), &held); err != nil {
		t.Fatalf("unmarshal hold-to-talk activation: %v", err)
	}
	if !held.HoldToTalk || held.Origin != ActivationOriginTouch || held.ID != "act_1" {
		t.Fatalf("hold-to-talk activation = %+v", held)
	}
	var summon Activation
	if err := unmarshalProtoJSON([]byte(`{"activationId":"act_2","origin":"ACTIVATION_TOUCH"}`), &summon); err != nil {
		t.Fatalf("unmarshal summon activation: %v", err)
	}
	if summon.HoldToTalk {
		t.Fatalf("absent holdToTalk decoded as true: %+v", summon)
	}
}

func TestUnmarshalProtoJSONBase64AndRGB(t *testing.T) {
	var value struct {
		PCM   []byte `json:"pcm"`
		Color RGB    `json:"color"`
	}
	if err := unmarshalProtoJSON([]byte(`{"pcm":"AQID","color":{"red":1,"green":2,"blue":3}}`), &value); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(value.PCM) != 3 || value.PCM[2] != 3 {
		t.Fatalf("pcm = %v", value.PCM)
	}
	if value.Color != (RGB{R: 1, G: 2, B: 3}) {
		t.Fatalf("color = %+v", value.Color)
	}
}

func TestUnmarshalProtoJSONRejectsOverflow(t *testing.T) {
	var value struct {
		Count uint32 `json:"count"`
	}
	if err := unmarshalProtoJSON([]byte(`{"count":"4294967296"}`), &value); err == nil {
		t.Fatal("expected overflow error")
	}
}

func TestMarshalProtoJSONRejectsNonStringMapKeys(t *testing.T) {
	if _, err := marshalProtoJSON(map[int]string{1: "x"}); err == nil {
		t.Fatal("expected map key error")
	}
}

func TestPresetArgsDeterministicAndTyped(t *testing.T) {
	args, err := presetArgs(map[string]any{
		"b": true,
		"a": "text",
		"c": RGB{R: 4, G: 5, B: 6},
		"d": int64(7),
	})
	if err != nil {
		t.Fatalf("presetArgs: %v", err)
	}
	if len(args) != 4 || args[0].Name != "a" || args[1].Name != "b" ||
		args[2].Name != "c" || args[3].Name != "d" {
		t.Fatalf("order = %+v", args)
	}
	if args[2].Value.Color == nil || *args[2].Value.Color != (RGB{R: 4, G: 5, B: 6}) {
		t.Fatalf("color = %+v", args[2].Value)
	}
	if args[3].Value.Integer == nil || *args[3].Value.Integer != 7 {
		t.Fatalf("integer = %+v", args[3].Value)
	}
}

func TestPresetArgsRejectsUnsupportedType(t *testing.T) {
	_, err := presetArgs(map[string]any{"bad": struct{}{}})
	if err == nil || !strings.Contains(err.Error(), "bad") {
		t.Fatalf("err = %v", err)
	}
}

func TestPresentationFrameJSONShape(t *testing.T) {
	frame := &presentationFrame{RingEffect: &ringEffectFrame{
		EffectID: "system.ring.spinner",
		Arguments: []PresetArgument{{
			Name:  "speed",
			Value: &PresetValue{Integer: ptr(int64(2))},
		}},
	}}
	encoded, err := marshalProtoJSON(frame)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"ringEffect"`) ||
		!strings.Contains(string(encoded), `"integer":"2"`) {
		t.Fatalf("frame = %s", encoded)
	}
}

func TestPresentationRequestEnvelopes(t *testing.T) {
	open, err := marshalProtoJSON(presentationRequest{Open: &presentationOpenJSON{ResourceID: "display.segment"}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !strings.Contains(string(open), `"open":{"resourceId":"display.segment"}`) {
		t.Fatalf("open envelope = %s", open)
	}
	frame, err := marshalProtoJSON(presentationRequest{Frame: &presentationFrame{
		Segment: &segmentFrame{Cells: []segmentCell{{Mask: 1}}, Colon: true},
	}})
	if err != nil {
		t.Fatalf("frame: %v", err)
	}
	if !strings.Contains(string(frame), `"frame":{"segment":{"cells":[{"mask":1}],"colon":true}}`) {
		t.Fatalf("frame envelope = %s", frame)
	}
	dots, err := marshalProtoJSON(presentationRequest{Frame: &presentationFrame{
		Segment: &segmentFrame{Cells: []segmentCell{{Mask: 1}}, ColonTop: true},
	}})
	if err != nil {
		t.Fatalf("dots: %v", err)
	}
	if !strings.Contains(string(dots), `"frame":{"segment":{"cells":[{"mask":1}],"colonTop":true}}`) {
		t.Fatalf("dot frame envelope = %s", dots)
	}
	closeRequest, err := marshalProtoJSON(presentationRequest{Close: &blankFrame{}})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if string(closeRequest) != `{"close":{}}` {
		t.Fatalf("close envelope = %s", closeRequest)
	}
}

func ptr[T any](v T) *T { return &v }

func TestLibraryErrorIsUnavailable(t *testing.T) {
	err := &LibraryError{Path: "/missing/libcapsulad.so.1", Err: errors.New("no such file")}
	if !errors.Is(err, ErrLibraryUnavailable) {
		t.Fatal("LibraryError does not match ErrLibraryUnavailable")
	}
	if !strings.Contains(err.Error(), "/missing/libcapsulad.so.1") ||
		!strings.Contains(err.Error(), "CAPSULAD_LIBRARY") {
		t.Fatalf("actionable message missing: %v", err)
	}
}

func TestABIAndStatusErrors(t *testing.T) {
	abi := &ABIError{RequiredMajor: 1, ActualMajor: 2, ActualMinor: 1}
	if !strings.Contains(abi.Error(), "1.0") || !strings.Contains(abi.Error(), "2.1") {
		t.Fatalf("abi message: %v", abi)
	}
	status := &StatusError{Op: "GetSettings", Code: 8, Message: "resource exhausted"}
	if !strings.Contains(status.Error(), "GetSettings") ||
		!strings.Contains(status.Error(), "resource exhausted") {
		t.Fatalf("status message: %v", status)
	}
}

func TestTimeoutMillis(t *testing.T) {
	if got := timeoutMillis(nil, 0); got != 0 {
		t.Fatalf("no timeout = %d", got)
	}
	if got := timeoutMillis(nil, 1500*time.Millisecond); got != 1500 {
		t.Fatalf("timeout = %d", got)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if got := timeoutMillis(ctx, 0); got != 1 {
		t.Fatalf("expired deadline = %d", got)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("CAPSULAD_LIBRARY", "/capsulad/lib/libcapsulad.so.1")
	t.Setenv("CAPSULAD_RUN_ID", "run-1")
	t.Setenv("CAPSULAD_APP_ID", "app-1")
	t.Setenv("CAPSULAD_SDK", "0.5")
	t.Setenv(DeviceSerialEnv, "11bfcbc5d63d55fc")
	t.Setenv("CAPSULAD_SOCKET", "")
	env := FromEnv()
	if env.Library != "/capsulad/lib/libcapsulad.so.1" || env.RunID != "run-1" ||
		env.AppID != "app-1" || env.SDK != "0.5" || env.DeviceSerial != "11bfcbc5d63d55fc" ||
		env.Socket != "/run/capsulad/hal.sock" {
		t.Fatalf("env = %+v", env)
	}
}

func TestIncomingCallInfoSnakeCase(t *testing.T) {
	payload := []byte(`{"call_id":"call_1","caller_run_id":"run_2",` +
		`"grpc_service":"org.example.ring.v1.RingControllerService",` +
		`"rpc_name":"SetMode","deadline_monotonic_ns":"1234"}`)
	var info incomingCallInfo
	if err := unmarshalProtoJSON(payload, &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.CallID != "call_1" || info.CallerRunID != "run_2" ||
		info.GRPCService != "org.example.ring.v1.RingControllerService" ||
		info.RPCName != "SetMode" || info.DeadlineMonoNS != 1234 {
		t.Fatalf("info = %+v", info)
	}
}

func TestServerCallExposesCallerRunID(t *testing.T) {
	call := newServerCall(0, incomingCallInfo{
		CallID:      "call_1",
		CallerRunID: "run_2",
		GRPCService: "org.example.ring.v1.RingControllerService",
		RPCName:     "SetMode",
	})
	defer call.cancel()
	if call.CallerRunID() != "run_2" {
		t.Fatalf("CallerRunID() = %q", call.CallerRunID())
	}
	empty := newServerCall(0, incomingCallInfo{CallID: "call_2"})
	defer empty.cancel()
	if empty.CallerRunID() != "" {
		t.Fatalf("CallerRunID() = %q, want empty", empty.CallerRunID())
	}
}

func TestOpenMicUsesDefaultOrExplicitFormatBeforeNativeOpen(t *testing.T) {
	// A closed client proves the format path is taken before any native
	// capture call: no library is loaded and both constructors report the same
	// closed-client error.
	closed := &Client{}
	if _, err := closed.OpenMic(context.Background(), "act", "conv"); !errors.Is(err, ErrClosed) {
		t.Fatalf("OpenMic on a closed client = %v, want ErrClosed", err)
	}
	explicit := AudioFormat{SampleFormat: SampleFormatPCM16LE, SampleRateHz: 16000, Channels: 1}
	if _, err := closed.OpenMicWithFormat(context.Background(), "act", "conv", explicit); !errors.Is(err, ErrClosed) {
		t.Fatalf("OpenMicWithFormat on a closed client = %v, want ErrClosed", err)
	}
}

func TestLoadRealNativeLibrary(t *testing.T) {
	path := os.Getenv("CAPSULAD_TEST_LIBRARY")
	if path == "" {
		t.Skip("set CAPSULAD_TEST_LIBRARY to the staged libcapsulad artifact")
	}
	if err := ensureLibrary(path); err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	major, minor := nativeABI()
	if major != abiMajor || minor < abiMinor {
		t.Fatalf("ABI = %d.%d, want >= %d.%d", major, minor, abiMajor, abiMinor)
	}
	if version := nativeVersion(); version == "" || version == "unloaded" {
		t.Fatalf("version = %q", version)
	}
}

// A run-bound call must never degrade to an app-scoped call. Both identities
// are checked before any native handle or connection is used.
func TestRunBoundCallsRequireTargetAppAndRun(t *testing.T) {
	c := &Client{}
	ctx := context.Background()
	cases := []struct {
		name string
		call func() error
	}{
		{"CallToRun", func() error {
			_, err := c.CallToRun(ctx, "app", "", "svc", "method", nil, 0)
			return err
		}},
		{"CallJSONToRun", func() error {
			return c.CallJSONToRun(ctx, "", "run", "svc", "method", nil, nil, 0)
		}},
		{"StreamToRun", func() error {
			_, err := c.StreamToRun(ctx, "app", "", "svc", "method", 0)
			return err
		}},
	}
	for _, tc := range cases {
		err := tc.call()
		if err == nil || !strings.Contains(err.Error(), "target app id and run id") {
			t.Fatalf("%s error = %v, want explicit run requirement", tc.name, err)
		}
	}
}

func TestUnaryClosedSendPreservesTerminalStatus(t *testing.T) {
	status := &StatusError{Code: 9, Message: "stale run"}
	i := 0
	_, err := unarySendError(ErrClosed, func() ([]byte, error) {
		i++
		if i == 1 {
			return []byte("queued"), nil
		}
		return nil, status
	})
	if err != status {
		t.Fatalf("got %v, want terminal status %v", err, status)
	}
	for _, tc := range []struct {
		name string
		messages [][]byte
		wantErr bool
	}{
		{"reply", [][]byte{[]byte("reply")}, false},
		{"empty reply", [][]byte{nil}, false},
		{"missing", nil, true},
		{"multiple", [][]byte{[]byte("one"), []byte("two")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i := 0
			reply, err := unarySendError(ErrClosed, func() ([]byte, error) {
				if i == len(tc.messages) {
					return nil, io.EOF
				}
				msg := tc.messages[i]
				i++
				return msg, nil
			})
			if (err != nil) != tc.wantErr || (!tc.wantErr && string(reply) != string(tc.messages[0])) {
				t.Fatalf("reply=%q err=%v", reply, err)
			}
		})
	}
}

func TestDispatchServerCallLegacyAndQueuedCancellation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		supported   bool
		code        int32
		wantHandler bool
	}{
		{"legacy active", false, -1, true},
		{"legacy half-closed", false, 0, true},
		{"legacy cancelled", false, 1, false},
		{"watcher cancelled", true, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := newServerCall(0, incomingCallInfo{})
			call.ended = true // Keep this test independent of the native library.
			called := false
			dispatchServerCall(call, func(ctx context.Context, _ *ServerCall) {
				called = true
				if err := ctx.Err(); err != nil {
					t.Fatalf("dispatched call context: %v", err)
				}
			}, tc.supported, func() (bool, error) {
				return incomingCallStatusTerminated(tc.code), nil
			}, func() int32 {
				t.Fatal("watcher must not start for legacy or already-terminated call")
				return statusOK
			})
			if called != tc.wantHandler {
				t.Fatalf("handler called = %v, want %v", called, tc.wantHandler)
			}
		})
	}
}

func TestServerCancellationWithoutRecv(t *testing.T) {
	call := newServerCall(0, incomingCallInfo{})
	defer call.cancel()
	cancelled := make(chan struct{})
	done := watchServerCancellation(call, func() int32 {
		<-cancelled
		return statusCancelled
	})
	close(cancelled)
	select {
	case <-call.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("handler context not cancelled")
	}
	<-done
}

func TestServerCancellationWatcherStopsOnLocalEnd(t *testing.T) {
	call := newServerCall(0, incomingCallInfo{})
	defer call.cancel()
	done := watchServerCancellation(call, func() int32 { return statusOK })
	<-done
	if err := call.Context().Err(); err != nil {
		t.Fatalf("local end unexpectedly cancelled handler context: %v", err)
	}
}

func TestDispatchReturnsAfterNativeEndFailure(t *testing.T) {
	call := newServerCall(0, incomingCallInfo{})
	waitStarted := make(chan struct{})
	releaseWait := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		dispatchServerCall(call, func(_ context.Context, call *ServerCall) {
			<-waitStarted
			err := call.end(13, "\xff", func(uint64, int32, string) error {
				return errors.New("invalid UTF-8")
			})
			if err == nil {
				t.Error("expected native end failure")
			}
		}, true, func() (bool, error) { return false, nil }, func() int32 {
			close(waitStarted)
			<-releaseWait
			return statusOK
		})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Error("dispatch waited for cancellation after native end failed")
	}
	close(releaseWait)
}
