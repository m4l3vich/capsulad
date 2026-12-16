package profile

import (
	"reflect"
	"testing"
	"time"
)

// TestRK3308Rev4StockLiterals pins every field to the value the framework
// hard-coded before the profile existed. A change here is a hardware contract
// change, not a refactor.
func TestRK3308Rev4StockLiterals(t *testing.T) {
	want := Profile{
		ID:       "rk3308-capsula-mini-rev4-stock",
		Platform: "mini-rockchip-stock",
		Model: Model{
			BoardRevision:      "Capsula-mini-4",
			ModelFallback:      "Capsula Mini Rockchip (model probe unavailable)",
			SoC:                "Rockchip RK3308",
			SoCMatch:           "rk3308",
			KernelFallback:     "unknown",
			ImageModelFallback: "Capsula-mini (RK3308, from stock image metadata)",
		},
		Serial: Serial{
			Path:   "/proc/cpuinfo",
			Fields: []string{"Serial", "Serial Number"},
		},
		Audio: Audio{
			Sink:             "master",
			Source:           "speex",
			MicEnableGPIO:    21,
			PlaybackFormat:   "PCM_S16LE",
			PlaybackRateHz:   48000,
			PlaybackChannels: 2,
			CaptureFormat:    "PCM_S16LE",
			CaptureRateHz:    16000,
			CaptureChannels:  1,
		},
		LED: LED{
			TopLEDsPath:                  "/dev/topleds",
			MultiCtrlPath:                "/dev/led_multi_ctrl",
			SysfsClassDir:                "/sys/class/leds",
			DefaultPath:                  "/dev/led_multi_ctrl",
			WS2812Channels:               36,
			WS2812Pixels:                 12,
			MultiCtrlChannels:            30,
			SegmentDigits:                4,
			SegmentsPerDigit:             7,
			Gamma:                        2.2,
			StockVolumeAnimation:         "/usr/share/voice-agent/led/volume.json",
			StockVolumeMuteAnimation:     "/usr/share/voice-agent/led/volume_mute.json",
			StockVolumeFrameEntries:      12,
			StockAssistantListening:      "/usr/share/voice-agent/led/listening.json",
			StockAssistantListeningStart: "/usr/share/voice-agent/led/listening_start.json",
			StockAssistantFrameEntries:   12,
			StockAssistantReady:          "/usr/share/voice-agent/led/ready.json",
			StockAssistantThinking:       "/usr/share/voice-agent/led/thinking_loop.json",
			StockAssistantSpeaking:       "/usr/share/voice-agent/led/speaking.json",
			StockAssistantError:          "/usr/share/voice-agent/led/speaking_error.json",
		},
		Input: Input{
			EventDir:         "/dev/input",
			EventPrefix:      "event",
			KeymapCompatible: "gpio-keys",
		},
		Watchdog: Watchdog{
			Path:           "/dev/watchdog",
			DefaultTimeout: 30 * time.Second,
			StatusID:       "rockchip.syswatchdog",
			Nowayout:       true,
		},
		Wifi: Wifi{
			StockConfigPaths:  []string{"/etc/wpa_supplicant.conf", "/etc/wpa_supplicant/wpa_supplicant.conf"},
			StockCtrlDirs:     []string{"/var/run/wpa_supplicant", "/run/wpa_supplicant"},
			RestoreConfigPath: "/etc/wpa_supplicant.conf",
			AdoptStock:        true,
		},
		Deploy: Deploy{
			InitScript:          "/etc/init.d/S99capsulad.sh",
			BootHookName:        "S99capsulad.sh",
			LegacyDataDir:       "/data/capsdemo",
			StockInitDir:        "/rom/etc/init.d",
			StagingReserveBytes: 26 << 20,
			DataReserveBytes:    8 << 20,
			ExtractionRatio:     2,
			BundleMaxFileBytes:  64 << 20,
			BundleMaxTotalBytes: 128 << 20,
			BundleMaxEntries:    8192,
			DataPartitionMiB:    78.5,
			DaemonBinaryMiB:     40,
		},
		Architecture: Architecture{
			Target:      "aarch64",
			Accepted:    []string{"aarch64", "arm64"},
			ABIContains: "linux",
			MaxGLIBC:    "2.33",
		},
		Memory: Memory{PhysicalMiB: 240, HeapLimitMB: 80, GCPercent: 50},
		Brightness: Brightness{
			Scale:         19.9375,
			Lambda:        0.05,
			Bias:          0.75,
			Floor:         5,
			Ceiling:       95,
			Deadband:      0.05,
			MinLux:        5,
			MaxLux:        32768,
			AutoFloor:     0.05,
			PollInterval:  time.Second,
			Tick:          100 * time.Millisecond,
			AnimationStep: 0.06,
		},
		VendorProcesses: []string{"sysmon", "voice-agent"},
	}
	if !reflect.DeepEqual(RK3308Rev4Stock, want) {
		t.Fatalf("RK3308Rev4Stock drifted from the documented literals:\n got %#v\nwant %#v", RK3308Rev4Stock, want)
	}
}

// TestBoardRevisionsAreSupportedProducts pins the product name each supported
// configuration reports. The Web UI headline pairs it with the SoC and
// software type; a new name must correspond to a new supported board, not a
// guessed one.
func TestBoardRevisionsAreSupportedProducts(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"rockchip rev 4 stock", RK3308Rev4Stock.Model.BoardRevision, "Capsula-mini-4"},
		{"amlogic A113X stock", AmlogicA113XStock.Model.BoardRevision, "Capsula-mini-6"},
		{"amlogic A113X alpine", AmlogicA113XAlpine.Model.BoardRevision, "Capsula-mini-6"},
		{"simulator", Simulator.Model.BoardRevision, "Simulator"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Fatalf("%s board revision = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestStockRingAssetsAreProfileSpecific keeps Mini's 12-entry assets and
// Fat's 13-entry assets on their own profiles. Fat keeps its timed listening
// asset and must not gain Mini's level-indexed intro or volume layout.
func TestStockRingAssetsAreProfileSpecific(t *testing.T) {
	mini := RK3308Rev4Stock.LED
	if mini.StockAssistantListening == "" || mini.StockAssistantListeningStart == "" ||
		mini.StockAssistantReady == "" || mini.StockAssistantThinking == "" ||
		mini.StockAssistantSpeaking == "" || mini.StockAssistantError == "" {
		t.Fatalf("Mini assistant ring paths = %+v", mini)
	}
	if mini.StockVolumeAnimation == "" || mini.StockVolumeMuteAnimation == "" {
		t.Fatalf("Mini volume ring paths = %+v", mini)
	}
	if mini.StockVolumeFrameEntries != 12 {
		t.Fatalf("Mini volume frame entries = %d, want 12", mini.StockVolumeFrameEntries)
	}
	if mini.StockAssistantFrameEntries != 12 {
		t.Fatalf("Mini assistant frame entries = %d, want 12", mini.StockAssistantFrameEntries)
	}
	if mini.RingPixelZeroOffsetDegrees != 0 {
		t.Fatalf("Mini ring pixel-zero offset = %v, want 0 (12:00)", mini.RingPixelZeroOffsetDegrees)
	}
	fat := RK3308FatStock.LED
	if fat.StockVolumeAnimation == "" || fat.StockVolumeMuteAnimation == "" || fat.StockVolumeFrameEntries != 13 {
		t.Fatalf("Fat volume ring = %+v", fat)
	}
	if fat.StockAssistantFrameEntries != 13 {
		t.Fatalf("Fat assistant frame entries = %d, want 13", fat.StockAssistantFrameEntries)
	}
	if fat.RingPixelZeroOffsetDegrees != 15 {
		t.Fatalf("Fat ring pixel-zero offset = %v, want 15 (12:30)", fat.RingPixelZeroOffsetDegrees)
	}
	if fat.StockAssistantListeningStart != "" {
		t.Fatalf("Fat gained a listening intro %q", fat.StockAssistantListeningStart)
	}
	wantFat := map[string]string{
		"listening": "/usr/share/voice-agent/led/listening.json",
		"ready":     "/usr/share/voice-agent/led/ready.json",
		"thinking":  "/usr/share/voice-agent/led/thinking_loop.json",
		"speaking":  "/usr/share/voice-agent/led/speaking.json",
		"error":     "/usr/share/voice-agent/led/speaking_error.json",
	}
	gotFat := map[string]string{
		"listening": fat.StockAssistantListening,
		"ready":     fat.StockAssistantReady,
		"thinking":  fat.StockAssistantThinking,
		"speaking":  fat.StockAssistantSpeaking,
		"error":     fat.StockAssistantError,
	}
	if !reflect.DeepEqual(gotFat, wantFat) {
		t.Fatalf("Fat assistant ring paths = %#v, want %#v", gotFat, wantFat)
	}
}

// TestSimulatorHasNoHardwarePaths guards the boundary: the simulator profile
// must not name device nodes, stock firmware files or a watchdog.
func TestSimulatorHasNoHardwarePaths(t *testing.T) {
	if Simulator.LED.TopLEDsPath != "" || Simulator.LED.MultiCtrlPath != "" ||
		Simulator.LED.SysfsClassDir != "" || Simulator.LED.DefaultPath != "" {
		t.Fatalf("simulator LED paths = %+v", Simulator.LED)
	}
	if Simulator.Input.EventDir != "" || Simulator.Input.KeymapCompatible != "" {
		t.Fatalf("simulator input paths = %+v", Simulator.Input)
	}
	if Simulator.Watchdog.Path != "" || Simulator.Watchdog.StatusID != "" || Simulator.Watchdog.DefaultTimeout != 0 {
		t.Fatalf("simulator watchdog = %+v", Simulator.Watchdog)
	}
	if Simulator.Wifi.StockConfigPaths != nil || Simulator.Wifi.StockCtrlDirs != nil || Simulator.Wifi.RestoreConfigPath != "" {
		t.Fatalf("simulator wifi paths = %+v", Simulator.Wifi)
	}
	if Simulator.Serial.Path != "" {
		t.Fatalf("simulator serial path = %q", Simulator.Serial.Path)
	}
	if len(Simulator.VendorProcesses) != 0 {
		t.Fatalf("simulator vendor processes = %v", Simulator.VendorProcesses)
	}
}
