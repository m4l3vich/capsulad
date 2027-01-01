package daemon

import (
	"path/filepath"
	"testing"
	"time"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/backend"
	"capsulad/internal/backend/profile"
	"capsulad/internal/ids"
	"capsulad/internal/logbus"
	"capsulad/internal/settings"
)

type fixedLux struct {
	lux   float64
	reads int
}

func (s *fixedLux) List() []backend.SensorInfo { return nil }
func (s *fixedLux) Read(string) (float64, bool) {
	s.reads++
	return s.lux, true
}
func (s *fixedLux) Close() error { return nil }

func drainWake(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// The auto-brightness loop needs its 100 ms tick only while a level fades
// toward its target. A step reports that, wakes the writer for every level it
// moves, and samples the sensor no more often than the poll interval.
func TestAutoBrightnessStepReportsFadeAndWakesWriter(t *testing.T) {
	t.Run("night boundaries", func(t *testing.T) {
		n := clockNight{run: "current", start: 22 * 3600, stop: 7 * 3600}
		for _, tc := range []struct {
			hour   int
			zone   string
			active bool
		}{{21, "UTC", false}, {22, "UTC", true}, {0, "UTC", true}, {6, "UTC", true}, {7, "UTC", false}, {21, "Europe/Moscow", true}} {
			n.update(time.Date(2026, 1, 1, tc.hour, 0, 0, 0, time.UTC), tc.zone)
			if n.active != tc.active {
				t.Fatalf("%+v: active %v", tc, n.active)
			}
		}
		n.start, n.stop = 9*3600, 17*3600
		for _, hour := range []int{8, 9, 16, 17} {
			n.update(time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC), "UTC")
			if n.active != (hour >= 9 && hour < 17) {
				t.Fatalf("day window at %d: %v", hour, n.active)
			}
		}
	})
	const ring = "light.ring.main"
	clock := ids.NewClock()
	logs, err := logbus.New(clock, 1000, "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := settings.OpenUser(filepath.Join(t.TempDir(), "settings.json"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		clock: clock, logs: logs, user: store,
		resources: map[string]*frameworkv1.ResourceInfo{
			ring: {ResourceId: ring, Kind: frameworkv1.ResourceKind_RESOURCE_LED_RING},
		},
		autoLvl:    map[string]float64{},
		autoWake:   make(chan struct{}, 1),
		outputWake: make(chan struct{}, 1),
	}
	if _, err := store.Update(0, settings.UserSettings{BrightnessMode: map[string]string{ring: settings.BrightnessAuto}}, []string{"brightness_mode"}); err != nil {
		t.Fatal(err)
	}
	curve := profile.RK3308Rev4Stock.Brightness
	sensor := &fixedLux{lux: 40000} // above MaxLux: target 1
	st := autoBrightnessState{targets: map[string]float64{}}
	now := time.Unix(100, 0)

	// The first sample applies immediately and is already at its target.
	if animating := d.autoBrightnessStep(&st, curve, sensor, true, now); animating {
		t.Fatal("first sample reported a fade")
	}
	if !drainWake(d.outputWake) || d.autoLvl[ring] != 1 {
		t.Fatalf("first sample: level %v, writer not woken", d.autoLvl[ring])
	}
	// Nothing to do until the next sample: no writer wake, no sensor read.
	if animating := d.autoBrightnessStep(&st, curve, sensor, true, now.Add(curve.Tick)); animating || drainWake(d.outputWake) || sensor.reads != 1 {
		t.Fatalf("settled step: animating=%v reads=%d", animating, sensor.reads)
	}
	// A darker room fades down one step per tick, waking the writer each time,
	// and reports the fade until it reaches the target.
	sensor.lux = 0
	now = now.Add(curve.PollInterval)
	steps := 0
	for animating := true; animating; steps++ {
		animating = d.autoBrightnessStep(&st, curve, sensor, true, now)
		if !drainWake(d.outputWake) {
			t.Fatalf("fade step %d did not wake the writer", steps)
		}
		now = now.Add(curve.Tick)
		if steps > 40 {
			t.Fatal("fade never settled")
		}
	}
	if got := d.autoLvl[ring]; got != curve.AutoFloor && got != 0 {
		// ambientBrightness(0 lux) is 0; the auto floor is applied on read.
		t.Fatalf("faded level = %v", got)
	}
	if steps < 10 {
		t.Fatalf("fade took %d steps, want a gradual fade", steps)
	}

	// A mode change drops the cached level and wakes the brightness loop so
	// the target is re-adopted at once, not at the next sample.
	drainWake(d.autoWake)
	prev := d.user.Get().Values
	next := d.user.Get().Values
	next.BrightnessMode = map[string]string{}
	d.resetAutoLevels(&prev, &next)
	if !drainWake(d.autoWake) {
		t.Fatal("mode change did not wake the brightness loop")
	}
}
