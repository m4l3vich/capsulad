package bus

import (
	"context"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
)

type fakeCallStream struct {
	grpc.ServerStream

	ctx context.Context

	mu        sync.Mutex
	requests  []*frameworkv1.RoutedCallRequest
	responses []*frameworkv1.RoutedCallResponse
}

func (s *fakeCallStream) Context() context.Context { return s.ctx }

func (s *fakeCallStream) Recv() (*frameworkv1.RoutedCallRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		return nil, io.EOF
	}
	next := s.requests[0]
	s.requests = s.requests[1:]
	return next, nil
}

func (s *fakeCallStream) Send(resp *frameworkv1.RoutedCallResponse) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responses = append(s.responses, resp)
	return nil
}

func (s *fakeCallStream) endCode(t *testing.T) (codes.Code, string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.responses) == 0 {
		t.Fatal("no routed response")
	}
	end := s.responses[len(s.responses)-1].GetEnd()
	if end == nil {
		t.Fatalf("last routed response is not an end: %+v", s.responses)
	}
	return codes.Code(end.GetGrpcStatusCode()), end.GetDetail()
}

func routedStart(appID, runID string) *frameworkv1.RoutedCallRequest {
	start := &frameworkv1.RoutedCallStart{
		TargetAppId: appID, TargetRunId: runID,
		GrpcService: "org.example.v1.Service", RpcName: "Get",
	}
	if runID != "" {
		return &frameworkv1.RoutedCallRequest{Message: &frameworkv1.RoutedCallRequest_RunStart{RunStart: start}}
	}
	return &frameworkv1.RoutedCallRequest{Message: &frameworkv1.RoutedCallRequest_Start{Start: start}}
}

func newTestBus(t *testing.T) *Bus {
	t.Helper()
	logs, err := logbus.New(ids.NewClock(), 64, "")
	if err != nil {
		t.Fatal(err)
	}
	return New(logs, nil, Hooks{})
}

func addReadyConn(b *Bus, appID, runID string) *conn {
	c := &conn{
		bus: b, runID: runID, appID: appID,
		out: make(chan *frameworkv1.AppInbound, 8), done: make(chan struct{}),
	}
	c.ready.Store(true)
	b.conns[c.runID] = c
	b.byApp[c.appID] = c
	return c
}

func TestCallBindsToExactRun(t *testing.T) {
	b := newTestBus(t)
	target := addReadyConn(b, "org.example.target", "run_new")
	// A different app's ready run must not be a valid target run.
	addReadyConn(b, "org.example.other", "run_other")

	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
		routedStart("org.example.target", "run_other"),
	}}
	if err := b.Call(stream); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if code, _ := stream.endCode(t); code != codes.FailedPrecondition {
		t.Fatalf("foreign run code = %v, want FAILED_PRECONDITION", code)
	}

	stream = &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
		routedStart("org.example.target", "run_new"),
	}}
	done := make(chan error, 1)
	go func() { done <- b.Call(stream) }()

	var callID string
	select {
	case msg := <-target.out:
		call := msg.GetCall()
		if call == nil {
			t.Fatalf("first inbound message = %+v, want IncomingAppCall", msg)
		}
		callID = call.GetCallId()
	case <-time.After(2 * time.Second):
		t.Fatal("no inbound call dispatched")
	}
	b.handleReply(target, &frameworkv1.AppCallReply{
		CallId: callID,
		Result: &frameworkv1.AppCallReply_End{End: &frameworkv1.AppCallEnd{GrpcStatusCode: int32(codes.OK)}},
	})
	if err := <-done; err != nil {
		t.Fatalf("Call: %v", err)
	}
	if code, detail := stream.endCode(t); code != codes.OK {
		t.Fatalf("end = %v (%s), want OK", code, detail)
	}
}

func TestCallSystemAppRunMustMatch(t *testing.T) {
	b := newTestBus(t)
	if err := b.RegisterInternal("capsulad.system", "run_system", func(context.Context, string, string, []byte, func([]byte) error) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })

	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
		routedStart("capsulad.system", "run_other"),
	}}
	if err := b.Call(stream); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("mismatched system run = %v, want FAILED_PRECONDITION", err)
	}

	stream = &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
		routedStart("capsulad.system", "run_system"),
	}}
	if err := b.Call(stream); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if code, detail := stream.endCode(t); code != codes.OK {
		t.Fatalf("system end = %v (%s), want OK", code, detail)
	}
}

// A caller that resolved run_one and then sees the app replaced by run_two
// must not have its request delivered to run_two, even though the app id is
// unchanged. This is the descriptor-lookup-then-dispatch replacement case.
func TestCallRunReplacedAfterLookupIsNotRetargeted(t *testing.T) {
	b := newTestBus(t)
	old := addReadyConn(b, "org.example.target", "run_one")

	// The replacement: the old connection is gone before the call arrives.
	b.mu.Lock()
	delete(b.conns, old.runID)
	delete(b.byApp, old.appID)
	b.mu.Unlock()
	old.close()
	replacement := addReadyConn(b, "org.example.target", "run_two")

	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
		routedStart("org.example.target", "run_one"),
	}}
	if err := b.Call(stream); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if code, detail := stream.endCode(t); code != codes.FailedPrecondition {
		t.Fatalf("end = %v (%s), want FAILED_PRECONDITION", code, detail)
	}
	select {
	case msg := <-replacement.out:
		t.Fatalf("replacement run received the stale request: %+v", msg)
	default:
	}
}

func TestCallRejectsInvalidSupervisorIdentity(t *testing.T) {
	cases := []struct {
		name    string
		runID   string
		resolve func(string) (string, int, bool)
		want    codes.Code
	}{
		{"exited app-bound", "", func(string) (string, int, bool) { return "", 0, false }, codes.Unavailable},
		{"exited run-bound", "run_old", func(string) (string, int, bool) { return "", 0, false }, codes.FailedPrecondition},
		{"foreign identity", "run_old", func(string) (string, int, bool) { return "org.example.other", 1, true }, codes.FailedPrecondition},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBus(t)
			target := addReadyConn(b, "org.example.target", "run_old")
			b.resolve = tc.resolve
			stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
				routedStart(target.appID, tc.runID),
			}}
			if err := b.Call(stream); err != nil {
				t.Fatal(err)
			}
			if code, detail := stream.endCode(t); code != tc.want {
				t.Fatalf("end = %v (%s), want %v", code, detail, tc.want)
			}
			select {
			case msg := <-target.out:
				t.Fatalf("invalid run received %+v", msg)
			default:
			}
		})
	}
}

func TestCallRechecksIdentityBeforeRegistration(t *testing.T) {
	for _, runID := range []string{"", "run_old"} {
		t.Run("target_"+runID, func(t *testing.T) {
			b := newTestBus(t)
			target := addReadyConn(b, "org.example.target", "run_old")
			checks := 0
			b.resolve = func(string) (string, int, bool) {
				checks++
				return target.appID, 1, checks == 1
			}
			stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
				routedStart(target.appID, runID),
			}}
			if err := b.Call(stream); err != nil {
				t.Fatal(err)
			}
			want := codes.Unavailable
			if runID != "" {
				want = codes.FailedPrecondition
			}
			if code, detail := stream.endCode(t); code != want || (runID != "" && !strings.Contains(detail, "repeat interface discovery")) {
				t.Fatalf("end = %v (%s), want %v with rediscovery guidance for run-bound calls", code, detail, want)
			}
			if checks != 2 {
				t.Fatalf("identity checks = %d, want 2", checks)
			}
			if len(b.calls) != 0 {
				t.Fatal("stale call was registered")
			}
			select {
			case msg := <-target.out:
				t.Fatalf("exited run received %+v", msg)
			default:
			}
		})
	}
}

// A run-bound call to an in-process system app still goes through the
// declared-service authorizer; run binding never becomes an authorization
// bypass.
func TestInternalRunBindingDoesNotBypassServiceAuthorization(t *testing.T) {
	b := newTestBus(t)
	if err := b.RegisterInternal("capsulad.system", "run_system", func(context.Context, string, string, []byte, func([]byte) error) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{
		routedStart("capsulad.system", "run_system"),
	}}
	if err := b.Call(stream); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("no-authorizer call = %v, want PERMISSION_DENIED", err)
	}
}

func TestSupersededConnectionOwnsOnlyItsCalls(t *testing.T) {
	b := newTestBus(t)
	disconnected := make(chan string, 1)
	b.hooks.OnDisconnect = func(runID, _ string) { disconnected <- runID }
	old := addReadyConn(b, "app", "run")
	oldCall := &call{id: "old-call", target: old, done: make(chan struct{})}
	b.calls[oldCall.id] = oldCall
	replacement := addReadyConn(b, "app", "run")
	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "run")}}
	done := make(chan error, 1)
	go func() { done <- b.Call(stream) }()
	var callID string
	select {
	case msg := <-replacement.out:
		callID = msg.GetCall().GetCallId()
	case <-time.After(time.Second):
		t.Fatal("call not dispatched")
	}
	b.handleReply(old, &frameworkv1.AppCallReply{CallId: callID, Result: &frameworkv1.AppCallReply_End{End: &frameworkv1.AppCallEnd{GrpcStatusCode: int32(codes.Internal)}}})
	b.markReady(old)
	b.unregister(old)
	select {
	case <-oldCall.done:
		if code, _ := oldCall.result(); codes.Code(code) != codes.Unavailable {
			t.Fatalf("old call code = %v", codes.Code(code))
		}
	default:
		t.Fatal("old connection call was not failed")
	}
	select {
	case err := <-done:
		t.Fatalf("superseded connection ended replacement call: %v", err)
	case <-disconnected:
		t.Fatal("superseded connection reported run loss")
	default:
	}
	if current, ok := b.readyConn("app"); !ok || current != replacement {
		t.Fatal("superseded ready replaced current connection")
	}
	b.handleReply(replacement, &frameworkv1.AppCallReply{CallId: callID, Result: &frameworkv1.AppCallReply_End{End: &frameworkv1.AppCallEnd{GrpcStatusCode: int32(codes.OK)}}})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement call did not finish")
	}
	if code, _ := stream.endCode(t); code != codes.OK {
		t.Fatalf("replacement call code = %v", code)
	}
}

func TestSupersededReadyConnectionIsNotRoutable(t *testing.T) {
	b := newTestBus(t)
	old := addReadyConn(b, "app", "run")
	replacement := &conn{
		bus: b, runID: "run", appID: "app",
		out: make(chan *frameworkv1.AppInbound, 8), done: make(chan struct{}),
	}
	b.conns["run"] = replacement

	if _, ok := b.ReadyApp("app"); ok {
		t.Fatal("superseded connection reported ready")
	}
	if err := b.SendApp("app", &frameworkv1.AppInbound{}); err == nil {
		t.Fatal("sent event to superseded connection")
	}
	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "")}}
	if err := b.Call(stream); err != nil {
		t.Fatal(err)
	}
	if code, detail := stream.endCode(t); code != codes.Unavailable {
		t.Fatalf("end = %v (%s), want UNAVAILABLE", code, detail)
	}
	select {
	case msg := <-old.out:
		t.Fatalf("superseded connection received %+v", msg)
	default:
	}
	b.markReady(replacement)
	if run, ok := b.ReadyApp("app"); !ok || run != "run" {
		t.Fatalf("replacement readiness = %q, %v", run, ok)
	}
	if err := b.SendApp("app", &frameworkv1.AppInbound{}); err != nil {
		t.Fatalf("send to ready replacement: %v", err)
	}
	select {
	case <-replacement.out:
	default:
		t.Fatal("replacement did not receive event")
	}
}

type gatedCallStream struct {
	*fakeCallStream
	entered chan struct{}
	release chan struct{}
}

func (s *gatedCallStream) Recv() (*frameworkv1.RoutedCallRequest, error) {
	s.mu.Lock()
	hasRequest := len(s.requests) != 0
	s.mu.Unlock()
	if hasRequest {
		return s.fakeCallStream.Recv()
	}
	close(s.entered)
	<-s.release
	return nil, io.EOF
}

func TestInternalPendingCallInvalidatedOnRestart(t *testing.T) {
	b := newTestBus(t)
	b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
	invoked := make(chan struct{}, 1)
	handler := func(context.Context, string, string, []byte, func([]byte) error) error {
		invoked <- struct{}{}
		return nil
	}
	if err := b.RegisterInternal("app", "old", handler); err != nil {
		t.Fatal(err)
	}
	stream := &gatedCallStream{
		fakeCallStream: &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "old")}},
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	defer close(stream.release)
	done := make(chan error, 1)
	go func() { done <- b.Call(stream) }()
	select {
	case <-stream.entered:
	case <-time.After(time.Second):
		t.Fatal("call did not wait for request")
	}
	b.UnregisterInternal("app")
	if err := b.RegisterInternal("app", "new", handler); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("pending call error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pending call was not invalidated")
	}
	stale := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "old")}}
	if err := b.Call(stale); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stale call error = %v", err)
	}
	select {
	case <-invoked:
		t.Fatal("old call invoked a handler")
	default:
	}
}

func TestInternalCallRechecksLivenessBeforeHandlerAdmission(t *testing.T) {
	for _, runID := range []string{"", "run"} {
		t.Run("target_"+runID, func(t *testing.T) {
			b := newTestBus(t)
			b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
			var live atomic.Bool
			live.Store(true)
			b.resolve = func(string) (string, int, bool) { return "app", 1, live.Load() }
			invoked := make(chan struct{}, 1)
			if err := b.RegisterInternal("app", "run", func(context.Context, string, string, []byte, func([]byte) error) error {
				invoked <- struct{}{}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			stream := &gatedCallStream{
				fakeCallStream: &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", runID)}},
				entered: make(chan struct{}), release: make(chan struct{}),
			}
			done := make(chan error, 1)
			go func() { done <- b.Call(stream) }()
			select {
			case <-stream.entered:
			case <-time.After(time.Second):
				close(stream.release)
				t.Fatal("call did not wait for request")
			}
			// Model Stop publishing Stopping before its teardown hook runs.
			live.Store(false)
			close(stream.release)
			select {
			case err := <-done:
				if status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("call error = %v, want FAILED_PRECONDITION", err)
				}
			case <-time.After(time.Second):
				t.Fatal("call did not finish")
			}
			select {
			case <-invoked:
				t.Fatal("stopping app handler was invoked")
			default:
			}
		})
	}
}

func TestStartVariantsFailClosed(t *testing.T) {
	b := newTestBus(t)
	target := addReadyConn(b, "app", "run")
	bound := routedStart("app", "run")
	wire, err := proto.Marshal(bound)
	if err != nil {
		t.Fatal(err)
	}
	number, typ, n := protowire.ConsumeTag(wire)
	if n < 0 || number != 4 || typ != protowire.BytesType {
		t.Fatalf("run_start wire tag = %d, %v", number, typ)
	}
	// An old schema recognizes only fields 1–3; its decoder retains field 4
	// as unknown and exposes no legacy start, so the old dispatch rejects it.
	oldDecoded := &frameworkv1.RoutedCallRequest{}
	oldDecoded.ProtoReflect().SetUnknown(wire)
	if oldDecoded.GetStart() != nil {
		t.Fatal("old decoder exposed a legacy start")
	}
	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{oldDecoded}}
	if err := b.Call(stream); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown start error = %v", err)
	}
	legacyWithRun := routedStart("app", "")
	legacyWithRun.GetStart().TargetRunId = "run"
	missingRun := routedStart("app", "run")
	missingRun.GetRunStart().TargetRunId = ""
	for _, req := range []*frameworkv1.RoutedCallRequest{legacyWithRun, missingRun} {
		stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{req}}
		if err := b.Call(stream); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid start error = %v", err)
		}
	}
	select {
	case msg := <-target.out:
		t.Fatalf("invalid start dispatched: %v", msg)
	default:
	}
	legacy := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "")}}
	done := make(chan error, 1)
	go func() { done <- b.Call(legacy) }()
	select {
	case msg := <-target.out:
		b.handleReply(target, &frameworkv1.AppCallReply{CallId: msg.GetCall().GetCallId(), Result: &frameworkv1.AppCallReply_End{End: &frameworkv1.AppCallEnd{}}})
	case <-time.After(time.Second):
		t.Fatal("legacy call was not dispatched")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code, _ := legacy.endCode(t); code != codes.OK {
		t.Fatalf("legacy call code = %v", code)
	}
}

func TestInternalActiveCallStopsBeforeUnregisterReturns(t *testing.T) {
	b := newTestBus(t)
	b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
	entered := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	if err := b.RegisterInternal("app", "old", func(ctx context.Context, _, _ string, _ []byte, _ func([]byte) error) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stream := &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "old")}}
	done := make(chan error, 1)
	go func() { done <- b.Call(stream) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("handler did not start")
	}
	stopped := make(chan struct{})
	go func() { b.UnregisterInternal("app"); close(stopped) }()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("handler context was not canceled")
	}
	select {
	case <-stopped:
		t.Fatal("unregister returned before handler exited")
	default:
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("unregister did not finish")
	}
	if err := <-done; status.Code(err) != codes.Unavailable {
		t.Fatalf("active call error = %v", err)
	}
}

type blockedSendStream struct {
	*fakeCallStream
	entered chan struct{}
	release chan struct{}
}

func (s *blockedSendStream) Send(*frameworkv1.RoutedCallResponse) error {
	close(s.entered)
	<-s.release
	return nil
}

func TestInternalUnregisterDoesNotWaitForBlockedWatchWrite(t *testing.T) {
	b := newTestBus(t)
	b.SetInternalAuthorizer(func(context.Context, string, string) error { return nil })
	if err := b.RegisterInternal("app", "old", func(_ context.Context, _, _ string, _ []byte, emit func([]byte) error) error {
		return emit([]byte("snapshot"))
	}); err != nil {
		t.Fatal(err)
	}
	stream := &blockedSendStream{
		fakeCallStream: &fakeCallStream{ctx: context.Background(), requests: []*frameworkv1.RoutedCallRequest{routedStart("app", "old")}},
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	defer close(stream.release)
	done := make(chan error, 1)
	go func() { done <- b.Call(stream) }()
	select {
	case <-stream.entered:
	case <-time.After(time.Second):
		t.Fatal("watch did not attempt to write")
	}
	stopped := make(chan struct{})
	go func() { b.UnregisterInternal("app"); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("unregister blocked on the caller's response write")
	}
	select {
	case err := <-done:
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("call error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("call did not end after unregister")
	}
}
