package webui

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"

	ringv1 "capsulad/gen/go/capsulad/contracts/ring/v1"
	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type mcpControlFixture struct {
	frameworkv1.UnimplementedSensorServiceServer
	frameworkv1.UnimplementedSettingsServiceServer
	frameworkv1.UnimplementedApplicationConfigurationServiceServer
	frameworkv1.UnimplementedAppBusServiceServer
	action *frameworkv1.TriggerAppActionRequest
	update *ringv1.UpdateSettingsRequest
}

func (*mcpControlFixture) ListSensors(context.Context, *frameworkv1.ListSensorsRequest) (*frameworkv1.ListSensorsResponse, error) {
	return &frameworkv1.ListSensorsResponse{Sensors: []*frameworkv1.SensorInfo{{SensorId: "lux", Unit: "lx"}}}, nil
}
func (*mcpControlFixture) ReadSensor(_ context.Context, req *frameworkv1.ReadSensorRequest) (*frameworkv1.SensorSample, error) {
	return &frameworkv1.SensorSample{SensorId: req.SensorId, Value: 42, Unit: "lx"}, nil
}
func (*mcpControlFixture) GetSettings(context.Context, *frameworkv1.GetSettingsRequest) (*frameworkv1.SettingsSnapshot, error) {
	return &frameworkv1.SettingsSnapshot{Values: &frameworkv1.UserSettings{DefaultAssistantAppId: "org.example.assistant"}}, nil
}
func (f *mcpControlFixture) TriggerAction(_ context.Context, req *frameworkv1.TriggerAppActionRequest) (*frameworkv1.TriggerAppActionResult, error) {
	f.action = req
	return &frameworkv1.TriggerAppActionResult{ActionInvocationId: "invocation"}, nil
}
func (f *mcpControlFixture) Call(stream grpc.BidiStreamingServer[frameworkv1.RoutedCallRequest, frameworkv1.RoutedCallResponse]) error {
	var start *frameworkv1.RoutedCallStart
	var body []byte
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if req.GetStart() != nil {
			start = req.GetStart()
		}
		if req.GetRequestMessage() != nil {
			body = req.GetRequestMessage()
		}
	}
	if start.GetTargetAppId() != ringAppID || start.GetGrpcService() != ringServiceAPI {
		return io.ErrUnexpectedEOF
	}
	if start.GetRpcName() == "UpdateSettings" {
		f.update = &ringv1.UpdateSettingsRequest{}
		if err := proto.Unmarshal(body, f.update); err != nil {
			return err
		}
	}
	response, err := proto.Marshal(&ringv1.RingSettingsSnapshot{Revision: 7, Values: &ringv1.RingSettings{Effect: "pulse"}})
	if err != nil {
		return err
	}
	if err := stream.Send(&frameworkv1.RoutedCallResponse{Message: &frameworkv1.RoutedCallResponse_ResponseMessage{ResponseMessage: response}}); err != nil {
		return err
	}
	return stream.Send(&frameworkv1.RoutedCallResponse{Message: &frameworkv1.RoutedCallResponse_End{End: &frameworkv1.AppCallEnd{}}})
}

func TestMCPControlsFixedRPCs(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	f := &mcpControlFixture{}
	frameworkv1.RegisterSensorServiceServer(server, f)
	frameworkv1.RegisterSettingsServiceServer(server, f)
	frameworkv1.RegisterApplicationConfigurationServiceServer(server, f)
	frameworkv1.RegisterAppBusServiceServer(server, f)
	go server.Serve(lis)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///mcp-controls", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	s := &Server{Conn: conn}
	cases := []struct {
		name    string
		args    string
		handler func(context.Context, *Server, *mcpSession, json.RawMessage) (*mcpToolResult, *mcpError)
	}{
		{"list", `{}`, mcpListSensors}, {"read", `{"sensor_id":"lux"}`, mcpReadSensor},
		{"get ring", `{}`, mcpRingGet}, {"update ring", `{"expected_revision":"7","values":{"effect":"pulse"},"update_fields":["effect"]}`, mcpRingUpdate},
		{"dismiss", `{}`, mcpDismiss},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, rpcErr := tc.handler(context.Background(), s, nil, json.RawMessage(tc.args))
			if rpcErr != nil || result == nil || result.IsError {
				t.Fatalf("result=%v error=%v", result, rpcErr)
			}
		})
	}
	if f.action.GetAppId() != "org.example.assistant" || f.action.GetActionId() != "dismiss" {
		t.Fatalf("action=%v", f.action)
	}
	if f.update.GetExpectedRevision() != 7 || f.update.GetValues().GetEffect() != "pulse" || len(f.update.GetUpdateFields()) != 1 {
		t.Fatalf("update=%v", f.update)
	}
}
