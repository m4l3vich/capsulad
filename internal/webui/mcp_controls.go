package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	ringv1 "capsulad/gen/go/capsulad/contracts/ring/v1"
	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/websecurity"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func mcpControlTools() []mcpTool {
	ringUpdateSchema := mcpSchemaForMessage(&ringv1.UpdateSettingsRequest{})
	ringUpdateSchema["required"] = []string{"expected_revision", "values", "update_fields"}
	return []mcpTool{
		readTool("ring_get_settings", websecurity.ScopeAssistant, "Read the built-in ring settings and revision.", objectSchema(map[string]any{}), mcpRingGet),
		readTool("ring_update_settings", websecurity.ScopeAssistant, "Update built-in ring settings with expected_revision and explicit update_fields. Read the current revision first.", ringUpdateSchema, mcpRingUpdate),
		readTool("list_sensors", websecurity.ScopeAssistant, "List available sensor IDs and units.", objectSchema(map[string]any{}), mcpListSensors),
		readTool("read_sensor", websecurity.ScopeAssistant, "Read one available sensor by ID.", objectSchema(map[string]any{"sensor_id": strProp("sensor ID from list_sensors")}, "sensor_id"), mcpReadSensor),
		readTool("dismiss", websecurity.ScopeAssistant, "Request dismissal of the currently selected assistant's active turn. Clock alerts use clock_command dismiss_alert.", objectSchema(map[string]any{}), mcpDismiss),
	}
}

func mcpEmptyArgs(args json.RawMessage) *mcpError {
	var in struct{}
	if err := strictJSON(args, &in); err != nil {
		return mcpInvalidParams(err)
	}
	return nil
}

func mcpRingCall(ctx context.Context, s *Server, method string, req, out proto.Message) (*mcpToolResult, *mcpError) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := s.routedProtoCall(ctx, ringAppID, ringServiceAPI, method, req)
	if err != nil {
		return mcpToolFailure(classifyError(err), rpcMessage(err))
	}
	if err := proto.Unmarshal(raw, out); err != nil {
		return nil, &mcpError{Code: mcpCodeInternal, Message: "invalid ring response"}
	}
	return mcpProtoResult(out)
}

func mcpRingGet(ctx context.Context, s *Server, _ *mcpSession, args json.RawMessage) (*mcpToolResult, *mcpError) {
	if err := mcpEmptyArgs(args); err != nil {
		return nil, err
	}
	return mcpRingCall(ctx, s, "GetSettings", &ringv1.GetSettingsRequest{}, &ringv1.RingSettingsSnapshot{})
}

func mcpRingUpdate(ctx context.Context, s *Server, _ *mcpSession, args json.RawMessage) (*mcpToolResult, *mcpError) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(args, &raw); err != nil || raw == nil {
		return nil, mcpInvalidParams(fmt.Errorf("arguments must be an object"))
	}
	for field := range raw {
		if field != "expected_revision" && field != "values" && field != "update_fields" {
			return nil, mcpInvalidParams(fmt.Errorf("unknown field %q", field))
		}
	}
	var req ringv1.UpdateSettingsRequest
	if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(args, &req); err != nil {
		return nil, mcpInvalidParams(err)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw["values"], &values); err != nil || values == nil || req.Values == nil || len(req.UpdateFields) == 0 || req.ExpectedRevision == 0 {
		return nil, mcpInvalidParams(fmt.Errorf("expected_revision, values and nonempty update_fields are required"))
	}
	allowed := []string{"effect", "palette", "brightness", "speed", "schedule_enabled", "schedule_start", "schedule_end", "extend_to_indicator"}
	for _, field := range req.UpdateFields {
		value, ok := values[field]
		if !slices.Contains(allowed, field) || !ok || string(value) == "null" {
			return nil, mcpInvalidParams(fmt.Errorf("update field %q requires an explicit value", field))
		}
	}
	for field := range values {
		if !slices.Contains(req.UpdateFields, field) {
			return nil, mcpInvalidParams(fmt.Errorf("value %q is not in update_fields", field))
		}
	}
	return mcpRingCall(ctx, s, "UpdateSettings", &req, &ringv1.RingSettingsSnapshot{})
}

func mcpListSensors(ctx context.Context, s *Server, _ *mcpSession, args json.RawMessage) (*mcpToolResult, *mcpError) {
	if err := mcpEmptyArgs(args); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := frameworkv1.NewSensorServiceClient(s.Conn).ListSensors(ctx, &frameworkv1.ListSensorsRequest{})
	if err != nil {
		return mcpToolFailure(classifyError(err), rpcMessage(err))
	}
	return mcpProtoResult(res)
}

func mcpReadSensor(ctx context.Context, s *Server, _ *mcpSession, args json.RawMessage) (*mcpToolResult, *mcpError) {
	var in struct {
		SensorID string `json:"sensor_id"`
	}
	if err := strictJSON(args, &in); err != nil {
		return nil, mcpInvalidParams(err)
	}
	in.SensorID = strings.TrimSpace(in.SensorID)
	if in.SensorID == "" {
		return nil, mcpInvalidParams(fmt.Errorf("sensor_id is required"))
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := frameworkv1.NewSensorServiceClient(s.Conn).ReadSensor(ctx, &frameworkv1.ReadSensorRequest{SensorId: in.SensorID})
	if err != nil {
		return mcpToolFailure(classifyError(err), rpcMessage(err))
	}
	return mcpProtoResult(res)
}

func mcpDismiss(ctx context.Context, s *Server, _ *mcpSession, args json.RawMessage) (*mcpToolResult, *mcpError) {
	if err := mcpEmptyArgs(args); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	settings, err := frameworkv1.NewSettingsServiceClient(s.Conn).GetSettings(ctx, &frameworkv1.GetSettingsRequest{})
	if err != nil {
		return mcpToolFailure(classifyError(err), rpcMessage(err))
	}
	app := strings.TrimSpace(settings.GetValues().GetDefaultAssistantAppId())
	if app == "" {
		return mcpToolFailure(errUnavailable, "no assistant is selected")
	}
	res, err := frameworkv1.NewApplicationConfigurationServiceClient(s.Conn).TriggerAction(ctx, &frameworkv1.TriggerAppActionRequest{AppId: app, ActionId: "dismiss"})
	if err != nil {
		return mcpToolFailure(classifyError(err), rpcMessage(err))
	}
	return mcpProtoResult(res)
}
