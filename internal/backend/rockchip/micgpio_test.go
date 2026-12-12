package rockchip

import (
	"os"
	"path/filepath"
	"testing"

	"capsulad/internal/backend/profile"
)

func TestProbeMicEnableGPIO(t *testing.T) {
	for _, tc := range []struct {
		name     string
		script   string
		cfg      func(root string) Config
		wantGPIO int
		probe    bool
	}{
		{
			name:     "probed from init script",
			script:   "#!/bin/sh\nMIC_EN_GPIO=42 # GPIO1_D2\n",
			cfg:      func(root string) Config { return Config{RootPrefix: root} },
			wantGPIO: 42,
			probe:    true,
		},
		{
			name:     "explicit config wins",
			script:   "MIC_EN_GPIO=42\n",
			cfg:      func(root string) Config { return Config{RootPrefix: root, MicEnableGPIO: 7} },
			wantGPIO: 7,
		},
		{
			name:   "Fat ignores legacy script",
			script: "MIC_EN_GPIO=42\n",
			cfg: func(root string) Config {
				cfg := ConfigFor(profile.RK3308FatStock)
				cfg.RootPrefix = root
				return cfg
			},
			wantGPIO: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "etc/init.d/S50mic-enable"), tc.script)
			if tc.probe {
				gpio, ok := probeMicEnableGPIO(root)
				if !ok || gpio != tc.wantGPIO {
					t.Fatalf("gpio = %d,%v", gpio, ok)
				}
			}
			b, err := New(tc.cfg(root))
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if b.cfg.MicEnableGPIO != tc.wantGPIO {
				t.Fatalf("backend GPIO = %d, want %d", b.cfg.MicEnableGPIO, tc.wantGPIO)
			}
		})
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
