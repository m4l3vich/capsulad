// Marusia is a first-party voice assistant that speaks the recovered VK
// voice-agent protocol: it streams microphone PCM to the vendor's gRPC
// Phrase/Speech service and plays the TTS URL the service returns.
//
// The workload is deliberately small: one turn at a time, one conversation per
// activation, a visible ring indication for the whole capture, and a complete
// teardown on every terminal path. All device and account credentials come
// from manifest settings; nothing is invented.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"capsulad/apps/marusia/internal/redact"
	"capsulad/apps/marusia/internal/settings"
	"capsulad/apps/marusia/internal/turn"
	"capsulad/apps/marusia/internal/vkclient"
	"capsulad/apps/marusia/internal/vkproto/clientpb"
	"capsulad/sdk/capsulad"
	"capsulad/sdk/media"
	"capsulad/sdk/speech"
)

const (
	ringResource   = "light.ring.main"
	outputEndpoint = "audio.output.speaker"

	dismissActionID = "dismiss"
	reauthActionID  = "reauth"

	// captureQueue is 100 x 20 ms = 2 s: capture starts before the speech
	// stream is authorized and opened, so the queue has to hold the utterance
	// head while the opener is in flight. A device turn measured roughly
	// 400-500 ms from capture start to phrase open; 2 s leaves margin for a
	// slow authorization round trip without ever blocking the mic reader,
	// which would make the daemon drop audio.
	captureQueue = 100
	// playbackWriteMS is how much PCM one speaker write carries.
	playbackWriteMS = 100
	// errorIndication is how long a terminal error stays visible.
	errorIndication = 1500 * time.Millisecond
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	env := capsulad.FromEnv()
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	client, err := capsulad.Connect(ctx, env)
	if err != nil {
		log.Fatalf("marusia: connect: %v", err)
	}
	defer client.Close()

	a := newApp(ctx, client)
	if err := a.serveMusic(); err != nil {
		log.Printf("marusia: media service: %v", err)
	}
	a.serveAlarm()
	client.SetHandlers(capsulad.Handlers{
		Ready: func() {
			log.Printf("marusia: ready; %s", a.summary())
		},
		Activation: func(_ context.Context, activation *capsulad.Activation) {
			a.enqueue(activation)
		},
		TouchRelease: func(released *capsulad.InputReleased) {
			a.releaseInput(released)
		},
		Settings: a.applySettings,
		Action: func(_ context.Context, action *capsulad.ActionInvoked) {
			a.action(action)
		},
		Invocation: func(_ context.Context, invocation *capsulad.LaunchInvocation) {
			detail := "marusia is ready"
			if !a.config().HasSession() {
				detail = "marusia is ready; no session is configured, so the next turn tries the " +
					"provisioning attach"
			}
			_ = client.NotifyInvocationResult(invocation.ID, true, detail)
		},
	})

	queueDone := make(chan struct{})
	go func() {
		a.runQueue()
		close(queueDone)
	}()
	log.Printf("marusia: starting bus")
	if err := client.Start(ctx); err != nil && ctx.Err() == nil {
		log.Printf("marusia: bus stopped: %v", err)
	}
	cancel()
	a.shutdown()
	if a.fetch != nil {
		_ = a.fetch.Close()
	}
	select {
	case <-queueDone:
	case <-time.After(5 * time.Second):
		log.Printf("marusia: shutdown timed out waiting for the turn loop")
	}
}

// settingsCaller is the app-configuration surface this app needs. The SDK
// client is the production implementation; tests substitute a fake to exercise
// the compare-and-swap paths without a daemon.
type settingsCaller interface {
	CallJSON(ctx context.Context, targetAppID, service, rpc string, request, response any, timeout time.Duration) error
}

// app is the process-wide state: last good settings, one protocol client, one
// active turn and the activation queue.
type app struct {
	ctx    context.Context
	client *capsulad.Client
	// settingsCaller overrides client for app-configuration calls in tests.
	settingsCaller settingsCaller
	fetch          *media.Fetch
	control        deviceControl
	music          musicPlayer
	alarm          alarmPlayer
	async          sync.WaitGroup
	stopping       bool
	protocolMu     sync.Mutex
	// env is the framework launch identity. Reauthorization persists the
	// session through the app-configuration service, which requires app_id.
	env capsulad.Env

	// fallback is the identity used while the serial and device_id settings
	// are empty. It is resolved once, at startup, and never persisted.
	fallback settings.Fallback

	mu       sync.Mutex
	values   settings.Values
	cfg      settings.Config
	revision uint64
	// lastStatusWrite is the normalized status this process last stored. It
	// suppresses duplicate turn-attach status writes while the settings event
	// is still in flight.
	lastStatusWrite string
	// settingsWait bounds how long a stale session retry waits for the pushed
	// settings event to reach the authoritative revision.
	settingsWait time.Duration
	// settingsSeen distinguishes the initial snapshot from a later edit. A
	// token present at startup is deliberately not exchanged: only a token
	// that changes after the process has seen settings is a new submission.
	settingsSeen bool
	lastVKToken  string
	// autoExchange runs a newly submitted token. It is a field so the
	// detection can be tested without a network exchange.
	autoExchange func(string)
	// reauthMu serializes the action and the automatic exchange, so two
	// compare-and-swap writers cannot race over the same pending token.
	reauthMu     sync.Mutex
	protocol     *vkclient.Client
	protocolKey  protocolKey
	active       *activeTurn
	pendingInput string
	// Control pushes execute serially. A local turn has its own cancel.
	cancelAnimation context.CancelFunc
	queue           chan activationJob
	sessionOnce     sync.Once
	serialOnce      sync.Once
	// plaintextOnce keeps the insecure-endpoint warning to one line per
	// process, the first time a selected configuration would send a
	// credential over http://.
	plaintextOnce sync.Once
}

// activationJob is one queued activation plus the framework's expiry as a
// local deadline. The activation carries monotonic nanoseconds; the queue
// converts the remaining window once, at enqueue time.
type activationJob struct {
	activation  *capsulad.Activation
	deadline    time.Time
	hasDeadline bool
}

type protocolKey struct {
	base, xtoken, serial, deviceID, version string
	sessionID, sessionSecret                string
	latitude, longitude                     string
}

// logSession records the first successful attach of the process: whether the
// service accepted an empty xtoken_id is the one provisioning fact an operator
// needs from the log.
func (a *app) logSession(session vkclient.Session) {
	config := a.config()
	a.sessionOnce.Do(func() {
		if config.Provisioned() {
			log.Printf("marusia: attach succeeded with the provisioned xtoken_id; account=%s",
				redact.Account(session.AccountID))
			return
		}
		log.Printf("marusia: attach succeeded with an empty xtoken_id (the service accepted an "+
			"unprovisioned attach); account=%s; configure session_id/session_secret if that changes",
			redact.Account(session.AccountID))
	})
	// A turn's attach is an auth outcome too; keep the settings page's status
	// in step without blocking the turn on a settings write. Skip this while a
	// one-shot token is pending: its exchange owns the compare-and-swap and
	// writes its own status.
	a.mu.Lock()
	tokenPending := strings.TrimSpace(a.values.VKAccessToken) != ""
	a.mu.Unlock()
	if !tokenPending {
		a.startAsync(func() { a.recordAuthStatus(true, "session attach succeeded") })
	}
}

type activeTurn struct {
	activationID string
	cancel       context.CancelFunc
	release      chan struct{}
	releaseOnce  sync.Once
}

func (t *activeTurn) signalRelease() {
	t.releaseOnce.Do(func() { close(t.release) })
}

// logSerialSource records where the device serial came from, once per process.
// The source (settings, env, framework or cpuinfo) is the one thing an operator
// needs to know; the serial value itself is never logged.
func (a *app) logSerialSource(config settings.Config) {
	if config.SerialSource == "" {
		return
	}
	a.serialOnce.Do(func() {
		log.Printf("marusia: device serial source=%s", config.SerialSource)
	})
}

// logPlaintextWarning states, once per process, that the selected endpoint
// carries the credential without TLS. The http:// endpoints are an operator
// test choice, so the choice is kept and its consequence is logged rather than
// the scheme being silently upgraded or the credential silently dropped.
func (a *app) logPlaintextWarning(config settings.Config) {
	warning := settings.PlaintextWarning(config)
	if warning == "" {
		return
	}
	a.plaintextOnce.Do(func() {
		log.Printf("marusia: WARN %s", warning)
	})
}

func newApp(ctx context.Context, client *capsulad.Client) *app {
	a := &app{
		ctx:          ctx,
		client:       client,
		fetch:        media.NewFetch(),
		env:          capsulad.FromEnv(),
		fallback:     loadIdentity(ctx, client),
		values:       settings.Default(),
		queue:        make(chan activationJob, 1),
		settingsWait: 2 * time.Second,
	}
	a.autoExchange = func(token string) {
		a.startAsync(func() { a.autoReauth(token) })
	}
	config, warnings, err := settings.Build(a.values, a.fallback)
	if err != nil {
		log.Printf("marusia: initial settings: %v", err)
		a.cfg = settings.Config{}
	} else {
		a.cfg = config
		a.logSerialSource(config)
		a.logPlaintextWarning(config)
		for _, warning := range warnings {
			log.Printf("marusia: %s", warning)
		}
	}
	return a
}

func (a *app) startAsync(fn func()) {
	a.mu.Lock()
	if a.stopping {
		a.mu.Unlock()
		return
	}
	a.async.Add(1)
	a.mu.Unlock()
	go func() { defer a.async.Done(); fn() }()
}

func (a *app) config() settings.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

// deviceService is the local framework service that reports the stable device
// identity; GetInfo is app-readable.
const deviceService = "capsulad.framework.v1.DeviceService"

// deviceInfoTimeout bounds the one identity call at startup.
const deviceInfoTimeout = 5 * time.Second

// deviceInfo is the subset of DeviceService.GetInfo this app uses.
type deviceInfo struct {
	DeviceID       string `json:"deviceId"`
	HardwareSerial string `json:"hardwareSerial"`
}

// deviceInfoCaller is the SDK surface identity resolution needs;
// *capsulad.Client implements it with CallJSON.
type deviceInfoCaller interface {
	CallJSON(ctx context.Context, targetAppID, service, rpc string, request, response any, timeout time.Duration) error
}

// cpuSerialReader is a variable so a test can simulate a host without
// /proc/cpuinfo.
var cpuSerialReader = settings.ReadCPUSerial

// envSerialReader reads the launcher-injected SoC serial. The SDK constant is
// the contract; it is a variable so a test can drive the precedence without
// touching the process environment.
var envSerialReader = func() string { return capsulad.FromEnv().DeviceSerial }

// loadIdentity resolves the identity the settings do not supply. The SoC
// serial is resolved once per process, in this order: the launcher's
// CAPSULAD_DEVICE_SERIAL, the framework's DeviceService.GetInfo hardware_serial,
// a local /proc/cpuinfo read (the stock sandbox has no /proc, so this only
// works on a host), then empty. The environment comes first because a native
// runtime built before DeviceInfo.hardware_serial existed decodes JSON replies
// with an older descriptor and drops the field. Every settings revision and
// every client then sees the same x-device-sn. The framework also supplies the
// stable device_id; a failure is logged once and the app continues with
// whatever is available; nothing is persisted.
func loadIdentity(ctx context.Context, client deviceInfoCaller) settings.Fallback {
	fallback := settings.Fallback{Generated: vkclient.NewUUID()}
	if serial := strings.TrimSpace(envSerialReader()); serial != "" {
		fallback.Serial, fallback.SerialSource = serial, settings.SerialSourceEnv
	}
	setLocalSerial := func() {
		if fallback.Serial != "" {
			return
		}
		if serial := strings.TrimSpace(cpuSerialReader()); serial != "" {
			fallback.Serial, fallback.SerialSource = serial, settings.SerialSourceCPUInfo
		}
	}
	if client == nil {
		setLocalSerial()
		return fallback
	}
	var info deviceInfo
	if err := client.CallJSON(ctx, "", deviceService, "GetInfo", nil, &info, deviceInfoTimeout); err != nil {
		log.Printf("marusia: device info unavailable; falling back to the per-process device id: %v", err)
		setLocalSerial()
		return fallback
	}
	if fallback.Serial == "" {
		if serial := strings.TrimSpace(info.HardwareSerial); serial != "" {
			fallback.Serial, fallback.SerialSource = serial, settings.SerialSourceFramework
		} else {
			setLocalSerial()
		}
	}
	fallback.DeviceID = strings.TrimSpace(info.DeviceID)
	return fallback
}

func (a *app) summary() string {
	config := a.config()
	switch {
	case config.HasSession():
		return fmt.Sprintf("endpoint=%s upload=%s auth=session (session_id/session_secret settings)",
			config.BaseURL, config.Format)
	case config.Provisioned():
		return fmt.Sprintf("endpoint=%s upload=%s auth=attach (xtoken_id provisioned)",
			config.BaseURL, config.Format)
	default:
		return fmt.Sprintf("endpoint=%s upload=%s auth=attach (no session, xtoken_id is empty; "+
			"the service will refuse this device with 4002 until session_id/session_secret are set)",
			config.BaseURL, config.Format)
	}
}

// --- events -----------------------------------------------------------------

func (a *app) enqueue(activation *capsulad.Activation) {
	if activation == nil {
		return
	}
	if activation.ID == "" {
		log.Printf("marusia: activation without an id dropped")
		return
	}
	if activation.ExpiresMonotonicNS != 0 && activation.ExpiresMonotonicNS <= activation.MonotonicTimeNS {
		log.Printf("marusia: activation=%s dropped; already expired", activation.ID)
		return
	}
	job := activationJob{activation: activation}
	if activation.ExpiresMonotonicNS > activation.MonotonicTimeNS {
		job.deadline = time.Now().Add(time.Duration(activation.ExpiresMonotonicNS - activation.MonotonicTimeNS))
		job.hasDeadline = true
	}
	select {
	case a.queue <- job:
	default:
		select {
		case stale := <-a.queue:
			log.Printf("marusia: activation=%s superseded before starting", stale.activation.ID)
		default:
		}
		select {
		case a.queue <- job:
		default:
			log.Printf("marusia: activation=%s could not be queued", activation.ID)
			return
		}
	}
	a.mu.Lock()
	active := a.active
	a.mu.Unlock()
	if active != nil && active.activationID != activation.ID && active.cancel != nil {
		active.cancel()
	}
	log.Printf("marusia: activation=%s origin=%s queued", activation.ID, activation.Origin)
}

func (a *app) releaseInput(released *capsulad.InputReleased) {
	if released == nil || released.ActivationID == "" {
		return
	}
	a.mu.Lock()
	if a.active != nil && a.active.activationID == released.ActivationID {
		active := a.active
		a.mu.Unlock()
		active.signalRelease()
		return
	}
	a.pendingInput = released.ActivationID
	a.mu.Unlock()
}

func (a *app) applySettings(changed *capsulad.SettingsChanged) {
	values, err := settings.Read(changed)
	if err != nil {
		log.Printf("marusia: settings rejected: %v", err)
		return
	}
	config, warnings, err := settings.Build(values, a.fallback)
	if err != nil {
		log.Printf("marusia: settings rejected: %v", err)
		return
	}
	for _, warning := range warnings {
		log.Printf("marusia: %s", warning)
	}
	a.mu.Lock()
	if changed != nil && changed.Revision != 0 && changed.Revision < a.revision {
		a.mu.Unlock()
		return
	}
	configChanged := !reflect.DeepEqual(a.cfg, config)
	a.values = values
	a.cfg = config
	if a.lastStatusWrite != "" && a.lastStatusWrite != strings.TrimSpace(values.LastAuthStatus) {
		a.lastStatusWrite = ""
	}
	if changed != nil && changed.Revision != 0 {
		a.revision = changed.Revision
	}
	pendingToken := strings.TrimSpace(values.VKAccessToken)
	previousToken := a.lastVKToken
	firstSnapshot := !a.settingsSeen
	if changed != nil {
		a.settingsSeen = true
		a.lastVKToken = pendingToken
	}
	a.mu.Unlock()
	a.logSerialSource(config)
	a.logPlaintextWarning(config)
	log.Printf("marusia: settings applied; %s", a.summary())
	if (firstSnapshot || configChanged) && a.client != nil {
		a.startAsync(func() {
			a.protocolMu.Lock()
			defer a.protocolMu.Unlock()
			if a.ctx.Err() != nil {
				return
			}
			a.stopControl()
			current, _, err := resolveSession(a.config())
			if err != nil {
				log.Printf("marusia: control session: %v", err)
				return
			}
			if !current.HasSession() {
				return
			}
			protocol, err := a.protocolFor(current)
			if err != nil {
				log.Printf("marusia: control connection: %v", err)
				return
			}
			a.startControl(protocol, current)
		})
	}

	// A token present at startup is an existing pending value, not a new
	// submission: only an edit after the first snapshot starts the exchange.
	// A settings event produced by an outcome write carries the same token
	// (or none), so it cannot retrigger this.
	if changed != nil && !firstSnapshot && pendingToken != "" && pendingToken != previousToken {
		log.Printf("marusia: a new VK access token is pending; exchanging it for a session")
		if a.autoExchange != nil {
			a.autoExchange(pendingToken)
		}
	}
}

func (a *app) action(action *capsulad.ActionInvoked) {
	if action == nil {
		return
	}
	switch action.ActionID {
	case dismissActionID:
		a.dismiss()
		_ = a.client.NotifyActionResult(action.ID, true, "turn dismissed")
	case reauthActionID:
		a.startAsync(func() { a.reauth(action) })
	default:
		log.Printf("marusia: unknown action %q", action.ActionID)
		_ = a.client.NotifyActionResult(action.ID, false, "unknown action")
	}
}

func (a *app) dismiss() {
	a.mu.Lock()
	active := a.active
	animation := a.cancelAnimation
	a.pendingInput = ""
	a.mu.Unlock()
	if active == nil || active.cancel == nil {
		if animation != nil {
			animation()
		} else {
			log.Printf("marusia: dismiss ignored; no active turn")
		}
		return
	}
	log.Printf("marusia: activation=%s dismissed", active.activationID)
	active.cancel()
	for {
		select {
		case job := <-a.queue:
			log.Printf("marusia: activation=%s dropped; dismissed", job.activation.ID)
		default:
			return
		}
	}
}

// reauth runs the attach handshake with the current settings and reports the
// outcome through the action result. It uses its own short-lived client so it
// can never close the channel an active turn is using. The action and the
// automatic exchange of a newly submitted token are serialized, so only one
// compare-and-swap can spend the pending token at a time.
func (a *app) reauth(action *capsulad.ActionInvoked) {
	a.reauthMu.Lock()
	defer a.reauthMu.Unlock()

	config, token := a.pendingToken()
	if token != "" {
		detail, err := a.reauthWithToken(config, token)
		_ = a.client.NotifyActionResult(action.ID, err == nil, detail)
		return
	}
	resolved, source, resolveErr := resolveSession(config)
	config = resolved
	if resolveErr != nil {
		log.Printf("marusia: reauth: %v", resolveErr)
	}
	session := vkclient.Session{SessionID: config.SessionID, SessionSecret: config.SessionSecret}
	protocol, err := vkclient.New(vkclient.Config{
		BaseURL:       config.BaseURL,
		XTokenID:      config.XTokenID,
		Serial:        config.Serial,
		DeviceID:      config.DeviceID,
		Session:       session,
		ClientVersion: config.ClientVersion,
	})
	if err != nil {
		log.Printf("marusia: reauth: %v", err)
		a.recordAuthStatus(false, err.Error())
		_ = a.client.NotifyActionResult(action.ID, false, err.Error())
		return
	}
	defer protocol.Close()
	ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	defer cancel()

	if session.Present() {
		// A configured session is validated, never replaced by an attach: the
		// attach needs a manufacturing credential this device does not hold.
		if err := protocol.Authorize(ctx); err != nil {
			detail := describeReauth(err)
			log.Printf("marusia: reauth failed: %s", detail)
			a.recordAuthStatus(false, detail)
			_ = a.client.NotifyActionResult(action.ID, false, detail)
			return
		}
		detail := "session accepted from " + source
		logReauthSuccess("the session from "+source, session)
		a.recordAuthStatus(true, detail)
		_ = a.client.NotifyActionResult(action.ID, true, detail)
		return
	}

	attached, err := protocol.Attach(ctx)
	if err != nil {
		detail := describeReauth(err)
		log.Printf("marusia: reauth failed: %s", detail)
		a.recordAuthStatus(false, detail)
		_ = a.client.NotifyActionResult(action.ID, false, detail)
		return
	}
	if err := a.storeSession(ctx, vkSession{ID: attached.SessionID, Secret: attached.SessionSecret, AccountID: attached.AccountID}, authStatusText(true, "session attach succeeded"), ""); err != nil {
		log.Printf("marusia: reauth: attached session could not be saved: %v", err)
		_ = a.client.NotifyActionResult(action.ID, false, "session attached but could not be saved")
		return
	}
	logReauthSuccess("the provisioning attach", attached)
	_ = a.client.NotifyActionResult(action.ID, true, "session attach succeeded")
}

// autoReauth exchanges a token that changed after the initial settings
// snapshot. It is the same validated exchange as the reauth action; it has no
// action invocation to answer, so its outcome reaches the operator through
// last_auth_status and the log.
func (a *app) autoReauth(token string) {
	a.reauthMu.Lock()
	defer a.reauthMu.Unlock()

	// The token may have been cleared or replaced while this waited for the
	// action path, in which case this exchange is stale and must not run.
	latest, current := a.pendingToken()
	if current == "" || current != token {
		return
	}
	detail, err := a.reauthWithToken(latest, token)
	if err != nil {
		log.Printf("marusia: automatic reauth failed: %s", detail)
		return
	}
	log.Printf("marusia: automatic reauth: %s", detail)
}

// pendingToken reads the live configuration and the current one-shot token.
func (a *app) pendingToken() (settings.Config, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg, strings.TrimSpace(a.values.VKAccessToken)
}

// logReauthSuccess is the one line for a successful reauth. It names the source
// and shortened identifiers only: the session id is bearer material, so the
// full value never reaches the log.
func logReauthSuccess(source string, session vkclient.Session) {
	log.Printf("marusia: reauth succeeded with %s; session=%s account=%s",
		source, redact.SessionID(session.SessionID), redact.Account(session.AccountID))
}

// describeReauth is the one line an operator sees for a failed reauth. It names
// the cause without echoing any credential.
func describeReauth(err error) string {
	if vkclient.ProvisioningRequired(err) {
		return "the service requires provisioning (4002: xtoken_id is required); set " +
			"session_id and session_secret instead of attaching"
	}
	var attachErr *vkclient.AttachError
	if errors.As(err, &attachErr) {
		return fmt.Sprintf("the service rejected the attach with HTTP %d", attachErr.Status)
	}
	return err.Error()
}

func (a *app) shutdown() {
	a.mu.Lock()
	a.stopping = true
	active := a.active
	a.mu.Unlock()
	if active != nil && active.cancel != nil {
		active.cancel()
	}
	a.stopControl()
	a.async.Wait()
	// Give the active turn its teardown before the protocol channel goes away:
	// closing the channel under a live stream would turn a clean stop into a
	// transport error.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		busy := a.active != nil
		a.mu.Unlock()
		if !busy {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.mu.Lock()
	protocol := a.protocol
	a.protocol = nil
	a.mu.Unlock()
	if protocol != nil {
		_ = protocol.Close()
	}
}

// --- one turn ---------------------------------------------------------------

func (a *app) runQueue() {
	for {
		select {
		case <-a.ctx.Done():
			return
		case job := <-a.queue:
			if job.hasDeadline && time.Now().After(job.deadline) {
				log.Printf("marusia: activation=%s dropped; it expired while queued", job.activation.ID)
				continue
			}
			a.runActivation(job.activation)
		}
	}
}

func (a *app) runActivation(activation *capsulad.Activation) {
	a.protocolMu.Lock()
	defer a.protocolMu.Unlock()
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	active := &activeTurn{activationID: activation.ID, cancel: cancel, release: make(chan struct{})}
	a.mu.Lock()
	a.active = active
	pending := a.pendingInput
	a.pendingInput = ""
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if a.active == active {
			a.active = nil
		}
		a.mu.Unlock()
	}()
	if pending == activation.ID {
		// A very quick hold-to-talk press can be released before the turn
		// starts; honour it instead of listening for the full window.
		active.signalRelease()
	}

	ring, err := a.openRing(ctx)
	if err != nil {
		log.Printf("marusia: activation=%s: %v", activation.ID, err)
		if ctx.Err() == nil {
			_ = a.client.PlayAssistantError(ctx)
		}
		return
	}
	defer ring.Close()
	ring.Show(turn.StateThinking)

	config := a.config()
	protocol, err := a.protocolFor(config)
	if err != nil {
		log.Printf("marusia: activation=%s: %v", activation.ID, err)
		ring.Show(turn.StateError)
		if ctx.Err() == nil {
			_ = a.client.PlayAssistantError(ctx)
		}
		sleep(ctx, errorIndication)
		return
	}

	conversation, conversationID := a.beginConversation(ctx, activation.ID)
	if conversation != nil {
		defer conversation.Close()
	}

	followUp := false
	for {
		var mic *capsulad.Mic
		if followUp {
			mic, err = a.client.OpenDefaultAssistantMic(ctx, capsulad.AudioFormat{
				SampleFormat: capsulad.SampleFormatPCM16LE, SampleRateHz: vkclient.SampleRate, Channels: 1,
			})
		} else {
			mic, err = a.client.OpenMic(ctx, activation.ID, conversationID)
		}
		if err != nil {
			log.Printf("marusia: activation=%s microphone: %v", activation.ID, err)
			ring.Show(turn.StateError)
			if ctx.Err() == nil {
				_ = a.client.PlayAssistantError(ctx)
			}
			sleep(ctx, errorIndication)
			return
		}
		opened := make(chan struct{})
		var openOnce sync.Once
		var preOpenDropped atomic.Int64
		audioFrames := make(chan turn.AudioFrame, captureQueue)
		captureErrors := make(chan error, 1)
		var closingMic atomic.Bool
		pumpDone := make(chan struct{})
		go func() {
			a.pumpMic(ctx, mic.Chunks(), nil, opened, &preOpenDropped, pumpOptions{
				failures: captureErrors, frames: audioFrames, activationNS: activation.MonotonicTimeNS,
				terminal: mic.Err, closing: &closingMic,
			})
			close(pumpDone)
		}()

		hold := !followUp && activation.Origin == capsulad.ActivationOriginTouch && activation.HoldToTalk
		speech := speechOptionsFor(config, activation)
		if followUp {
			speech.ActivationType = "listen_command"
			speech.KeywordInAudio = false
		}
		a.fillSpeechState(ctx, &speech)
		// One line per turn: kw_params is claimed only for a wake-word activation,
		// the one origin whose capture begins with the spoken wake word; every
		// other origin states no_kw. The capability payload is what the service
		// gates recognition on.
		log.Printf("marusia: phrase keyword_mode=%s origin=%s capabilities=%dB client_data=%dB",
			speech.KeywordMode(), activation.Origin, len(speech.CapabilitiesJSON), len(speech.ClientDataJSON))
		dev := newDevice(a, protocol, config, conversationID)
		dev.speaking = func() { ring.Show(turn.StateSpeaking) }
		result := turn.Run(ctx, turn.Options{
			Endpoint:     endpoint{client: protocol, authorized: func() { a.startControl(protocol, config) }},
			Speech:       speech,
			AudioFrames:  audioFrames,
			CaptureError: captureErrors,
			Release:      active.release,
			HoldToTalk:   hold,
			CaptureDone: func() {
				closingMic.Store(true)
				closeMic(ctx, mic, pumpDone)
			},
			PhraseOpened: func() {
				openOnce.Do(func() { close(opened) })
			},
			PreOpenDrops:    func() int { return int(preOpenDropped.Load()) },
			Execute:         dev.execute,
			CommandProgress: a.commandProgress,
			Player: &speaker{
				client:         a.client,
				fetch:          a.fetch,
				conversationID: conversationID,
				protocol:       protocol,
				vendorOrigin:   vendorOrigin(protocol.BaseURL()),
			},
			Indicator: ring,
			Logf:      log.Printf,
		})

		// Release the microphone before anything can be shown for the terminal
		// state: a failed or answered turn must not keep capturing, and the audio
		// buffered for this turn must never reach the next activation.
		closingMic.Store(true)
		closeMic(ctx, mic, pumpDone)

		switch result.Outcome {
		case turn.Failed:
			log.Printf("marusia: activation=%s failed: %s", activation.ID, result.Detail)
			ring.Show(turn.StateError)
			if ctx.Err() == nil {
				_ = a.client.PlayAssistantError(ctx)
			}
			sleep(ctx, errorIndication)
		case turn.NoAnswer, turn.NoAudio:
			log.Printf("marusia: activation=%s ended: %s", activation.ID, result.Detail)
			ring.Show(turn.StateError)
			if ctx.Err() == nil {
				_ = a.client.PlayAssistantError(ctx)
			}
			sleep(ctx, errorIndication)
		case turn.Dismissed:
			log.Printf("marusia: activation=%s dismissed", activation.ID)
		case turn.NoSpeech:
			log.Printf("marusia: activation=%s ended: %s", activation.ID, result.Detail)
		case turn.Completed:
			logTurnCompleted(activation.ID, result)
		}
		if result.AuthRejected {
			a.dropSession(protocol)
		}
		if result.Outcome != turn.Completed || (!result.Listen && !dev.listen) || ctx.Err() != nil {
			return
		}
		followUp = true
	}
}

// logTurnCompleted is the one success line for a turn. The reply URL is written
// as scheme://host/path only: a vendor TTS URL carries its signature in the
// query string, which must never reach the log.
func logTurnCompleted(activationID string, result turn.Result) {
	log.Printf("marusia: activation=%s completed text=%q played=%q",
		activationID, result.Text, redact.URL(result.PlayedURL))
}

// speechOptionsFor builds one turn's init fields.
//
// kw_params is sent only when the operator selects keyword_mode=kw_params *and*
// the activation was produced by a wake word. The service confirms the keyword
// from the audio it receives, and only a wake-word capture starts with the
// spoken wake word: the framework attaches up to one second of pre-activation
// audio to any capture carrying the activation id (internal/audio prerollMS),
// but for a touch or API activation that pre-roll is room audio ahead of the
// command, not the keyword — so claiming a keyword there can only end with
// "keyword not confirmed" and those origins always send no_kw. media_state is
// set inside kw_params because the service refuses an unspecified state.
func speechOptionsFor(config settings.Config, activation *capsulad.Activation) vkclient.SpeechOptions {
	options := vkclient.SpeechOptions{
		Format:           config.Format,
		Timezone:         timezone(),
		HWID:             config.HWID,
		MediaState:       clientpb.MediaState_MEDIA_STATE_STOP,
		StatusIntervalMS: 1000,
		CapabilitiesJSON: config.CapabilitiesJSON,
		ClientDataJSON:   config.ClientDataJSON,
		Latitude:         config.Latitude,
		Longitude:        config.Longitude,
	}
	if activation != nil {
		switch activation.Origin {
		case capsulad.ActivationOriginWakeword:
			options.ActivationType = "keyword"
		case capsulad.ActivationOriginTouch:
			options.ActivationType = "button"
		}
	}
	if config.KeywordMode == settings.KeywordModeParams &&
		activation != nil && activation.Origin == capsulad.ActivationOriginWakeword {
		options.Keyword = config.Keyword
		options.KeywordInAudio = true
	}
	return options
}

// closeMic ends the capture and waits for both the framework stream and the
func closeMic(ctx context.Context, mic *capsulad.Mic, pumpDone <-chan struct{}) {
	_ = mic.Close()
	select {
	case <-mic.Done():
	case <-ctx.Done():
		return
	}
	select {
	case <-pumpDone:
	case <-ctx.Done():
	}
}

// dropSession discards rejected credentials. The next turn re-resolves them in
// the documented order (masked settings, then the vendor session file, then
// attach), so a settings push or a refreshed file is picked up without a
// restart.
func (a *app) dropSession(protocol *vkclient.Client) {
	a.stopControl()
	a.mu.Lock()
	if a.protocol == protocol {
		a.protocol = nil
		a.protocolKey = protocolKey{}
	}
	config := a.cfg
	a.mu.Unlock()
	if protocol != nil {
		protocol.InvalidateSession()
		_ = protocol.Close()
	}
	log.Printf("marusia: the service rejected the session; it has been dropped and will be "+
		"re-resolved from settings, then %s, on the next activation", config.SessionFile)
}

// resolveSession applies the documented credential order: the explicit masked
// settings first, then the vendor agent's own state file, then no session at
// all (the provisioning attach). It returns the configuration with the resolved
// credentials and a label naming the source, or "" when there is none.
//
// The device's vendor state directory is root-only, so a sandboxed app usually
// cannot read the file: the settings are the supported path and the file is a
// best-effort fallback for a development run outside the sandbox.
func resolveSession(config settings.Config) (settings.Config, string, error) {
	if config.HasSession() {
		return config, "settings", nil
	}
	vendor, err := settings.LoadVendorSession(config.SessionFile)
	if err != nil {
		return config, "", err
	}
	if vendor.SessionID == "" || vendor.Secret == "" {
		return config, "", nil
	}
	config.SessionID = vendor.SessionID
	config.SessionSecret = vendor.Secret
	if vendor.DeviceID != "" && (config.DeviceID == "" || config.DeviceIDFallback) {
		config.DeviceID = vendor.DeviceID
	}
	return config, "vendor session file", nil
}

func (a *app) protocolFor(config settings.Config) (*vkclient.Client, error) {
	resolved, source, resolveErr := resolveSession(config)
	config = resolved
	if resolveErr != nil {
		log.Printf("marusia: %v; the provisioning attach will be attempted", resolveErr)
	}
	a.mu.Lock()
	existing := a.protocol
	existingKey := a.protocolKey
	a.mu.Unlock()
	desiredKey := protocolKey{
		base: config.BaseURL, xtoken: config.XTokenID, serial: config.Serial,
		deviceID: config.DeviceID, version: config.ClientVersion,
		sessionID: config.SessionID, sessionSecret: config.SessionSecret,
		latitude: config.Latitude, longitude: config.Longitude,
	}
	if existing != nil && existingKey != desiredKey {
		a.stopControl()
	}
	key := protocolKey{
		base: config.BaseURL, xtoken: config.XTokenID, serial: config.Serial,
		deviceID: config.DeviceID, version: config.ClientVersion,
		sessionID: config.SessionID, sessionSecret: config.SessionSecret,
		latitude: config.Latitude, longitude: config.Longitude,
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.protocol != nil && a.protocolKey == key {
		return a.protocol, nil
	}
	if a.protocol != nil {
		_ = a.protocol.Close()
		a.protocol = nil
	}
	client, err := vkclient.New(vkclient.Config{
		BaseURL:       config.BaseURL,
		XTokenID:      config.XTokenID,
		Serial:        config.Serial,
		DeviceID:      config.DeviceID,
		Session:       vkclient.Session{SessionID: config.SessionID, SessionSecret: config.SessionSecret},
		ClientVersion: config.ClientVersion,
		Latitude:      config.Latitude,
		Longitude:     config.Longitude,
		OnSession:     a.logSession,
	})
	if err != nil {
		return nil, err
	}
	a.protocol = client
	a.protocolKey = key
	if source != "" {
		a.sessionOnce.Do(func() {
			log.Printf("marusia: using the session from %s for %s; no attach is attempted",
				source, config.BaseURL)
		})
	}
	return client, nil
}

func (a *app) beginConversation(ctx context.Context, activationID string) (*capsulad.Conversation, string) {
	conversation, err := a.client.BeginSpeakerControlConversation(ctx, activationID)
	if err != nil && ctx.Err() == nil {
		log.Printf("marusia: activation=%s speaker control unavailable: %v", activationID, err)
		conversation, err = a.client.BeginConversation(ctx, activationID)
	}
	if err != nil {
		// Capture and playback still work; the mixer will not duck others.
		log.Printf("marusia: activation=%s conversation: %v", activationID, err)
		return nil, ""
	}
	return conversation, conversation.ID()
}

// pumpMic forwards captured PCM to the turn as 16 kHz mono s16le. It never
// blocks on the reader: when the queue is full the oldest chunk is dropped and
// the gap is logged. It returns when the microphone stream or the turn ends;
// chunks lost before the phrase opened are counted into preOpenDropped, which
// the turn's one-line audio summary reports.
type pumpOptions struct {
	failures     chan error
	frames       chan turn.AudioFrame
	activationNS uint64
	terminal     func() error
	closing      *atomic.Bool
}

func (a *app) pumpMic(ctx context.Context, in <-chan capsulad.MicChunk, out chan []byte,
	opened <-chan struct{}, preOpenDropped *atomic.Int64, extra ...pumpOptions) {
	var options pumpOptions
	if len(extra) > 0 {
		options = extra[0]
	}
	// The SDK attaches the capture format to every chunk, so the format
	// announcement is logged once per stream instead of once per chunk.
	var (
		format         capsulad.AudioFormat
		haveFormat     bool
		loggedStreamID string
		formatLogged   bool
		dropped        int
		resampler      *media.MonoResampler
		lastFeed       speech.Feed
		gapPending     bool
	)
	if out != nil {
		defer close(out)
	}
	if options.frames != nil {
		defer close(options.frames)
	}
	phraseOpen := func() bool {
		select {
		case <-opened:
			return true
		default:
			return false
		}
	}
	enqueue := func(pcm []byte, feed speech.Feed, gap bool) {
		if len(pcm) == 0 {
			return
		}
		lost := false
		if options.frames != nil {
			frame := turn.AudioFrame{PCM: pcm, Feed: feed, Gap: gap}
			select {
			case options.frames <- frame:
			default:
				select {
				case <-options.frames:
				default:
				}
				frame.Gap = true
				select {
				case options.frames <- frame:
				default:
				}
				lost = true
			}
		} else {
			select {
			case out <- pcm:
			default:
				select {
				case <-out:
				default:
				}
				select {
				case out <- pcm:
				default:
				}
				lost = true
			}
		}
		if lost {
			dropped++
			if !phraseOpen() && preOpenDropped != nil {
				preOpenDropped.Add(1)
			}
			if dropped == 1 || dropped%50 == 0 {
				log.Printf("marusia: microphone queue full; dropped %d chunk(s)", dropped)
			}
		}
	}
	defer func() {
		if resampler != nil && ctx.Err() == nil {
			enqueue(resampler.Flush(), lastFeed, gapPending)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-in:
			if !ok {
				if options.terminal != nil && options.failures != nil && ctx.Err() == nil &&
					(options.closing == nil || !options.closing.Load()) {
					if err := options.terminal(); err != nil {
						options.failures <- fmt.Errorf("microphone stopped: %w", err)
					}
				}
				return
			}
			if chunk.Format != nil && (!formatLogged || (chunk.StreamID != "" && chunk.StreamID != loggedStreamID) ||
				chunk.Format.SampleRateHz != format.SampleRateHz || chunk.Format.Channels != format.Channels ||
				chunk.Format.SampleFormat != format.SampleFormat) {
				format = *chunk.Format
				haveFormat = true
				resampler = nil
				loggedStreamID = chunk.StreamID
				formatLogged = true
				log.Printf("marusia: microphone format %s %d Hz/%d ch", format.SampleFormat,
					format.SampleRateHz, format.Channels)
			}
			if chunk.Notice != nil {
				log.Printf("marusia: microphone notice %s: %s", chunk.Notice.Code, chunk.Notice.Detail)
				if chunk.Notice.Code == "MICROPHONE_MUTED" || chunk.Notice.Code == "WATCHDOG_EXPIRED" {
					if options.failures != nil {
						options.failures <- fmt.Errorf("microphone stopped: %s", chunk.Notice.Code)
					}
					return
				}
				continue
			}
			if chunk.Chunk == nil || len(chunk.Chunk.PCM) == 0 {
				continue
			}
			if !haveFormat {
				format = capsulad.DefaultAudioFormat()
				haveFormat = true
			}
			if format.SampleFormat != capsulad.SampleFormatPCM16LE {
				if options.failures != nil {
					options.failures <- fmt.Errorf("microphone sample format %s is not PCM s16le", format.SampleFormat)
				}
				return
			}
			lastFeed = speech.FeedLive
			timestamp := chunk.Chunk.MonotonicTimeNS
			if timestamp != 0 && options.activationNS != 0 && timestamp < options.activationNS {
				lastFeed = speech.FeedWarm
				if options.activationNS-timestamp >= uint64(420*time.Millisecond) {
					lastFeed = speech.FeedCalibrate
				}
			}
			gapPending = gapPending || chunk.Chunk.Discontinuity || chunk.Chunk.DroppedFramesBefore > 0
			pcm := chunk.Chunk.PCM
			if format.Channels != 1 || format.SampleRateHz != uint32(vkclient.SampleRate) {
				if resampler == nil {
					var err error
					resampler, err = media.NewMonoResampler(int(format.SampleRateHz), int(format.Channels))
					if err != nil {
						if options.failures != nil {
							options.failures <- fmt.Errorf("microphone format: %w", err)
						}
						return
					}
				}
				if chunk.Chunk.Discontinuity || chunk.Chunk.DroppedFramesBefore > 0 {
					resampler.Reset()
				}
				pcm = resampler.Process(pcm)
			}
			if len(pcm) != 0 {
				enqueue(pcm, lastFeed, gapPending)
				gapPending = false
			}
		}
	}
}

// --- adapters ---------------------------------------------------------------

// endpoint adapts the protocol client to turn.Endpoint.
type endpoint struct {
	client     *vkclient.Client
	authorized func()
}

func (e endpoint) Authorize(ctx context.Context) error {
	if err := e.client.Authorize(ctx); err != nil {
		return err
	}
	if e.authorized != nil {
		e.authorized()
	}
	return nil
}

func (e endpoint) OpenSpeech(ctx context.Context, opts vkclient.SpeechOptions) (turn.Stream, error) {
	return e.client.OpenSpeech(ctx, opts)
}

// speaker fetches a play_url body, decodes it and writes PCM to the framework
// mixer. It closes the playback stream on every path; a write failure aborts.
type speaker struct {
	client         *capsulad.Client
	fetch          *media.Fetch
	conversationID string
	// protocol is read when the media request is made, so a first-turn attach
	// that installs the session during Authorize is visible to the /stream
	// bearer. vendorOrigin is the configured scheme/host/port; only the
	// generated /stream URL on that origin receives the bearer.
	protocol     *vkclient.Client
	vendorOrigin *url.URL
}

// authorization builds the bearer for the /stream fetch from the protocol
// client's current session. It is empty when the client has no secret.
func authorization(client *vkclient.Client) string {
	if client == nil {
		return ""
	}
	secret := client.Session().SessionSecret
	if secret == "" {
		return ""
	}
	return "Bearer " + secret
}

// vendorOrigin is the configured endpoint with default ports made explicit.
func vendorOrigin(raw string) *url.URL {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	parsed.Path = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed
}

func effectivePort(parsed *url.URL) string {
	if parsed.Port() != "" {
		return parsed.Port()
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// mediaAuthorization returns the session bearer only for the generated vendor
// /stream request. A server-chosen play_url may name another scheme, host or
// port (or the same host over plaintext HTTP); sending the vendor session there
// would leak the credential. The comparison includes the effective port so an
// explicit :443 and the https default are the same origin, while :80 over
// https is not.
func mediaAuthorization(rawURL string, origin *url.URL, authorization string) string {
	if authorization == "" || origin == nil {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if parsed.Path != "/stream" {
		return ""
	}
	if !strings.EqualFold(parsed.Scheme, origin.Scheme) || !strings.EqualFold(parsed.Hostname(), origin.Hostname()) {
		return ""
	}
	if effectivePort(parsed) != effectivePort(origin) {
		return ""
	}
	return authorization
}

func (s *speaker) Play(ctx context.Context, url string) error {
	return s.PlayStarted(ctx, url, func() {})
}

func (s *speaker) PlayStarted(ctx context.Context, url string, started func()) error {
	auth := mediaAuthorization(url, s.vendorOrigin, authorization(s.protocol))
	var playback *capsulad.Playback
	err := s.fetch.StreamMedia(ctx, url, auth, func(pcm []byte) error {
		if len(pcm) == 0 {
			return nil
		}
		if playback == nil {
			var openErr error
			playback, openErr = s.client.OpenPlayback(ctx, outputEndpoint, capsulad.AudioFormat{
				SampleFormat: capsulad.SampleFormatPCM16LE,
				SampleRateHz: vkclient.SampleRate,
				Channels:     1,
			}, s.conversationID)
			if openErr != nil {
				return fmt.Errorf("open playback: %w", openErr)
			}
			started()
		}
		block := playbackWriteMS * vkclient.SampleRate / 1000 * 2
		for offset := 0; offset < len(pcm); offset += block {
			end := offset + block
			if end > len(pcm) {
				end = len(pcm)
			}
			if err := playback.Write(pcm[offset:end]); err != nil {
				return fmt.Errorf("write playback: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		if playback != nil {
			_ = playback.Abort()
			_ = playback.Close()
		}
		var status *media.HTTPStatusError
		if auth != "" && errors.As(err, &status) {
			if status.StatusCode == 401 {
				return &vkclient.StatusError{Op: "stream", Code: vkclient.CodeUnauthenticated}
			}
			if status.StatusCode == 403 {
				return &vkclient.StatusError{Op: "stream", Code: vkclient.CodePermissionDenied}
			}
		}
		return err
	}
	if playback == nil {
		return errors.New("the reply audio decoded to zero samples")
	}
	return playback.Close()
}

// --- ring -------------------------------------------------------------------

// ringView publishes the selected assistant effect through the framework.
type ringView struct {
	pres       *capsulad.Presentation
	capture    *capsulad.Capture
	topPres    *capsulad.Presentation
	topCapture *capsulad.Capture

	mu    sync.Mutex
	state turn.State

	stop       chan struct{}
	done       chan struct{}
	closeOnce  sync.Once
	lastEffect string
}

func (a *app) openRing(ctx context.Context) (*ringView, error) {
	pres, err := a.client.OpenPresentation(ctx, ringResource)
	if err != nil {
		return nil, fmt.Errorf("ring unavailable: %w", err)
	}
	view := &ringView{
		pres:  pres,
		state: turn.StateThinking,
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	if err := view.renderFrame(); err != nil {
		_ = pres.Close()
		return nil, fmt.Errorf("ring frame: %w", err)
	}
	capture, err := a.client.OpenCapture(ctx, ringResource, pres.ID(), capsulad.CaptureModeUnspecified)
	if err != nil {
		_ = pres.Close()
		return nil, fmt.Errorf("ring capture: %w", err)
	}
	view.capture = capture
	if top, err := a.client.OpenPresentation(ctx, "light.indicator.top"); err == nil {
		if err := top.Indicator(capsulad.RGB{B: 180}); err == nil {
			if topCapture, err := a.client.OpenCapture(ctx, "light.indicator.top", top.ID(), capsulad.CaptureModeUnspecified); err == nil {
				view.topPres, view.topCapture = top, topCapture
			} else {
				_ = top.Close()
			}
		} else {
			_ = top.Close()
		}
	}
	go view.render()
	return view, nil
}

func (v *ringView) Show(state turn.State) {
	v.mu.Lock()
	v.state = state
	v.mu.Unlock()
	if err := v.renderFrame(); err != nil {
		log.Printf("marusia: ring update: %v", err)
	}
}

func (v *ringView) render() {
	defer close(v.done)
	var topEvents <-chan capsulad.CaptureEvent
	if v.topCapture != nil {
		topEvents = v.topCapture.Events()
	}
	for {
		select {
		case <-v.stop:
			return
		case event, ok := <-v.capture.Events():
			if !ok {
				return
			}
			if !event.Selected {
				log.Printf("marusia: ring capture not selected: %s", event.Reason)
			}
		case event, ok := <-topEvents:
			if !ok {
				topEvents = nil
				continue
			}
			if !event.Selected {
				log.Printf("marusia: top indicator not selected: %s", event.Reason)
			}
		}
	}
}

func (v *ringView) renderFrame() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	effect := "system.ring.assistant.listening"
	switch v.state {
	case turn.StateThinking:
		effect = "system.ring.assistant.thinking"
	case turn.StateSpeaking:
		effect = "system.ring.assistant.speaking"
	case turn.StateError:
		effect = "system.ring.assistant.error"
	}
	if effect == v.lastEffect {
		return nil
	}
	var params map[string]any
	if v.state == turn.StateListening || v.state == turn.StateSpeaking {
		params = map[string]any{"level": 1.0}
	}
	if err := v.pres.Effect(effect, params); err != nil {
		return err
	}
	if v.topPres != nil {
		color := capsulad.RGB{B: 180}
		switch v.state {
		case turn.StateListening:
			color = capsulad.RGB{G: 180, B: 150}
		case turn.StateSpeaking:
			color = capsulad.RGB{G: 180}
		case turn.StateError:
			color = capsulad.RGB{R: 220}
		}
		if err := v.topPres.Indicator(color); err != nil {
			return err
		}
	}
	v.lastEffect = effect
	return nil
}

func (v *ringView) Close() {
	v.closeOnce.Do(func() {
		close(v.stop)
		<-v.done
		v.capture.Close()
		if v.topCapture != nil {
			v.topCapture.Close()
		}
		if v.topPres != nil {
			_ = v.topPres.Close()
		}
		_ = v.pres.Blank()
		_ = v.pres.Close()
	})
}

// --- small helpers ----------------------------------------------------------

// timezone returns the IANA zone name when the sandbox exposes one. The vendor
// fills client_options.timezone; an abbreviation such as MSK would not identify
// the zone, so /etc/timezone and TZ are preferred and the abbreviation is last.
func timezone() string {
	if name := strings.TrimSpace(os.Getenv("TZ")); name != "" {
		return name
	}
	if data, err := os.ReadFile("/etc/timezone"); err == nil {
		if name := strings.TrimSpace(string(data)); name != "" {
			return name
		}
	}
	if name, _ := time.Now().Zone(); name != "" {
		return name
	}
	return "UTC"
}

func sleep(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
