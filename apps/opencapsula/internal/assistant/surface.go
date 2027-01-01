package assistant

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"capsulad/apps/opencapsula/internal/commands"
	"capsulad/apps/opencapsula/internal/protocol"
	"capsulad/apps/opencapsula/internal/ring"
	"capsulad/sdk/capsulad"
)

const (
	displayResource      = "display.segment.front"
	deviceSurfaceService = "capsulad.framework.v1.DeviceService"
	sensorSurfaceService = "capsulad.framework.v1.SensorService"
)

type surfaceMode struct {
	name   string
	preset string
}

var ringScenes = []surfaceMode{
	{"solid", "system.ring.static"}, {"breathe", "system.ring.breathe"},
	{"spin", "system.ring.spinner"}, {"pulse", "system.ring.pulse"},
	{"rainbow", "system.ring.rainbow"}, {"off", ""},
	{"listening", "system.ring.assistant.listening"}, {"thinking", "system.ring.assistant.thinking"},
	{"speaking", "system.ring.assistant.speaking"}, {"error", "system.ring.assistant.error"},
	{"announcing", "system.ring.assistant.ready"}, {"disconnected", "system.ring.breathe"},
}

var displayModes = []surfaceMode{
	{"text", ""}, {"clock", ""}, {"off", ""},
	{"sleep", "system.display.face.sleepy"}, {"wake", "system.display.face.neutral"}, {"face", ""},
}

const nightPreset = "system.ring.static"

func modePreset(modes []surfaceMode, name string) (string, bool) {
	for _, mode := range modes {
		if mode.name == name {
			return mode.preset, true
		}
	}
	return "", false
}

func hasPreset(presets []capsulad.PresetInfo, id string) bool {
	for _, preset := range presets {
		if preset.PresetID == id {
			return true
		}
	}
	return false
}

func supportedSurfaceModes(modes []surfaceMode, presets []capsulad.PresetInfo, clock bool) []string {
	names := make([]string, 0, len(modes))
	for _, mode := range modes {
		if (mode.name != "clock" || clock) && (mode.preset == "" || hasPreset(presets, mode.preset)) {
			names = append(names, mode.name)
		}
	}
	return names
}

func isSurfaceCommand(action string) bool {
	switch action {
	case commands.ActionLightNight, commands.ActionRingSet, commands.ActionRingReset,
		commands.ActionDisplayShow, commands.ActionDisplayReset, commands.ActionSensorsGet:
		return true
	default:
		return false
	}
}

// The dispatcher admits jobs before marking the turn complete. The turn may
// wait after draining audio without making the websocket reader wait.
type surfaceCommandJobs struct {
	mu      sync.Mutex
	pending int
	done    chan struct{}
}

func (j *surfaceCommandJobs) start() func() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.pending == surfaceCommandLimit {
		return nil
	}
	if j.pending == 0 {
		j.done = make(chan struct{})
	}
	j.pending++
	return func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		j.pending--
		if j.pending == 0 {
			close(j.done)
		}
	}
}

func (j *surfaceCommandJobs) wait(ctx context.Context) bool {
	j.mu.Lock()
	if j.pending == 0 {
		j.mu.Unlock()
		return ctx.Err() == nil
	}
	done := j.done
	j.mu.Unlock()
	select {
	case <-done:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// The slot owns one deadline-scoped request. Closing its context cannot affect
// another request's presentation, even if a grant arrives after replacement.
type surfaceOutputs struct {
	mu                                              sync.Mutex
	ring, display                                   *surfaceOutput
	ringSequence, displaySequence, nightOffSequence uint64
}

type surfaceOutput struct {
	ctx                               context.Context
	cancel                            context.CancelFunc
	until                             time.Time
	resource, kind, name, text, color string
	brightness                        int
	preset                            string
	args                              map[string]any
	cells                             []uint16
	colon                             bool
	clock                             *time.Location
	started                           bool                   // guarded by surfaceOutputs.mu
	presentation                      *capsulad.Presentation // guarded by surfaceOutputs.mu
}

func (o *surfaceOutput) data(now time.Time) map[string]any {
	m := map[string]any{o.kind: o.name, "until": o.until.UTC().Format(time.RFC3339), "seconds": max(0, int(o.until.Sub(now).Round(time.Second)/time.Second))}
	if o.text != "" {
		m["text"] = o.text
	}
	if o.color != "" {
		m["color"] = o.color
	}
	if o.brightness != 0 {
		m["brightness"] = o.brightness
	}
	return m
}

func (v *surfaceOutputs) slot(resource string) **surfaceOutput {
	if resource == displayResource {
		return &v.display
	}
	return &v.ring
}

func (v *surfaceOutputs) replace(resource, only string, next *surfaceOutput, sequence uint64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	slot := v.slot(resource)
	old := *slot
	if sequence != 0 {
		latest := &v.ringSequence
		if resource == displayResource {
			latest = &v.displaySequence
		}
		if only == "night" {
			v.nightOffSequence = max(v.nightOffSequence, sequence)
			if sequence < *latest {
				return nil
			}
		} else {
			if sequence < *latest || (next != nil && next.name == "night" && sequence < v.nightOffSequence) {
				return fmt.Errorf("surface command was superseded")
			}
			*latest = sequence
		}
	}
	if only != "" && (old == nil || old.name != only) {
		return nil
	}
	*slot = next
	if old != nil {
		old.cancel()
	}
	return nil
}

func (v *surfaceOutputs) resetAll() {
	_ = v.replace(ring.ResourceID, "", nil, 0)
	_ = v.replace(displayResource, "", nil, 0)
}

func (v *surfaceOutputs) next(resource string) *surfaceOutput {
	v.mu.Lock()
	defer v.mu.Unlock()
	o := *v.slot(resource)
	if o == nil || o.started || o.ctx.Err() != nil {
		return nil
	}
	o.started = true
	return o
}

func (v *surfaceOutputs) dropPending() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, slot := range []**surfaceOutput{&v.ring, &v.display} {
		if o := *slot; o != nil && o.presentation == nil {
			o.cancel()
			*slot = nil
		}
	}
}

func (v *surfaceOutputs) clear(o *surfaceOutput) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if slot := v.slot(o.resource); *slot == o {
		*slot = nil
	}
	o.cancel()
}

// Called only by the turn runner after releasing its own indication. New
// turns cannot acquire the microphone until this setup returns; newer alert
// or turn captures outrank an already granted temporary output.
func (s *session) showSurfaces() {
	for _, resource := range []string{ring.ResourceID, displayResource} {
		s.mu.Lock()
		var o *surfaceOutput
		if s.active == nil && s.pending == nil && len(s.turns) == 0 {
			o = s.surfaces.next(resource)
		}
		s.mu.Unlock()
		if o == nil {
			continue
		}
		if err := s.openSurface(o); err != nil {
			if o.ctx.Err() == nil {
				s.log.Printf("opencapsula: %s temporary output: %v", resource, err)
			}
			s.surfaces.clear(o)
		}
	}
}

func (s *session) openSurface(o *surfaceOutput) error {
	pres, err := s.a.client.OpenCapturePresentation(o.ctx, o.resource)
	if err != nil {
		return err
	}
	if err = o.frame(pres, time.Now()); err != nil {
		_ = pres.Close()
		return err
	}
	cap, err := s.a.client.OpenQuietCapture(o.ctx, o.resource, pres.ID())
	if err != nil {
		_ = pres.Close()
		return err
	}
	if err := waitCaptureSelection(o.ctx, cap.Info(), cap.Events()); err != nil {
		_ = pres.Close()
		cap.Close()
		return err
	}
	s.surfaces.mu.Lock()
	publish := o.ctx.Err() == nil
	if publish {
		o.presentation = pres
	}
	s.surfaces.mu.Unlock()
	if !publish {
		_ = pres.Close()
		cap.Close()
		return fmt.Errorf("temporary output was preempted")
	}
	go func() {
		defer s.surfaces.clear(o)
		defer cap.Close()
		defer pres.Close()
		for {
			var tick <-chan time.Time
			var timer *time.Timer
			if o.clock != nil {
				now := time.Now()
				timer = time.NewTimer(now.Truncate(time.Minute).Add(time.Minute).Sub(now))
				tick = timer.C
			}
			keep := false
			select {
			case <-o.ctx.Done():
			case <-cap.Done():
			case <-pres.Done():
			case event, ok := <-cap.Events():
				keep = ok && event.Selected
			case <-tick:
				keep = o.frame(pres, time.Now()) == nil
			}
			if timer != nil {
				timer.Stop()
			}
			if !keep {
				return
			}
		}
	}()
	return nil
}

// Frame submission and routing are asynchronous. Readiness does not imply
// that routing has settled: wait for a selection event, not a frame ack.
func waitCaptureSelection(ctx context.Context, granted capsulad.CaptureInfo, events <-chan capsulad.CaptureEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if granted.Selected {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		select {
		case e, ok := <-events:
			if !ok {
				return fmt.Errorf("capture closed before becoming selected")
			}
			if e.Selected {
				return ctx.Err()
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (o *surfaceOutput) frame(p interface {
	Blank() error
	Face(string, map[string]any) error
	Effect(string, map[string]any) error
	Segment([]uint16, bool) error
}, now time.Time) error {
	switch {
	case o.clock != nil:
		now = now.In(o.clock)
		h, m := now.Hour(), now.Minute()
		return p.Segment([]uint16{digits[h/10], digits[h%10], digits[m/10], digits[m%10]}, true)
	case o.cells != nil:
		return p.Segment(o.cells, o.colon)
	case o.preset == "":
		return p.Blank()
	case o.resource == displayResource:
		return p.Face(o.preset, nil)
	default:
		return p.Effect(o.preset, o.args)
	}
}

var digits = [...]uint16{63, 6, 91, 79, 102, 109, 125, 7, 127, 111}

func surfaceText(text string) ([]uint16, error) {
	if len(text) == 0 {
		return nil, fmt.Errorf("text requires 1..4 segment characters")
	}
	glyph := map[byte]uint16{' ': 0, '-': 64, '_': 8, 'A': 119, 'B': 124, 'C': 57, 'D': 94, 'E': 121, 'F': 113, 'G': 61, 'H': 118, 'I': 6, 'J': 30, 'K': 118, 'L': 56, 'M': 55, 'N': 84, 'O': 63, 'P': 115, 'Q': 103, 'R': 80, 'S': 109, 'T': 120, 'U': 62, 'V': 62, 'W': 62, 'X': 118, 'Y': 110, 'Z': 91}
	text = strings.ReplaceAll(text, "°", "@")
	glyph['@'] = 99
	cells := make([]uint16, 0, len(text))
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '.' {
			if len(cells) == 0 {
				return nil, fmt.Errorf("decimal point requires a preceding character")
			}
			cells[len(cells)-1] |= 128
			continue
		}
		if c == ':' {
			if len(cells) != 2 || strings.Count(text, ":") != 1 {
				return nil, fmt.Errorf("colon must appear between the second and third characters")
			}
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if c >= '0' && c <= '9' {
			cells = append(cells, digits[c-'0'])
			continue
		}
		mask, ok := glyph[c]
		if !ok {
			return nil, fmt.Errorf("unsupported segment character")
		}
		cells = append(cells, mask)
	}
	if len(cells) == 0 || len(cells) > 4 {
		return nil, fmt.Errorf("text requires 1..4 segment characters")
	}
	return cells, nil
}

func surfaceString(c *protocol.Command, key string) (string, error) {
	if _, exists := c.Args[key]; !exists {
		return "", nil
	}
	value, ok := c.String(key)
	if !ok {
		return "", fmt.Errorf("%s must be text", key)
	}
	return strings.TrimSpace(value), nil
}

func surfaceNumber(c *protocol.Command, key string, limit int) (int, error) {
	value, exists := c.Args[key]
	if !exists {
		return 0, nil
	}
	var n float64
	switch value := value.(type) {
	case float64:
		n = value
	case int:
		n = float64(value)
	default:
		return 0, fmt.Errorf("%s must be numeric", key)
	}
	if math.IsNaN(n) || n < 0 || n > float64(limit) {
		return 0, fmt.Errorf("%s must be in 0..%d", key, limit)
	}
	return int(math.Round(n)), nil
}

func ringOutput(o *surfaceOutput, c *protocol.Command) error {
	name, err := surfaceString(c, "scene")
	if err != nil {
		return err
	}
	o.name = strings.ToLower(name)
	if o.name == "" {
		o.name = "solid"
	}
	color, err := surfaceString(c, "color")
	if err != nil {
		return err
	}
	color = strings.ToLower(strings.TrimPrefix(color, "#"))
	var supplied capsulad.RGB
	if color != "" {
		n, err := strconv.ParseUint(color, 16, 24)
		if len(color) != 6 || err != nil {
			return fmt.Errorf("color must be RRGGBB")
		}
		supplied = capsulad.RGB{R: uint8(n >> 16), G: uint8(n >> 8), B: uint8(n)}
	}
	if c.Action == commands.ActionLightNight {
		o.name = "night"
	} else if o.name == "night" {
		return fmt.Errorf("use light.night for a night light")
	}
	if o.name == "night" {
		o.preset = nightPreset
	} else {
		var known bool
		o.preset, known = modePreset(ringScenes, o.name)
		if !known {
			return fmt.Errorf("unknown ring scene %q", o.name)
		}
	}
	o.brightness, err = surfaceNumber(c, "brightness", 100)
	if err != nil {
		return err
	}
	gain := float64(o.brightness) / 100
	if _, supplied := c.Args["brightness"]; !supplied {
		gain = 1
		if o.name == "night" {
			gain = .2
		}
	}
	scale := func(c capsulad.RGB) capsulad.RGB {
		return capsulad.RGB{R: uint8(math.Round(float64(c.R) * gain)), G: uint8(math.Round(float64(c.G) * gain)), B: uint8(math.Round(float64(c.B) * gain))}
	}
	rgb := capsulad.RGB{R: 0, G: 220, B: 180}
	switch o.name {
	case "off":
		o.brightness = 0
		return nil
	case "night":
		rgb = capsulad.RGB{R: 255, G: 156, B: 66}
	case "spin":
		rgb = capsulad.RGB{G: 136, B: 255}
	case "pulse":
		rgb = capsulad.RGB{G: 136, B: 255}
	case "breathe":
		rgb = capsulad.RGB{G: 200, B: 120}
	case "rainbow":
		o.args = map[string]any{"color": scale(capsulad.RGB{R: 255}), "color_b": scale(capsulad.RGB{G: 255}), "color_c": scale(capsulad.RGB{B: 255})}
		return nil
	case "listening", "thinking", "speaking", "error", "announcing":
		if _, supplied := c.Args["brightness"]; supplied {
			return fmt.Errorf("assistant scene brightness is not adjustable")
		}
		return nil
	case "disconnected":
		o.args = map[string]any{"color": scale(capsulad.RGB{R: 200, G: 120})}
		return nil
	}
	if color != "" {
		rgb = supplied
		o.color = color
	}
	o.args = map[string]any{"color": scale(rgb)}
	return nil
}

type surfaceResources struct {
	Resources []struct {
		ID        string `json:"resourceId"`
		Available bool   `json:"available"`
		Segment   struct {
			Digits int  `json:"digitCount"`
			Colon  bool `json:"supportsColon"`
		} `json:"segment"`
		Ring struct {
			RGB bool `json:"supportsRgb"`
		} `json:"ring"`
	} `json:"resources"`
}

type surfaceHardware struct {
	rgbRing bool
	digits  int
	colon   bool
}

func (h surfaceHardware) supports(action string) bool {
	switch action {
	case commands.ActionLightNight, commands.ActionRingSet, commands.ActionRingReset:
		return h.rgbRing
	case commands.ActionDisplayShow, commands.ActionDisplayReset:
		return h.digits > 0
	default:
		return true
	}
}

func (a *Assistant) discoverSurfaceHardware(ctx context.Context) surfaceHardware {
	var resources surfaceResources
	if err := a.client.CallJSON(ctx, "", deviceSurfaceService, "ListResources", nil, &resources, 2*time.Second); err != nil {
		return surfaceHardware{}
	}
	rgb, digits, colon := resources.supported()
	return surfaceHardware{rgbRing: rgb, digits: digits, colon: colon}
}

func (r surfaceResources) supported() (ringOK bool, digits int, colon bool) {
	for _, resource := range r.Resources {
		if !resource.Available {
			continue
		}
		switch resource.ID {
		case ring.ResourceID:
			ringOK = resource.Ring.RGB
		case displayResource:
			digits, colon = resource.Segment.Digits, resource.Segment.Colon
		}
	}
	return
}

// Commit only while the admitted turn is still live. A canceled preparation
// or reset must not change output after the conversation/dismissal ends.
func (s *session) commitSurface(ctx context.Context, active *turn, resource, only string, next *surfaceOutput, sequence uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.active != active || s.ctx.Err() != nil {
		return fmt.Errorf("surface command no longer belongs to an active turn")
	}
	return s.surfaces.replace(resource, only, next, sequence)
}

func (s *session) surfaceCommand(ctx context.Context, active *turn, c *protocol.Command, sequence uint64) (map[string]any, error) {
	resource := ring.ResourceID
	if c.Action == commands.ActionDisplayShow || c.Action == commands.ActionDisplayReset {
		resource = displayResource
	}
	switch c.Action {
	case commands.ActionSensorsGet:
		return s.sensors(ctx, active)
	case commands.ActionRingReset, commands.ActionDisplayReset:
		if err := s.commitSurface(ctx, active, resource, "", nil, sequence); err != nil {
			return nil, err
		}
		return map[string]any{"reset": true}, nil
	case commands.ActionLightNight:
		on, ok := c.Args["on"].(bool)
		if !ok {
			return nil, fmt.Errorf("light.night requires on")
		}
		if !on {
			if err := s.commitSurface(ctx, active, resource, "night", nil, sequence); err != nil {
				return nil, err
			}
			return map[string]any{"on": false}, nil
		}
	}
	seconds, err := surfaceNumber(c, "seconds", 12*60*60)
	if err != nil {
		return nil, err
	}
	if seconds == 0 {
		seconds = 10 * 60
	}
	o := &surfaceOutput{resource: resource, kind: "scene"}
	if resource == ring.ResourceID {
		if err := ringOutput(o, c); err != nil {
			return nil, err
		}
	} else {
		o.kind = "mode"
		o.name, err = surfaceString(c, "mode")
		if err != nil {
			return nil, err
		}
		o.name = strings.ToLower(o.name)
		o.text, err = surfaceString(c, "text")
		if err != nil {
			return nil, err
		}
		o.brightness, err = surfaceNumber(c, "brightness", 100)
		if err != nil {
			return nil, err
		}
		if o.brightness != 0 {
			return nil, fmt.Errorf("display brightness is controlled by the framework")
		}
		if o.name == "" {
			o.name = "face"
			if o.text != "" {
				o.name = "text"
			}
		}
		switch o.name {
		case "text":
			o.cells, err = surfaceText(o.text)
			if err != nil {
				return nil, err
			}
			o.colon = strings.Contains(o.text, ":")
		case "clock", "off", "face", "sleep", "wake":
			o.preset, _ = modePreset(displayModes, o.name)
		default:
			return nil, fmt.Errorf("unknown display mode %q", o.name)
		}
		if o.name != "text" {
			o.text = ""
		}
	}
	digitCount, colon := s.surfaceHardware.digits, s.surfaceHardware.colon
	if resource == displayResource {
		if len(o.cells) > digitCount || (o.colon && !colon) || (o.name == "clock" && (digitCount < 4 || !colon)) {
			return nil, fmt.Errorf("display format exceeds available segment resources")
		}
	}
	if o.name == "face" {
		if err := s.commitSurface(ctx, active, resource, "", nil, sequence); err != nil {
			return nil, err
		}
		return map[string]any{"mode": "face", "baseline": true}, nil
	}
	if o.name == "clock" {
		o.clock, err = s.surfaceClockZone(ctx)
		if err != nil {
			return nil, err
		}
	}
	if o.preset != "" {
		presets, err := s.a.client.ListPresets(ctx, resource)
		if err != nil {
			return nil, err
		}
		if !hasPreset(presets, o.preset) {
			return nil, fmt.Errorf("preset %s is unavailable", o.preset)
		}
	}
	now := time.Now()
	o.until = now.Add(time.Duration(seconds) * time.Second)
	o.ctx, o.cancel = context.WithDeadline(s.ctx, o.until)
	if err := s.commitSurface(ctx, active, resource, "", o, sequence); err != nil {
		o.cancel()
		return nil, err
	}
	result := o.data(now)
	result["pending"] = true
	if o.name == "night" {
		result["on"] = true
	}
	return result, nil
}

func (s *session) surfaceClockZone(ctx context.Context) (*time.Location, error) {
	var snapshot struct {
		Timezone string `json:"timezone"`
	}
	if err := s.a.client.CallJSON(ctx, "capsulad.clock", "capsulad.contracts.clock.v1.ClockService", "GetState", nil, &snapshot, 2*time.Second); err != nil {
		return nil, fmt.Errorf("standard clock provider unavailable: %w", err)
	}
	if snapshot.Timezone == "" {
		return nil, fmt.Errorf("clock timezone unavailable")
	}
	zone, err := time.LoadLocation(snapshot.Timezone)
	if err != nil {
		return nil, fmt.Errorf("clock timezone unavailable: %w", err)
	}
	return zone, nil
}

func (s *session) sensors(ctx context.Context, active *turn) (map[string]any, error) {
	out := map[string]any{"state": active.State().String()}
	var resources surfaceResources
	if err := s.a.client.CallJSON(ctx, "", deviceSurfaceService, "ListResources", nil, &resources, 2*time.Second); err == nil {
		ringOK, digits, colon := resources.supported()
		out["has_ring"], out["has_display"] = ringOK, digits > 0
		if ringOK {
			presets, _ := s.a.client.ListPresets(ctx, ring.ResourceID)
			out["ring_scenes"] = supportedSurfaceModes(ringScenes, presets, false)
		}
		if digits > 0 {
			presets, _ := s.a.client.ListPresets(ctx, displayResource)
			clock := false
			if digits >= 4 && colon {
				_, err := s.surfaceClockZone(ctx)
				clock = err == nil
			}
			out["display_modes"] = supportedSurfaceModes(displayModes, presets, clock)
		}
	}
	var info struct {
		Backends []struct {
			Subsystem string `json:"subsystem"`
			Status    string `json:"status"`
		} `json:"subsystemBackends"`
	}
	if err := s.a.client.CallJSON(ctx, "", deviceSurfaceService, "GetInfo", nil, &info, 2*time.Second); err == nil {
		for _, cap := range info.Backends {
			switch cap.Subsystem {
			case "ring", "segment":
				switch cap.Status {
				case "BACKEND_AVAILABLE", "BACKEND_PARTIAL", "BACKEND_UNAVAILABLE", "BACKEND_UNVERIFIED":
					out[cap.Subsystem+"_backend_status"] = cap.Status
				}
			}
		}
	}
	if state, err := s.a.client.AudioState(ctx); err == nil {
		out["mic_muted"] = state.MicrophoneMuted
	}
	var sensors struct {
		Sensors []struct {
			ID   string `json:"sensorId"`
			Unit string `json:"unit"`
		} `json:"sensors"`
	}
	if err := s.a.client.CallJSON(ctx, "", sensorSurfaceService, "ListSensors", nil, &sensors, 2*time.Second); err == nil {
		out["has_light"] = false
		for _, sensor := range sensors.Sensors {
			if sensor.ID != "sensor.ambient_light" {
				continue
			}
			out["has_light"] = true
			if sensor.Unit != "lux" {
				break
			}
			var sample struct {
				Unit  string  `json:"unit"`
				Value float64 `json:"value"`
			}
			if err := s.a.client.CallJSON(ctx, "", sensorSurfaceService, "ReadSensor", map[string]string{"sensorId": sensor.ID}, &sample, 2*time.Second); err == nil &&
				sample.Unit == "lux" && !math.IsNaN(sample.Value) && !math.IsInf(sample.Value, 0) && sample.Value >= 0 {
				out["lux"] = sample.Value
			}
			break
		}
	}
	s.surfaces.mu.Lock()
	defer s.surfaces.mu.Unlock()
	now := time.Now()
	for key, o := range map[string]*surfaceOutput{"ring": s.surfaces.ring, "display": s.surfaces.display} {
		if o == nil || o.ctx.Err() != nil {
			continue
		}
		data := o.data(now)
		data["pending"] = o.presentation == nil
		if o.presentation != nil {
			data["visible"] = o.presentation.Visible()
		}
		out[key] = data
	}
	return out, nil
}
