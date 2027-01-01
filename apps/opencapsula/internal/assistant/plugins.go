package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/sdk/capsulad"
)

// The OpenCapsule server offers a device's hello.plugin_tools to the model and
// forwards a call back as a Command whose action is the tool name. The app uses
// that public extension for the capabilities the server's built-in tool catalog
// does not expose (display, ring reset, sensors) and for the framework's public
// app-callable operations. It is a built-in bridge: no downloaded plugin
// process and no server mutation are involved.
const (
	pluginID = "capsulad"

	toolAppsList          = "apps_list"
	toolAppsDescribe      = "apps_describe"
	toolAppsCall          = "apps_call"
	toolFrameworkServices = "framework_services"
	toolFrameworkCall     = "framework_call"
	toolDisplayShow       = "display_show"
	toolDisplayReset      = "display_reset"
	toolRingReset         = "ring_reset"
	toolSensorsGet        = "sensors_get"
)

const (
	pluginCallTimeout = 8 * time.Second
	maxToolArgs       = 64 << 10
	maxToolResult     = 256 << 10
	maxDeclaredApps   = 128
	maxAppMethods     = 128
)

// pluginTools is the deterministic tool announcement for Hello. Display and
// ring tools are present only when the framework reports the hardware.
func pluginTools(hardware surfaceHardware) []protocol.PluginTool {
	tools := []protocol.PluginTool{
		{
			Plugin: pluginID, Name: toolAppsList,
			Description: "Lists installed applications and declared local interfaces, including availability. Use it before apps_describe.",
		},
		{
			Plugin: pluginID, Name: toolAppsDescribe,
			Description: "Describes one declared local application interface: its documentation, methods, summaries, semantics and the run_id to pass to apps_call. Use apps_list first.",
			Params: []protocol.PluginParam{
				{Name: "app_id", Type: "string", Description: "Target application id from apps_list.", Required: true},
				{Name: "service", Type: "string", Description: "Declared gRPC service name from apps_list.", Required: true},
			},
		},
		{
			Plugin: pluginID, Name: toolAppsCall,
			Description: "Calls one unary method on a declared local application interface. Pass app_id, service and method from apps_describe and the exact run_id it reported; a replaced or stopped app run is refused rather than receiving a request encoded for an older interface. Arguments and results are protobuf JSON.",
			Params: []protocol.PluginParam{
				{Name: "app_id", Type: "string", Description: "Target application id from apps_list.", Required: true},
				{Name: "service", Type: "string", Description: "Declared gRPC service name from apps_list.", Required: true},
				{Name: "method", Type: "string", Description: "Unary method name from apps_describe.", Required: true},
				{Name: "run_id", Type: "string", Description: "Exact run_id reported by apps_describe while that interface was read.", Required: true},
				{Name: "args_json", Type: "string", Description: "Optional JSON object with the protobuf JSON request fields."},
			},
		},
		{
			Plugin: pluginID, Name: toolFrameworkServices,
			Description: "Lists the framework operations this app may call without administrator rights, with their method names and argument hints.",
		},
		{
			Plugin: pluginID, Name: toolFrameworkCall,
			Description: "Calls one unary framework operation listed by framework_services, including explicitly targeted Bluetooth media control. Administrator-only and session-owned operations are excluded.",
			Params: []protocol.PluginParam{
				{Name: "service", Type: "string", Description: "Framework service from framework_services.", Required: true},
				{Name: "method", Type: "string", Description: "Method from framework_services.", Required: true},
				{Name: "args_json", Type: "string", Description: "Optional JSON object with the protobuf JSON request fields."},
			},
		},
	}
	if hardware.digits > 0 {
		tools = append(tools,
			protocol.PluginTool{
				Plugin: pluginID, Name: toolDisplayShow,
				Description: "Shows text, a clock or an awake/sleepy face on the speaker's segment display for a while, or returns it to the face baseline. Display brightness is framework-owned and cannot be changed.",
				Params: []protocol.PluginParam{
					{Name: "mode", Type: "string", Description: "One of text, clock, face, sleep, wake, off.", Enum: []string{"text", "clock", "face", "sleep", "wake", "off"}},
					{Name: "text", Type: "string", Description: "Latin letters, digits and signs for mode=text."},
					{Name: "seconds", Type: "integer", Description: "How long to keep it, default 600; 0 to 43200.", Minimum: numberPtr(0), Maximum: numberPtr(43200)},
				},
			},
			protocol.PluginTool{
				Plugin: pluginID, Name: toolDisplayReset,
				Description: "Releases this app's temporary display override and restores the configured display baseline.",
			},
		)
	}
	if hardware.rgbRing {
		tools = append(tools, protocol.PluginTool{
			Plugin: pluginID, Name: toolRingReset,
			Description: "Releases this app's temporary ring light override and restores the configured ring baseline.",
		})
	}
	tools = append(tools, protocol.PluginTool{
		Plugin: pluginID, Name: toolSensorsGet,
		Description: "Reports available display and ring hardware, calibrated ambient light when available, effective microphone mute, assistant turn state and pending or visible display/ring overrides.",
	})
	return tools
}

func numberPtr(v float64) *float64 { return &v }

// normalizePluginCommand maps a plugin-tool command onto the device action the
// existing admission and surface code already understands. Bridge tools
// (apps_* and framework_*) keep their names and are handled separately.
func normalizePluginCommand(c *protocol.Command) *protocol.Command {
	if c == nil {
		return nil
	}
	action := ""
	args := c.Args
	switch c.Action {
	case toolDisplayShow:
		action = commands.ActionDisplayShow
		args = make(map[string]any, len(c.Args)+1)
		for key, value := range c.Args {
			args[key] = value
		}
		if _, ok := args["seconds"]; !ok {
			args["seconds"] = float64(600)
		}
	case toolDisplayReset:
		action = commands.ActionDisplayReset
	case toolRingReset:
		action = commands.ActionRingReset
	case toolSensorsGet:
		action = commands.ActionSensorsGet
	default:
		return c
	}
	copy := *c
	copy.Action = action
	copy.Args = args
	return &copy
}

func numericArg(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// isBridgeTool reports whether name is served by the app itself instead of
// mapping onto a device action.
func isBridgeTool(name string) bool {
	return name == toolAppsList || name == toolAppsDescribe || name == toolAppsCall ||
		name == toolFrameworkServices || name == toolFrameworkCall
}

func isPluginTool(name string) bool {
	return isBridgeTool(name) || name == toolDisplayShow || name == toolDisplayReset ||
		name == toolRingReset || name == toolSensorsGet
}

// executeBridgeTool handles the plugin tools that are not simple aliases of a
// device action. The bool reports whether the command was one of them.
func (s *session) executeBridgeTool(ctx context.Context, c *protocol.Command) (map[string]any, bool, error) {
	switch c.Action {
	case toolAppsList:
		data, err := listApplications(ctx, s.a.client)
		return data, true, err
	case toolAppsDescribe:
		appID, err := stringArg(c, "app_id")
		if err != nil {
			return nil, true, err
		}
		service, err := stringArg(c, "service")
		if err != nil {
			return nil, true, err
		}
		data, err := describeApplication(ctx, s.a.client, appID, service)
		return data, true, err
	case toolAppsCall:
		data, err := s.callApplication(ctx, s.a.client, c)
		return data, true, err
	case toolFrameworkServices:
		return frameworkServiceCatalog(), true, nil
	case toolFrameworkCall:
		data, err := callFramework(ctx, s.a.client, c)
		return data, true, err
	default:
		return nil, false, nil
	}
}

func stringArg(c *protocol.Command, key string) (string, error) {
	value, ok := c.String(key)
	value = strings.TrimSpace(value)
	if !ok || value == "" {
		return "", fmt.Errorf("%s requires %s", c.Action, key)
	}
	if len(value) > 256 {
		return "", fmt.Errorf("%s %s is too long", c.Action, key)
	}
	return value, nil
}

type declaredInterface struct {
	AppID     string `json:"appId"`
	RunID     string `json:"runId"`
	Service   string `json:"grpcService"`
	Version   string `json:"interfaceVersion"`
	Available bool   `json:"available"`
	Summary   string `json:"summary"`
}

type installedApplication struct {
	AppID        string   `json:"appId"`
	DisplayName  string   `json:"displayName"`
	Version      string   `json:"version"`
	SystemApp    bool     `json:"systemApp"`
	CanUninstall bool     `json:"canUninstall"`
	Provides     []string `json:"provides"`
	Interfaces   []struct {
		Service string `json:"grpcService"`
		Version string `json:"interfaceVersion"`
		Summary string `json:"summary"`
	} `json:"interfaces"`
}

// listApplications combines installed packages with the live availability that
// only AppInterfaceService reports. Both calls are open to any local caller;
// ListRuns for other apps is not, so it is not used.
func listApplications(ctx context.Context, caller jsonCaller) (map[string]any, error) {
	var apps struct {
		Applications []installedApplication `json:"applications"`
	}
	if err := caller.CallJSON(ctx, "", "capsulad.framework.v1.ApplicationService", "ListApplications", nil, &apps, pluginCallTimeout); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var interfaces struct {
		Interfaces []declaredInterface `json:"interfaces"`
	}
	if err := caller.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces", map[string]any{"runningOnly": false}, &interfaces, pluginCallTimeout); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	available := make(map[string]declaredInterface, len(interfaces.Interfaces))
	for _, iface := range interfaces.Interfaces {
		available[iface.AppID+"\x00"+iface.Service] = iface
	}
	if len(apps.Applications) > maxDeclaredApps {
		apps.Applications = apps.Applications[:maxDeclaredApps]
	}
	out := make([]map[string]any, 0, len(apps.Applications))
	for _, app := range apps.Applications {
		interfaces := make([]map[string]any, 0, len(app.Interfaces))
		for _, declared := range app.Interfaces {
			live := available[app.AppID+"\x00"+declared.Service]
			interfaces = append(interfaces, map[string]any{
				"service":   declared.Service,
				"version":   declared.Version,
				"summary":   declared.Summary,
				"run_id":    live.RunID,
				"available": live.Available,
			})
		}
		out = append(out, map[string]any{
			"app_id":        app.AppID,
			"name":          app.DisplayName,
			"version":       app.Version,
			"system_app":    app.SystemApp,
			"can_uninstall": app.CanUninstall,
			"provides":      app.Provides,
			"interfaces":    interfaces,
		})
	}
	result := map[string]any{"apps": out}
	if err := checkResultSize(result); err != nil {
		return nil, err
	}
	return result, nil
}

type appMethod struct {
	RPCName             string `json:"rpcName"`
	Summary             string `json:"summary"`
	SemanticsMarkdown   string `json:"semanticsMarkdown"`
	RequestExampleJSON  string `json:"requestExampleJson"`
	ResponseExampleJSON string `json:"responseExampleJson"`
}

type describedInterface struct {
	Info struct {
		AppID     string `json:"appId"`
		RunID     string `json:"runId"`
		Service   string `json:"grpcService"`
		Version   string `json:"interfaceVersion"`
		Available bool   `json:"available"`
		Summary   string `json:"summary"`
	} `json:"info"`
	FileDescriptorSet     []byte      `json:"fileDescriptorSet"`
	DocumentationMarkdown string      `json:"documentationMarkdown"`
	Methods               []appMethod `json:"methods"`
}

func findDeclaredInterface(ctx context.Context, caller jsonCaller, appID, service string) (declaredInterface, error) {
	var interfaces struct {
		Interfaces []declaredInterface `json:"interfaces"`
	}
	if err := caller.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "ListInterfaces",
		map[string]any{"appId": appID}, &interfaces, pluginCallTimeout); err != nil {
		return declaredInterface{}, err
	}
	for _, iface := range interfaces.Interfaces {
		if iface.AppID == appID && iface.Service == service {
			return iface, nil
		}
	}
	return declaredInterface{}, fmt.Errorf("application %s does not declare %s", appID, service)
}

// readInterface returns both the discovery row and the described contract.
// The two calls are separate RPCs, so a run replacement between them is
// explicit: the pair is rejected instead of mixing an old run id with a new
// descriptor. apps_call then binds its request to described.Info.RunID and
// lets the daemon reject a run that changed again after discovery.
func readInterface(ctx context.Context, caller jsonCaller, appID, service string) (declaredInterface, describedInterface, error) {
	iface, err := findDeclaredInterface(ctx, caller, appID, service)
	if err != nil {
		return declaredInterface{}, describedInterface{}, err
	}
	var described describedInterface
	if err := caller.CallJSON(ctx, "", "capsulad.framework.v1.AppInterfaceService", "DescribeInterface",
		map[string]any{"appId": appID, "grpcService": service}, &described, pluginCallTimeout); err != nil {
		return declaredInterface{}, describedInterface{}, err
	}
	if err := ctx.Err(); err != nil {
		return declaredInterface{}, describedInterface{}, err
	}
	if described.Info.AppID != "" && described.Info.AppID != appID {
		return declaredInterface{}, describedInterface{}, fmt.Errorf("interface description returned app %s, expected %s", described.Info.AppID, appID)
	}
	if described.Info.Service != "" && described.Info.Service != service {
		return declaredInterface{}, describedInterface{}, fmt.Errorf("interface description returned service %s, expected %s", described.Info.Service, service)
	}
	if described.Info.RunID != iface.RunID {
		return declaredInterface{}, describedInterface{}, fmt.Errorf("application %s restarted while its interface was read; describe it again", appID)
	}
	return iface, described, nil
}

func describeApplication(ctx context.Context, caller jsonCaller, appID, service string) (map[string]any, error) {
	iface, described, err := readInterface(ctx, caller, appID, service)
	if err != nil {
		return nil, err
	}
	methods := make([]map[string]any, 0, len(described.Methods))
	for i, method := range described.Methods {
		if i == maxAppMethods {
			break
		}
		entry := map[string]any{"method": method.RPCName, "summary": method.Summary, "semantics": method.SemanticsMarkdown, "request_example_json": method.RequestExampleJSON, "response_example_json": method.ResponseExampleJSON}
		methods = append(methods, entry)
	}
	result := map[string]any{
		"app_id":         appID,
		"service":        service,
		"version":        iface.Version,
		"run_id":         described.Info.RunID,
		"available":      iface.Available && described.Info.Available,
		"summary":        iface.Summary,
		"documentation":  described.DocumentationMarkdown,
		"has_descriptor": len(described.FileDescriptorSet) > 0,
		"methods":        methods,
	}
	if err := checkResultSize(result); err != nil {
		return nil, err
	}
	return result, nil
}

// appCallClient is the small slice of the SDK apps_call needs. Each call uses
// a fresh client so the target's descriptor set is registered in a fresh
// native pool: a later replacement run with the same service and method
// cannot be resolved against an earlier call's schema.
type appCallClient interface {
	RegisterDescriptors([]byte) error
	CallJSONToRun(ctx context.Context, targetAppID, targetRunID, service, rpc string,
		request, response any, timeout time.Duration) error
	Close() error
}

var dialAppCall = func(ctx context.Context, env capsulad.Env) (appCallClient, error) {
	return capsulad.Connect(ctx, env)
}

func hasMethod(methods []appMethod, name string) bool {
	for _, method := range methods {
		if method.RPCName == name {
			return true
		}
	}
	return false
}

// callApplication serves apps_call: one unary method on a declared interface
// of another installed app, bound to the run_id the caller observed. The app
// never exposes an administrator surface here; only the target's own declared
// schema and methods are reachable, and the daemon still applies its
// app-bus authorization.
func (s *session) callApplication(ctx context.Context, caller jsonCaller, c *protocol.Command) (map[string]any, error) {
	appID, err := stringArg(c, "app_id")
	if err != nil {
		return nil, err
	}
	service, err := stringArg(c, "service")
	if err != nil {
		return nil, err
	}
	method, err := stringArg(c, "method")
	if err != nil {
		return nil, err
	}
	runID, err := stringArg(c, "run_id")
	if err != nil {
		return nil, err
	}
	args, err := objectArgs(c)
	if err != nil {
		return nil, err
	}
	iface, described, err := readInterface(ctx, caller, appID, service)
	if err != nil {
		return nil, err
	}
	if !iface.Available || described.Info.RunID == "" {
		return nil, fmt.Errorf("application %s interface %s is not currently available", appID, service)
	}
	if described.Info.RunID != runID {
		return nil, fmt.Errorf("application %s run changed since apps_describe (current %s); describe the interface again", appID, described.Info.RunID)
	}
	if !hasMethod(described.Methods, method) {
		return nil, fmt.Errorf("application %s interface %s does not declare method %s", appID, service, method)
	}
	if len(described.FileDescriptorSet) == 0 {
		return nil, fmt.Errorf("application %s interface %s publishes no descriptor; apps_call requires protobuf JSON", appID, service)
	}
	callCtx, cancel := context.WithTimeout(ctx, pluginCallTimeout)
	defer cancel()
	client, err := dialAppCall(callCtx, s.a.env)
	if err != nil {
		return nil, fmt.Errorf("open app-call connection: %w", err)
	}
	defer client.Close()
	if err := client.RegisterDescriptors(described.FileDescriptorSet); err != nil {
		return nil, fmt.Errorf("register %s descriptor: %w", service, err)
	}
	var result any
	if err := client.CallJSONToRun(callCtx, appID, described.Info.RunID, service, method,
		args, &result, pluginCallTimeout); err != nil {
		return nil, err
	}
	out := map[string]any{
		"app_id":  appID,
		"service": service,
		"method":  method,
		"run_id":  described.Info.RunID,
		"result":  result,
	}
	if err := checkResultSize(out); err != nil {
		return nil, err
	}
	return out, nil
}

func objectArgs(c *protocol.Command) (json.RawMessage, error) {
	value, present := c.Args["args_json"]
	if !present {
		return json.RawMessage(`{}`), nil
	}
	raw, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%s args_json must be a JSON object encoded as a string", c.Action)
	}
	if strings.TrimSpace(raw) == "" {
		return json.RawMessage(`{}`), nil
	}
	if len(raw) > maxToolArgs {
		return nil, fmt.Errorf("%s args_json is too large", c.Action)
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil, fmt.Errorf("%s args_json is not a JSON object: %w", c.Action, err)
	}
	if args == nil {
		return json.RawMessage(`{}`), nil
	}
	return json.RawMessage(raw), nil
}

func checkResultSize(result any) error {
	encoded, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode tool result: %w", err)
	}
	if len(encoded) > maxToolResult {
		return fmt.Errorf("tool result is %d bytes; the limit is %d", len(encoded), maxToolResult)
	}
	return nil
}

type frameworkMethod struct {
	Service     string `json:"service"`
	Method      string `json:"method"`
	Description string `json:"description"`
}

type frameworkService struct {
	Service string            `json:"service"`
	Methods []frameworkMethod `json:"methods"`
}

// frameworkMethods lists unary operations usable from an assistant turn without
// administrative authority or access to this app's private session resources.
var frameworkMethods = []frameworkService{
	{Service: "capsulad.framework.v1.DeviceService", Methods: []frameworkMethod{
		{Method: "GetInfo", Description: "Device identity, firmware and backend availability. No arguments."},
		{Method: "ListResources", Description: "Advertised segment, ring, touch and audio resources. No arguments."},
	}},
	{Service: "capsulad.framework.v1.RoutingService", Methods: []frameworkMethod{
		{Method: "GetRouting", Description: "Current owner and captures for one resource. Arguments: {\"resourceId\":\"...\"}."},
	}},
	{Service: "capsulad.framework.v1.PresentationService", Methods: []frameworkMethod{
		{Method: "ListPresets", Description: "Built-in effects and faces for a resource. Arguments: {\"resourceId\":\"...\"}."},
	}},
	{Service: "capsulad.framework.v1.AudioService", Methods: []frameworkMethod{
		{Method: "ListEndpoints", Description: "Audio endpoints and supported formats. No arguments."},
		{Method: "GetAudioState", Description: "Master volume position, output mute and microphone mute. No arguments."},
	}},
	{Service: "capsulad.framework.v1.AssistantService", Methods: []frameworkMethod{
		{Method: "ListWakewordModels", Description: "Installed wakeword models. No arguments."},
	}},
	{Service: "capsulad.framework.v1.ApplicationService", Methods: []frameworkMethod{
		{Method: "ListApplications", Description: "Installed applications with manifest metadata. No arguments."},
		{Method: "ListRuntimes", Description: "Application runtimes the daemon can run. No arguments."},
		{Method: "GetBinaryProvenance", Description: "Computed provenance status for one app. Arguments: {\"appId\":\"...\"}."},
		{Method: "ListRuns", Description: "Runs of this app only; other apps' runs are refused by the daemon. Arguments: {\"appId\":\"org.capsulad.opencapsula\"} or {}."},
	}},
	{Service: "capsulad.framework.v1.ApplicationConfigurationService", Methods: []frameworkMethod{
		{Method: "Describe", Description: "Declared settings and actions of an app, without values. Arguments: {\"appId\":\"...\"}."},
	}},
	{Service: "capsulad.framework.v1.AppInterfaceService", Methods: []frameworkMethod{
		{Method: "ListInterfaces", Description: "Declared interfaces across apps. Arguments: {\"appId\":\"...\",\"runningOnly\":true}."},
		{Method: "DescribeInterface", Description: "Descriptor, methods and documentation for one declared interface. Arguments: {\"appId\":\"...\",\"grpcService\":\"...\"}."},
	}},
	{Service: "capsulad.framework.v1.SensorService", Methods: []frameworkMethod{
		{Method: "ListSensors", Description: "Sensors exposed by the backend. No arguments."},
		{Method: "ReadSensor", Description: "One sensor sample. Arguments: {\"sensorId\":\"...\"}."},
	}},
	{Service: "capsulad.framework.v1.SystemService", Methods: []frameworkMethod{
		{Method: "GetStatus", Description: "Daemon uptime, boot id and version. No arguments."},
		{Method: "GetBluetoothStatus", Description: "Bluetooth adapter state. No arguments."},
		{Method: "ListUnits", Description: "Backend system units; empty on supported backends. No arguments."},
	}},
	{Service: "capsulad.framework.v1.BluetoothMediaService", Methods: []frameworkMethod{
		{Method: "GetState", Description: "Connected A2DP source state and metadata. No arguments."},
		{Method: "Command", Description: "Explicitly control the connected Bluetooth source, independently of the active media provider. Arguments: {\"command\":\"BLUETOOTH_MEDIA_PLAY\"}; also PAUSE, TOGGLE, NEXT or PREVIOUS with the same prefix."},
	}},
	{Service: "capsulad.framework.v1.AssetService", Methods: []frameworkMethod{
		{Method: "ListAssets", Description: "Shared asset catalog metadata, never contents. Arguments: {\"prefix\":\"...\"}."},
	}},
}

var frameworkMethodIndex = func() map[string]frameworkMethod {
	index := make(map[string]frameworkMethod)
	for _, service := range frameworkMethods {
		for _, method := range service.Methods {
			method.Service = service.Service
			index[service.Service+"\x00"+method.Method] = method
		}
	}
	return index
}()

func frameworkServiceCatalog() map[string]any {
	services := make([]frameworkService, 0, len(frameworkMethods))
	for _, service := range frameworkMethods {
		copied := frameworkService{Service: service.Service, Methods: make([]frameworkMethod, 0, len(service.Methods))}
		for _, method := range service.Methods {
			method.Service = service.Service
			copied.Methods = append(copied.Methods, method)
		}
		services = append(services, copied)
	}
	sort.Slice(services, func(i, j int) bool { return services[i].Service < services[j].Service })
	return map[string]any{"services": services}
}

func callFramework(ctx context.Context, caller jsonCaller, c *protocol.Command) (map[string]any, error) {
	service, err := stringArg(c, "service")
	if err != nil {
		return nil, err
	}
	method, err := stringArg(c, "method")
	if err != nil {
		return nil, err
	}
	if _, ok := frameworkMethodIndex[service+"\x00"+method]; !ok {
		return nil, fmt.Errorf("%s/%s is not exposed by the assistant framework bridge", service, method)
	}
	args, err := objectArgs(c)
	if err != nil {
		return nil, err
	}
	var result any
	if err := caller.CallJSON(ctx, "", service, method, args, &result, pluginCallTimeout); err != nil {
		return nil, err
	}
	if err := checkResultSize(result); err != nil {
		return nil, err
	}
	return map[string]any{"service": service, "method": method, "result": result}, nil
}
