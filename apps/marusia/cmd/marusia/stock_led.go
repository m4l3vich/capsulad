package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"capsulad/apps/marusia/internal/vkclient"
	"capsulad/sdk/capsulad"
)

const (
	stockLEDSegmentResource = "display.segment.front"
	stockLEDSegmentChannels = 30
	stockLEDMaxColors       = 24
	stockLEDMaxBrightness   = 72
	stockLEDMaxFrames       = 4096
	stockLEDMaxIterations   = 1000
)

type stockLEDAnimation struct {
	TypeURL    string
	Iterations int
	Frames     []stockLEDFrame
}

type stockLEDFrame struct {
	Ring        []capsulad.RGB
	Cells       []uint16
	ColonTop    bool
	ColonBottom bool
	Duration    time.Duration
}

func parseStockLEDAnimation(commandType string, payload []byte, pixels int) (*stockLEDAnimation, error) {
	var ring bool
	switch commandType {
	case "led_animation":
		ring = true
		if pixels < 1 || pixels > stockLEDMaxColors {
			return nil, errors.New("unsupported ring geometry")
		}
	case "led_digits_animation":
	default:
		return nil, fmt.Errorf("unsupported LED command %q", commandType)
	}
	root, err := decodeStockJSONObject(payload)
	if err != nil {
		return nil, errors.New("invalid LED animation")
	}
	rawFrames, ok := root["frames"]
	if !ok || !jsonArray(rawFrames) {
		return nil, errors.New("LED animation frames must be an array")
	}
	var items []json.RawMessage
	if json.Unmarshal(rawFrames, &items) != nil || len(items) == 0 || len(items) > stockLEDMaxFrames {
		return nil, errors.New("invalid LED animation frames")
	}
	iterations, err := stockJSONInteger(root["iteration_count"])
	if err != nil || iterations < 1 || iterations > stockLEDMaxIterations || iterations*int64(len(items)) > stockLEDMaxFrames {
		return nil, errors.New("invalid LED animation iteration_count")
	}

	anim := &stockLEDAnimation{TypeURL: commandType, Iterations: int(iterations), Frames: make([]stockLEDFrame, 0, len(items))}
	var current [stockLEDMaxBrightness]byte
	var usedDuration bool
	for _, raw := range items {
		fields, err := decodeStockJSONObject(raw)
		if err != nil {
			return nil, errors.New("invalid LED animation frame")
		}
		var next [stockLEDMaxBrightness]byte
		var specified [2]uint64
		if value, ok := fields["brightness"]; ok {
			if err := parseStockLEDBrightness(value, &next, &specified); err != nil {
				return nil, err
			}
		}
		if value, ok := fields["colors"]; ok {
			if err := parseStockLEDColors(value, &next, &specified); err != nil {
				return nil, err
			}
		}
		stamp, fromDuration, err := stockLEDFrameStamp(fields)
		if err != nil {
			return nil, err
		}
		if len(anim.Frames) > 0 && usedDuration != fromDuration {
			return nil, errors.New("mixed animation timing")
		}
		if fromDuration {
			usedDuration = true
		} else if len(anim.Frames) > 0 {
			previous := anim.Frames[len(anim.Frames)-1].Duration
			if stamp < previous {
				return nil, errors.New("LED animation seconds must be monotonic")
			}
			anim.Frames[len(anim.Frames)-1].Duration = stamp - previous
		}
		for i := range current {
			if specified[i>>6]&(uint64(1)<<(uint(i)&63)) != 0 {
				current[i] = next[i]
			}
		}
		frame := stockLEDFrame{Duration: stamp}
		if ring {
			frame.Ring = make([]capsulad.RGB, pixels)
			for pixel := range frame.Ring {
				frame.Ring[pixel] = capsulad.RGB{
					R: current[pixel*3],
					G: current[pixel*3+1],
					B: current[pixel*3+2],
				}
			}
		} else {
			frame.Cells = make([]uint16, 4)
			for digit, base := range []int{0, 7, 16, 23} {
				for segment := 0; segment < 7; segment++ {
					if current[base+segment] != 0 {
						frame.Cells[digit] |= 1 << segment
					}
				}
			}
			frame.ColonTop = current[14] != 0
			frame.ColonBottom = current[15] != 0
		}
		anim.Frames = append(anim.Frames, frame)
	}
	if !usedDuration {
		last := len(anim.Frames) - 1
		if last > 0 {
			anim.Frames[last].Duration /= time.Duration(last)
		} else {
			anim.Frames[last].Duration = 0
		}
	}
	remaining := 30 * time.Second / time.Duration(anim.Iterations)
	for _, frame := range anim.Frames {
		if frame.Duration < 0 || frame.Duration > remaining {
			return nil, errors.New("invalid LED animation duration")
		}
		remaining -= frame.Duration
	}
	return anim, nil
}

func decodeStockJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return nil, errors.New("not a JSON object")
	}
	return object, nil
}

func jsonArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

func stockJSONNumber(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' || string(trimmed) == "null" {
		return 0, false
	}
	var number float64
	err := json.Unmarshal(trimmed, &number)
	return number, err == nil
}

func stockJSONInteger(raw json.RawMessage) (int64, error) {
	number, ok := stockJSONNumber(raw)
	if !ok || number != math.Trunc(number) || number < math.MinInt64 || number > math.MaxInt64 {
		return 0, errors.New("not an integer")
	}
	return int64(number), nil
}

func stockLEDFrameStamp(fields map[string]json.RawMessage) (time.Duration, bool, error) {
	if raw, ok := fields["duration"]; ok {
		if seconds, numeric := stockJSONNumber(raw); numeric && seconds >= 0 && seconds <= float64(math.MaxInt64)/float64(time.Second) {
			return time.Duration(int64(seconds * float64(time.Second))), true, nil
		}
	}
	raw, ok := fields["seconds"]
	if !ok {
		return 0, false, errors.New("LED animation frame missing duration or seconds")
	}
	seconds, numeric := stockJSONNumber(raw)
	if !numeric || seconds < 0 || seconds > float64(math.MaxInt64)/float64(time.Second) {
		return 0, false, errors.New("invalid LED animation seconds")
	}
	return time.Duration(int64(seconds * float64(time.Second))), false, nil
}

func parseStockLEDBrightness(raw json.RawMessage, values *[stockLEDMaxBrightness]byte, specified *[2]uint64) error {
	if !jsonArray(raw) {
		return errors.New("LED animation brightness must be an array")
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || len(entries) > stockLEDMaxBrightness {
		return errors.New("invalid LED animation brightness")
	}
	for i, entry := range entries {
		value, ok := stockJSONNumber(entry)
		if !ok || value < 0 || value > 255 {
			return errors.New("invalid LED animation brightness value")
		}
		values[i] = byte(int(value))
		specified[i>>6] |= uint64(1) << (uint(i) & 63)
	}
	return nil
}

func parseStockLEDColors(raw json.RawMessage, values *[stockLEDMaxBrightness]byte, specified *[2]uint64) error {
	if !jsonArray(raw) {
		return errors.New("LED animation colors must be an array")
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || len(entries) > stockLEDMaxColors {
		return errors.New("invalid LED animation colors")
	}
	for i, entry := range entries {
		var text string
		if json.Unmarshal(entry, &text) != nil {
			return errors.New("invalid LED animation color")
		}
		color, err := parseStockLEDColor(text)
		if err != nil {
			return err
		}
		base := i * 3
		values[base], values[base+1], values[base+2] = color.R, color.G, color.B
		for channel := base; channel < base+3; channel++ {
			specified[channel>>6] |= uint64(1) << (uint(channel) & 63)
		}
	}
	return nil
}

func parseStockLEDColor(text string) (capsulad.RGB, error) {
	switch {
	case len(text) == 7 && text[0] == '#':
		var channels [3]byte
		for i := range channels {
			value, err := strconv.ParseUint(text[1+i*2:3+i*2], 16, 8)
			if err != nil {
				return capsulad.RGB{}, errors.New("invalid LED animation color")
			}
			channels[i] = byte(value)
		}
		return capsulad.RGB{R: channels[0], G: channels[1], B: channels[2]}, nil
	case len(text) == 4 && text[0] == '#':
		var channels [3]byte
		for i := range channels {
			value, err := strconv.ParseUint(text[1+i:2+i], 16, 8)
			if err != nil {
				return capsulad.RGB{}, errors.New("invalid LED animation color")
			}
			channels[i] = byte(value)
		}
		return capsulad.RGB{R: channels[0], G: channels[1], B: channels[2]}, nil
	case strings.HasPrefix(text, "rgb(") && strings.HasSuffix(text, ")"):
		parts := strings.Split(text[4:len(text)-1], ",")
		if len(parts) != 3 {
			return capsulad.RGB{}, errors.New("invalid LED animation color")
		}
		var channels [3]byte
		for i, part := range parts {
			value, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || value < 0 || value > 255 {
				return capsulad.RGB{}, errors.New("invalid LED animation color")
			}
			channels[i] = byte(value)
		}
		return capsulad.RGB{R: channels[0], G: channels[1], B: channels[2]}, nil
	default:
		return capsulad.RGB{}, errors.New("invalid LED animation color")
	}
}

var nightColors = map[string]string{
	"red": "#FF0000", "yellow": "#B05000", "green": "#00FF00", "cyan": "#00BFFF", "blue": "#0000FF",
	"purple": "#800080", "turquoise": "#00732F", "orange": "#FF4B00", "white": "#FFFFFF",
}

type stockLight struct {
	Enabled  *bool   `json:"enabled"`
	Mode     string  `json:"mode"`
	Color    string  `json:"color"`
	Speed    *int    `json:"speed"`
	Revision *uint64 `json:"revision"`
}

func (s stockLight) ringValues() (map[string]any, []string, error) {
	color := s.Color
	if named, ok := nightColors[color]; ok {
		color = named
	}
	rgb, err := parseStockLEDColor(color)
	if err != nil {
		return nil, nil, err
	}
	values := map[string]any{"effect": "static", "palette": fmt.Sprintf("#%02X%02X%02X", rgb.R, rgb.G, rgb.B)}
	fields := []string{"effect", "palette"}
	switch s.Mode {
	case "", "static":
	case "breathing":
		speed := 50
		if s.Speed != nil {
			speed = min(100, max(0, *s.Speed))
		}
		// Neutral stock speed 50 maps to the ring's normal rate.
		values["effect"] = "breathe"
		values["speed"] = max(.1, float64(speed)/50)
		fields = append(fields, "speed")
	default:
		return nil, nil, errors.New("unsupported night light mode")
	}
	return values, fields, nil
}

func (d *device) nightLight(ctx context.Context, raw json.RawMessage) error {
	var s stockLight
	if json.Unmarshal(raw, &s) != nil || s.Enabled == nil {
		return errors.New("invalid night light settings")
	}
	stock := &d.a.control.stock
	if older(s.Revision, stock.lightRevision) {
		return nil
	}
	if *s.Enabled {
		values, fields, err := s.ringValues()
		if err != nil {
			return err
		}
		const service = "capsulad.contracts.ring.v1.RingService"
		var snapshot struct {
			Revision json.RawMessage `json:"revision"`
		}
		if err := d.a.client.CallJSON(ctx, "capsulad.ring", service, "GetSettings", struct{}{}, &snapshot, 5*time.Second); err != nil {
			return err
		}
		if len(snapshot.Revision) == 0 {
			snapshot.Revision = json.RawMessage(`"0"`)
		}
		request := map[string]any{"expectedRevision": snapshot.Revision, "values": values, "updateFields": fields}
		if err := d.a.client.CallJSON(ctx, "capsulad.ring", service, "UpdateSettings", request, nil, 5*time.Second); err != nil {
			return err
		}
	}
	if _, err := d.a.client.SetAssistantLights(ctx, s.Enabled, nil); err != nil {
		return err
	}
	if s.Revision != nil {
		stock.lightRevision = s.Revision
	}
	stock.changed("night_light")
	return nil
}

func playStockLEDFrames(ctx context.Context, anim *stockLEDAnimation, send func(stockLEDFrame) error, wait func(context.Context, time.Duration) error) error {
	if anim == nil || len(anim.Frames) == 0 {
		return nil
	}
	for range anim.Iterations {
		for _, frame := range anim.Frames {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := send(frame); err != nil {
				return err
			}
			if wait != nil {
				if err := wait(ctx, frame.Duration); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (d *device) stockLEDAnimationCommand(ctx context.Context, cmd vkclient.Command) error {
	if d == nil || d.a == nil || d.a.client == nil {
		return errors.New("device unavailable")
	}
	var info struct {
		Resources []struct {
			ResourceID string `json:"resourceId"`
			Available  bool
			Ring       struct {
				PixelCount int `json:"pixelCount"`
			}
			Segment struct {
				DigitCount int `json:"digitCount"`
			}
		}
	}
	if err := d.a.client.CallJSON(ctx, "", deviceService, "ListResources", nil, &info, 2*time.Second); err != nil {
		return err
	}
	var pixels, digits int
	for _, r := range info.Resources {
		if !r.Available {
			continue
		}
		switch r.ResourceID {
		case ringResource:
			pixels = r.Ring.PixelCount
		case stockLEDSegmentResource:
			digits = r.Segment.DigitCount
		}
	}
	if cmd.TypeURL == "led_digits_animation" && digits != 4 {
		return errors.New("four-digit display unavailable")
	}
	anim, err := parseStockLEDAnimation(cmd.TypeURL, cmd.Payload, pixels)
	if err != nil {
		return err
	}
	resource := ringResource
	if cmd.TypeURL == "led_digits_animation" {
		resource = stockLEDSegmentResource
	}
	if !d.active {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		d.a.mu.Lock()
		d.a.cancelAnimation = cancel
		d.a.mu.Unlock()
		defer func() {
			cancel()
			d.a.mu.Lock()
			d.a.cancelAnimation = nil
			d.a.mu.Unlock()
		}()
	}
	presentation, err := d.a.client.OpenCapturePresentation(ctx, resource)
	if err != nil {
		return fmt.Errorf("LED presentation unavailable: %w", err)
	}
	defer presentation.Close()
	var capture *capsulad.Capture
	defer func() {
		if capture != nil {
			capture.Close()
		}
	}()
	send := func(frame stockLEDFrame) error {
		if resource == ringResource {
			return presentation.Ring(frame.Ring)
		}
		return presentation.SegmentDots(frame.Cells, frame.ColonTop, frame.ColonBottom)
	}
	started := false
	play := func(frame stockLEDFrame) error {
		if err := send(frame); err != nil {
			return err
		}
		if !started {
			started = true
			var err error
			if d.active {
				capture, err = d.a.client.OpenCapture(ctx, resource, presentation.ID(), capsulad.CaptureModeUnspecified)
			} else {
				capture, err = d.a.client.OpenQuietCapture(ctx, resource, presentation.ID())
			}
			if err != nil {
				return fmt.Errorf("LED capture unavailable: %w", err)
			}
			if !capture.Info().Selected {
				return errors.New("animation preempted")
			}
		}
		return nil
	}
	return playStockLEDFrames(ctx, anim, play, func(ctx context.Context, length time.Duration) error {
		timer := time.NewTimer(length)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-presentation.Done():
				return errors.New("animation presentation ended")
			case event, ok := <-capture.Events():
				if !ok || !event.Selected {
					return errors.New("animation interrupted")
				}
			case <-timer.C:
				return nil
			}
		}
	})
}
