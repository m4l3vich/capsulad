package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/websocket"
)

type pluginFake struct {
	calls   []string
	replies map[string]string
}

func (f *pluginFake) CallJSON(_ context.Context, target, service, method string, _ any, response any, _ time.Duration) error {
	key := target + "/" + service + "/" + method
	f.calls = append(f.calls, key)
	reply, ok := f.replies[key]
	if !ok {
		return errors.New("no fake reply for " + key)
	}
	if reply == "" {
		return nil
	}
	return json.Unmarshal([]byte(reply), response)
}

func TestPluginToolsFollowHardware(t *testing.T) {
	names := func(tools []protocol.PluginTool) []string {
		out := make([]string, len(tools))
		for i, tool := range tools {
			out[i] = tool.Name
		}
		return out
	}
	full := names(pluginTools(surfaceHardware{rgbRing: true, digits: 4, colon: true}))
	wantFull := []string{
		toolAppsList, toolAppsDescribe, toolAppsCall, toolFrameworkServices, toolFrameworkCall,
		toolDisplayShow, toolDisplayReset, toolRingReset, toolSensorsGet,
	}
	if !reflect.DeepEqual(full, wantFull) {
		t.Fatalf("tools = %v, want %v", full, wantFull)
	}
	minimal := names(pluginTools(surfaceHardware{}))
	for _, absent := range []string{toolDisplayShow, toolDisplayReset, toolRingReset} {
		for _, name := range minimal {
			if name == absent {
				t.Fatalf("hardware-free hello advertised %s", absent)
			}
		}
	}
	for _, tool := range pluginTools(surfaceHardware{rgbRing: true, digits: 4}) {
		if tool.Plugin != "capsulad" || strings.TrimSpace(tool.Description) == "" {
			t.Fatalf("malformed tool: %+v", tool)
		}
		for _, param := range tool.Params {
			if param.Name == "" || param.Type == "" {
				t.Fatalf("%s has an incomplete parameter: %+v", tool.Name, param)
			}
		}
	}
}

func TestNormalizePluginCommandsPreservesActionSurface(t *testing.T) {
	got := normalizePluginCommand(&protocol.Command{
		ID: "c", Action: toolDisplayShow,
		Args: map[string]any{"mode": "text", "text": "AIR", "seconds": float64(30), "brightness": float64(90)},
	})
	if got.Action != commands.ActionDisplayShow || got.Args["mode"] != "text" ||
		got.Args["text"] != "AIR" || got.Args["seconds"] != float64(30) || got.Args["brightness"] != float64(90) {
		t.Fatalf("normalized = %+v", got)
	}
	invalid := normalizePluginCommand(&protocol.Command{Action: toolDisplayShow, Args: map[string]any{"mode": 123}})
	if invalid.Args["mode"] != 123 {
		t.Fatal("invalid mode was silently discarded")
	}
	if got := normalizePluginCommand(&protocol.Command{ID: "c", Action: toolSensorsGet}); got.Action != commands.ActionSensorsGet {
		t.Fatalf("sensors action = %q", got.Action)
	}
	if got := normalizePluginCommand(&protocol.Command{ID: "c", Action: toolRingReset}); got.Action != commands.ActionRingReset {
		t.Fatalf("ring action = %q", got.Action)
	}
	if got := normalizePluginCommand(&protocol.Command{ID: "c", Action: toolAppsList}); got.Action != toolAppsList {
		t.Fatalf("bridge action rewritten to %q", got.Action)
	}
}

func TestAppsListMergesLiveAvailability(t *testing.T) {
	f := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.ApplicationService/ListApplications": `{"applications":[
			{"appId":"org.example.player","displayName":"Player","version":"1.2","provides":["media_player"],"interfaces":[{"grpcService":"capsulad.contracts.media.v1.MediaPlayerService","interfaceVersion":"v1","summary":"media"}]},
			{"appId":"org.example.off","displayName":"Off","version":"0.1"}]}`,
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces": `{"interfaces":[
			{"appId":"org.example.player","grpcService":"capsulad.contracts.media.v1.MediaPlayerService","runId":"run_player","available":true}]}`,
	}}
	data, err := listApplications(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	apps := data["apps"].([]map[string]any)
	if len(apps) != 2 || apps[0]["app_id"] != "org.example.player" || apps[1]["app_id"] != "org.example.off" {
		t.Fatalf("apps = %+v", apps)
	}
	ifaces := apps[0]["interfaces"].([]map[string]any)
	if len(ifaces) != 1 || ifaces[0]["available"] != true || ifaces[0]["run_id"] != "run_player" {
		t.Fatalf("interfaces = %+v", ifaces)
	}
}

func TestAppsDescribeReturnsMethodsAndExamples(t *testing.T) {
	f := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces":    `{"interfaces":[{"appId":"a","grpcService":"org.example.v1.Service","interfaceVersion":"v1","runId":"run_a","available":true}]}`,
		"/capsulad.framework.v1.AppInterfaceService/DescribeInterface": `{"info":{"appId":"a","grpcService":"org.example.v1.Service","interfaceVersion":"v1","runId":"run_a","available":true},"fileDescriptorSet":"AQID","documentationMarkdown":"Interface documentation","methods":[{"rpcName":"Get","summary":"reads","semanticsMarkdown":"Read the current value."}]}`,
	}}
	data, err := describeApplication(context.Background(), f, "a", "org.example.v1.Service")
	if err != nil {
		t.Fatal(err)
	}
	if data["has_descriptor"] != true {
		t.Fatalf("descriptor = %+v", data)
	}
	if data["run_id"] != "run_a" || data["available"] != true {
		t.Fatalf("run/availability = %+v", data)
	}
	methods := data["methods"].([]map[string]any)
	if len(methods) != 1 || methods[0]["method"] != "Get" || methods[0]["semantics"] != "Read the current value." || data["documentation"] != "Interface documentation" {
		t.Fatalf("methods = %+v", methods)
	}
}

func TestFrameworkCallUsesAllowlistAndObjectArgs(t *testing.T) {
	f := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.SystemService/GetStatus":       `{"uptimeMs":"1","daemonVersion":"v"}`,
		"/capsulad.framework.v1.ApplicationService/ListRuns":   `{"runs":[]}`,
		"/capsulad.framework.v1.BluetoothMediaService/Command": `{"connected":true}`,
	}}
	data, err := callFramework(context.Background(), f, &protocol.Command{Action: toolFrameworkCall, Args: map[string]any{
		"service": "capsulad.framework.v1.SystemService", "method": "GetStatus",
	}})
	if err != nil || data["result"] == nil {
		t.Fatalf("GetStatus: %v %+v", err, data)
	}
	for _, tc := range []struct{ service, method, args string }{
		{"capsulad.framework.v1.ApplicationService", "ListRuns", `{}`},
		{"capsulad.framework.v1.BluetoothMediaService", "Command", `{"command":"BLUETOOTH_MEDIA_PAUSE"}`},
	} {
		if _, err := callFramework(context.Background(), f, &protocol.Command{Action: toolFrameworkCall, Args: map[string]any{
			"service": tc.service, "method": tc.method, "args_json": tc.args,
		}}); err != nil {
			t.Fatalf("allowed operation %s/%s: %v", tc.service, tc.method, err)
		}
	}
	for _, tc := range []struct{ service, method string }{
		{"capsulad.framework.v1.ApplicationService", "InstallApplication"},
		{"capsulad.framework.v1.SystemService", "SetBluetoothDiscoverable"},
		{"capsulad.framework.v1.AudioService", "SetMasterVolume"},
		{"capsulad.framework.v1.SettingsService", "UpdateSettings"},
		{"capsulad.framework.v1.RoutingService", "ReleaseCapture"},
		{"capsulad.framework.v1.DiscoveryService", "Publish"},
		{"capsulad.framework.v1.ApplicationConfigurationService", "Get"},
		{"capsulad.framework.v1.AssistantService", "ControlSpeaker"},
	} {
		before := len(f.calls)
		if _, err := callFramework(context.Background(), f, &protocol.Command{Action: toolFrameworkCall, Args: map[string]any{
			"service": tc.service, "method": tc.method,
		}}); err == nil {
			t.Fatalf("allowed excluded operation %s/%s", tc.service, tc.method)
		}
		if len(f.calls) != before {
			t.Fatalf("excluded operation %s/%s reached daemon", tc.service, tc.method)
		}
	}
	if _, err := callFramework(context.Background(), f, &protocol.Command{Action: toolFrameworkCall, Args: map[string]any{
		"service": "capsulad.framework.v1.SystemService", "method": "GetStatus", "args_json": `"x"`,
	}}); err == nil {
		t.Fatal("non-object args accepted")
	}
	if _, err := callFramework(context.Background(), f, &protocol.Command{Action: toolFrameworkCall, Args: map[string]any{
		"service": "capsulad.framework.v1.SystemService", "method": "GetStatus", "args_json": 123,
	}}); err == nil {
		t.Fatal("non-string args_json accepted")
	}
	catalog := frameworkServiceCatalog()["services"].([]frameworkService)
	if len(catalog) == 0 || catalog[0].Service > catalog[len(catalog)-1].Service {
		t.Fatalf("catalog not sorted: %+v", catalog)
	}
	for _, key := range []string{
		"capsulad.framework.v1.ApplicationService\x00ListRuns",
		"capsulad.framework.v1.BluetoothMediaService\x00Command",
	} {
		if _, ok := frameworkMethodIndex[key]; !ok {
			t.Fatalf("missing catalog entry %q", key)
		}
	}
}

func TestBridgeToolsAreHandledAndAliasesAreNot(t *testing.T) {
	s := &session{a: &Assistant{}}
	if _, handled, err := s.executeBridgeTool(context.Background(), &protocol.Command{Action: toolFrameworkServices}); !handled || err != nil {
		t.Fatalf("framework_services handled=%v err=%v", handled, err)
	}
	for _, name := range []string{toolAppsList, toolAppsDescribe, toolAppsCall, toolFrameworkCall} {
		if !isBridgeTool(name) {
			t.Fatalf("%s not classified as a bridge tool", name)
		}
	}
	for _, name := range []string{toolDisplayShow, toolDisplayReset, toolRingReset, toolSensorsGet} {
		if _, handled, _ := s.executeBridgeTool(context.Background(), &protocol.Command{Action: name}); handled {
			t.Fatalf("%s handled twice", name)
		}
	}
}

func TestPluginCommandWireAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	turn := &turn{ctx: ctx, id: "local", started: true}
	for _, tc := range []struct {
		wire                              string
		remote, started, ended, completed bool
		allow                             bool
	}{
		{`{"type":"command","turn_id":"local","command":{"id":"c","action":"apps_list"}}`, false, true, false, false, true},
		{`{"type":"command","command":{"id":"c","action":"apps_list"}}`, false, true, false, false, false},
		{`{"type":"command","turn_id":"other","command":{"id":"c","action":"apps_list"}}`, false, true, false, false, false},
		{`{"type":"command","turn_id":"local","command":{"id":"c","action":"apps_list"}}`, true, true, false, false, false},
		{`{"type":"command","turn_id":"local","command":{"id":"c","action":"apps_list"}}`, false, false, false, false, false},
		// ended means input has ended, not that the server turn completed.
		{`{"type":"command","turn_id":"local","command":{"id":"c","action":"apps_list"}}`, false, true, true, false, true},
		{`{"type":"command","turn_id":"local","command":{"id":"c","action":"apps_list"}}`, false, true, false, true, false},
	} {
		message, err := protocol.Decode([]byte(tc.wire))
		if err != nil || message.Command == nil || !isPluginTool(message.Command.Action) {
			t.Fatalf("decode %s: %v", tc.wire, err)
		}
		turn.remote, turn.started, turn.ended, turn.completed = tc.remote, tc.started, tc.ended, tc.completed
		_, admissionErr := turn.pluginContext(message.TurnID)
		if allowed := admissionErr == nil; allowed != tc.allow {
			t.Errorf("wire %s remote=%t started=%t ended=%t completed=%t: allowed %t", tc.wire, tc.remote, tc.started, tc.ended, tc.completed, allowed)
		}
	}
}

type blockedDiscovery struct {
	started chan struct{}
	release chan struct{}
	calls   []string
}

func (f *blockedDiscovery) CallJSON(_ context.Context, target, service, method string, _ any, response any, _ time.Duration) error {
	f.calls = append(f.calls, target+"/"+service+"/"+method)
	if method == "ListInterfaces" {
		return json.Unmarshal([]byte(`{"interfaces":[{"appId":"a","grpcService":"org.example.v1.Service","available":true}]}`), response)
	}
	if method == "DescribeInterface" {
		close(f.started)
		<-f.release
		return json.Unmarshal([]byte(`{"documentationMarkdown":"description","methods":[{"rpcName":"Get"}]}`), response)
	}
	return errors.New("unexpected target call")
}

func TestWireTurnCompleteCancelsBlockedBridgeDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &turn{ctx: ctx, id: "local", started: true, controls: make(chan control, 4)}
	s := &session{ctx: ctx, active: tr, log: log.New(io.Discard, "", 0)}
	wireCtx, err := tr.pluginContext("local")
	if err != nil {
		t.Fatal(err)
	}
	f := &blockedDiscovery{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := describeApplication(wireCtx, f, "a", "org.example.v1.Service")
		done <- err
	}()
	<-f.started
	s.dispatch(inboundFrame{op: websocket.OpText, payload: []byte(`{"type":"turn_complete","turn_id":"local"}`)})
	close(f.release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked discovery returned %v, want cancellation", err)
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "a/") {
			t.Fatalf("stale target call after turn completion: %v", f.calls)
		}
	}
}

// The dispatcher fences a newly arrived command immediately, before the turn
// runner has consumed the queued interruption.
func TestWireInterruptedFencesFirstPluginCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &turn{ctx: ctx, id: "local", started: true, controls: make(chan control, 4)}
	s := &session{ctx: ctx, active: tr, log: log.New(io.Discard, "", 0)}
	s.dispatch(inboundFrame{op: websocket.OpText, payload: []byte(`{"type":"interrupted","turn_id":"local"}`)})
	if _, err := tr.pluginContext("local"); err == nil {
		t.Fatal("interrupted turn admitted its first plugin command")
	}
}

func TestCancelledCommandReleasesWorkerSlots(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &session{ctx: context.Background(), bridgePending: 1, commandPending: 1}
	finished := false
	finish := func() { finished = true }
	s.handleCommand("local", &protocol.Command{ID: "c", Action: toolAppsList}, 1,
		&turn{ctx: ctx}, context.Canceled, finish, ctx)
	if !finished || s.bridgePending != 0 || s.commandPending != 0 {
		t.Fatalf("cancelled worker: finished=%t bridge=%d command=%d", finished, s.bridgePending, s.commandPending)
	}
}

func TestStaleInterruptedDoesNotFenceFollowUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &turn{ctx: ctx, id: "followup", started: true, controls: make(chan control, 4)}
	s := &session{ctx: ctx, active: tr, log: log.New(io.Discard, "", 0)}
	s.dispatch(inboundFrame{op: websocket.OpText, payload: []byte(`{"type":"interrupted","turn_id":"old"}`)})
	if _, err := tr.pluginContext("followup"); err != nil {
		t.Fatalf("stale interruption fenced follow-up: %v", err)
	}
	s.dispatch(inboundFrame{op: websocket.OpText, payload: []byte(`{"type":"turn_complete","turn_id":"old"}`)})
	if s.wireBlocked {
		t.Fatal("stale completion blocked follow-up")
	}
}

func TestBridgeResultBoundsAndJSONValues(t *testing.T) {
	for _, value := range []string{`"text"`, `12`, `true`, `null`, `[1,2]`} {
		f := &pluginFake{replies: map[string]string{
			"/capsulad.framework.v1.SystemService/GetStatus": value,
		}}
		got, err := callFramework(context.Background(), f, &protocol.Command{Action: toolFrameworkCall, Args: map[string]any{
			"service": "capsulad.framework.v1.SystemService", "method": "GetStatus",
		}})
		if err != nil {
			t.Fatalf("JSON %s: %v", value, err)
		}
		if _, ok := got["result"]; !ok {
			t.Fatalf("JSON %s: missing result", value)
		}
	}
	large := strings.Repeat("x", maxToolResult)
	f := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.ApplicationService/ListApplications":   `{"applications":[{"appId":"` + large + `"}]}`,
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces":    `{"interfaces":[{"appId":"a","grpcService":"s"}]}`,
		"/capsulad.framework.v1.AppInterfaceService/DescribeInterface": `{"documentationMarkdown":"` + large + `"}`,
	}}
	if _, err := listApplications(context.Background(), f); err == nil {
		t.Error("oversized application list accepted")
	}
	if _, err := describeApplication(context.Background(), f, "a", "s"); err == nil {
		t.Error("oversized interface description accepted")
	}
}

func TestTakeCancelImmediatelyFencesPlugin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := &turn{ctx: ctx, id: "local", started: true}
	wireCtx, err := tr.pluginContext("local")
	if err != nil {
		t.Fatal(err)
	}
	if tr.takeCancel() == nil || wireCtx.Err() == nil {
		t.Fatal("cancel did not synchronously fence the plugin context")
	}
	if _, err := tr.pluginContext("local"); err == nil {
		t.Fatal("cancelled turn admitted a plugin command")
	}
}

type fakeAppCallClient struct {
	descriptors [][]byte
	targetApp   string
	targetRun   string
	service     string
	method      string
	request     any
	response    any
	err         error
	closed      bool
	calls       int
}

func (f *fakeAppCallClient) RegisterDescriptors(set []byte) error {
	f.descriptors = append(f.descriptors, append([]byte(nil), set...))
	return nil
}

func (f *fakeAppCallClient) CallJSONToRun(_ context.Context, targetApp, targetRun, service, method string,
	request, response any, _ time.Duration) error {
	f.targetApp, f.targetRun, f.service, f.method, f.request = targetApp, targetRun, service, method, request
	f.calls++
	if f.err != nil {
		return f.err
	}
	if response != nil {
		ptr, ok := response.(*any)
		if !ok {
			return errors.New("unexpected response target")
		}
		*ptr = f.response
	}
	return nil
}

func (f *fakeAppCallClient) Close() error {
	f.closed = true
	return nil
}

func appsCallFake(runID string) *pluginFake {
	return &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces":    `{"interfaces":[{"appId":"a","grpcService":"org.example.v1.Service","runId":"` + runID + `","available":true}]}`,
		"/capsulad.framework.v1.AppInterfaceService/DescribeInterface": `{"info":{"appId":"a","grpcService":"org.example.v1.Service","runId":"` + runID + `","available":true},"fileDescriptorSet":"AQID","methods":[{"rpcName":"Get"}]}`,
	}}
}

func appsCallCommand(runID, method, args string) *protocol.Command {
	call := &protocol.Command{Action: toolAppsCall, Args: map[string]any{
		"app_id": "a", "service": "org.example.v1.Service", "method": method, "run_id": runID,
	}}
	if args != "" {
		call.Args["args_json"] = args
	}
	return call
}

func TestAppsCallBindsObservedRunAndUsesFreshDescriptorPool(t *testing.T) {
	var dials []*fakeAppCallClient
	old := dialAppCall
	dialAppCall = func(_ context.Context, _ capsulad.Env) (appCallClient, error) {
		client := &fakeAppCallClient{response: map[string]any{"value": "ok"}}
		dials = append(dials, client)
		return client, nil
	}
	defer func() { dialAppCall = old }()

	s := &session{a: &Assistant{env: capsulad.Env{RunID: "self", AppID: "self.app"}}}
	caller := appsCallFake("run_a")
	const rawArgs = `{"query":"x","value":9007199254740993}`
	for i := 0; i < 2; i++ {
		data, err := s.callApplication(context.Background(), caller, appsCallCommand("run_a", "Get", rawArgs))
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if data["run_id"] != "run_a" || data["app_id"] != "a" || data["method"] != "Get" {
			t.Fatalf("result identity = %+v", data)
		}
		result, ok := data["result"].(map[string]any)
		if !ok || result["value"] != "ok" {
			t.Fatalf("result = %+v", data["result"])
		}
	}
	if len(dials) != 2 {
		t.Fatalf("dial count = %d, want one fresh client per call", len(dials))
	}
	for i, client := range dials {
		if !client.closed {
			t.Fatalf("call %d left its client open", i)
		}
		if len(client.descriptors) != 1 || string(client.descriptors[0]) != "\x01\x02\x03" {
			t.Fatalf("call %d descriptors = %v", i, client.descriptors)
		}
		if client.targetApp != "a" || client.targetRun != "run_a" || client.service != "org.example.v1.Service" || client.method != "Get" {
			t.Fatalf("call %d target = %+v", i, client)
		}
		if request, ok := client.request.(json.RawMessage); !ok || string(request) != rawArgs {
			t.Fatalf("call %d request = %+v, want %s", i, client.request, rawArgs)
		}
	}
}

func TestAppsCallRefusesStaleOrChangedRunsBeforeDial(t *testing.T) {
	dialed := 0
	old := dialAppCall
	dialAppCall = func(_ context.Context, _ capsulad.Env) (appCallClient, error) {
		dialed++
		return &fakeAppCallClient{}, nil
	}
	defer func() { dialAppCall = old }()

	s := &session{a: &Assistant{env: capsulad.Env{RunID: "self"}}}
	if _, err := s.callApplication(context.Background(), appsCallFake("run_new"), appsCallCommand("run_old", "Get", "")); err == nil ||
		!strings.Contains(err.Error(), "run changed") {
		t.Fatalf("stale run error = %v", err)
	}

	stale := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces":    `{"interfaces":[{"appId":"a","grpcService":"org.example.v1.Service","runId":"run_one","available":true}]}`,
		"/capsulad.framework.v1.AppInterfaceService/DescribeInterface": `{"info":{"appId":"a","grpcService":"org.example.v1.Service","runId":"run_two","available":true},"fileDescriptorSet":"AQID","methods":[{"rpcName":"Get"}]}`,
	}}
	if _, err := s.callApplication(context.Background(), stale, appsCallCommand("run_one", "Get", "")); err == nil ||
		!strings.Contains(err.Error(), "restarted") {
		t.Fatalf("restart-during-discovery error = %v", err)
	}
	if dialed != 0 {
		t.Fatalf("dialed %d times for refused calls", dialed)
	}
}

func TestAppsCallRequiresDeclaredMethodAndDescriptor(t *testing.T) {
	dialed := 0
	old := dialAppCall
	dialAppCall = func(_ context.Context, _ capsulad.Env) (appCallClient, error) {
		dialed++
		return &fakeAppCallClient{}, nil
	}
	defer func() { dialAppCall = old }()

	s := &session{a: &Assistant{env: capsulad.Env{RunID: "self"}}}
	if _, err := s.callApplication(context.Background(), appsCallFake("run_a"), appsCallCommand("run_a", "Put", "")); err == nil ||
		!strings.Contains(err.Error(), "does not declare method") {
		t.Fatalf("unknown method error = %v", err)
	}

	noDescriptor := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces":    `{"interfaces":[{"appId":"a","grpcService":"org.example.v1.Service","runId":"run_a","available":true}]}`,
		"/capsulad.framework.v1.AppInterfaceService/DescribeInterface": `{"info":{"appId":"a","grpcService":"org.example.v1.Service","runId":"run_a","available":true},"methods":[{"rpcName":"Get"}]}`,
	}}
	if _, err := s.callApplication(context.Background(), noDescriptor, appsCallCommand("run_a", "Get", "")); err == nil ||
		!strings.Contains(err.Error(), "no descriptor") {
		t.Fatalf("missing descriptor error = %v", err)
	}
	if dialed != 0 {
		t.Fatalf("dialed %d times for refused calls", dialed)
	}
}

func TestAppsCallPropagatesRunReplacementWithoutRetry(t *testing.T) {
	targetErr := errors.New("target run is no longer ready; repeat interface discovery")
	dials := 0
	var client *fakeAppCallClient
	old := dialAppCall
	dialAppCall = func(_ context.Context, _ capsulad.Env) (appCallClient, error) {
		dials++
		client = &fakeAppCallClient{err: targetErr}
		return client, nil
	}
	defer func() { dialAppCall = old }()

	s := &session{a: &Assistant{env: capsulad.Env{RunID: "self"}}}
	_, err := s.callApplication(context.Background(), appsCallFake("run_a"), appsCallCommand("run_a", "Get", ""))
	if !errors.Is(err, targetErr) {
		t.Fatalf("target error = %v", err)
	}
	if dials != 1 || client.calls != 1 || client.targetRun != "run_a" {
		t.Fatalf("dials=%d calls=%d targetRun=%q, want one exact-run attempt", dials, client.calls, client.targetRun)
	}
}

func TestAppsCallRequiresDeclaredService(t *testing.T) {
	dialed := 0
	old := dialAppCall
	dialAppCall = func(_ context.Context, _ capsulad.Env) (appCallClient, error) {
		dialed++
		return &fakeAppCallClient{}, nil
	}
	defer func() { dialAppCall = old }()

	f := &pluginFake{replies: map[string]string{
		"/capsulad.framework.v1.AppInterfaceService/ListInterfaces": `{"interfaces":[]}`,
	}}
	s := &session{a: &Assistant{env: capsulad.Env{RunID: "self"}}}
	if _, err := s.callApplication(context.Background(), f, appsCallCommand("run_a", "Get", "")); err == nil ||
		!strings.Contains(err.Error(), "does not declare") {
		t.Fatalf("undeclared service error = %v", err)
	}
	if dialed != 0 {
		t.Fatalf("dialed %d times for an undeclared service", dialed)
	}
}
