package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStockVendorBackupFailureDoesNotRetireOrPublishPartial(t *testing.T) {
	for _, platform := range []string{"fat-rockchip-stock", "mini-rockchip-stock"} {
		t.Run(platform, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("..", "..", "deploy", platform, "S99capsulad.sh"))
			if err != nil {
				t.Fatal(err)
			}
			start := strings.Index(string(body), "preserve_vendor() {")
			end := strings.Index(string(body), "restore_vendor() {")
			if start < 0 || end <= start {
				t.Fatal("vendor preservation functions not found")
			}
			root := t.TempDir()
			initDir, backup, bin := filepath.Join(root, "init"), filepath.Join(root, "backup"), filepath.Join(root, "bin")
			writeTestFile(t, initDir, "S97voice-agent.sh", "original\n", 0755)
			writeTestFile(t, bin, "cp", "#!/bin/sh\nprintf partial > \"$3\"\nexit 1\n", 0755)
			script := "VENDOR_STOCK=\"$BACKUP/stock\"\nVENDOR_BACKUP=\"$BACKUP\"\nVENDOR_SCRIPTS=S97voice-agent.sh\nlog() { :; }\n" + string(body[start:end]) + "\nretire_vendor\n"
			for range 2 {
				cmd := exec.Command("sh", "-c", script)
				cmd.Env = append(os.Environ(), "INITDIR="+initDir, "BACKUP="+backup, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				if err := cmd.Run(); err == nil {
					t.Fatal("failed backup unexpectedly allowed retirement")
				}
				original, err := os.ReadFile(filepath.Join(initDir, "S97voice-agent.sh"))
				if err != nil || string(original) != "original\n" {
					t.Fatalf("vendor hook = %q, %v", original, err)
				}
				entries, err := os.ReadDir(filepath.Join(backup, "stock"))
				if err != nil || len(entries) != 0 {
					t.Fatalf("partial backup published: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestFatRestoreVendorUsesStockImageOnlyWhenNeeded(t *testing.T) {
	body, err := os.ReadFile("../../deploy/fat-rockchip-stock/S99capsulad.sh")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(body), "restore_vendor() {")
	end := strings.Index(string(body), "# vendor_start restores")
	if start < 0 || end <= start {
		t.Fatal("vendor restore function not found")
	}
	for _, tc := range []struct {
		name, saved, live, want string
	}{
		{"lower image", "", "", "lower\n"},
		{"live hook", "", "live\n", "live\n"},
		{"saved original", "saved\n", "live\n", "saved\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			initDir, backup, lower := filepath.Join(root, "init"), filepath.Join(root, "backup"), filepath.Join(root, "lower")
			if err := os.MkdirAll(initDir, 0755); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, lower, "S97voice-agent.sh", "lower\n", 0755)
			if tc.live != "" {
				writeTestFile(t, initDir, "S97voice-agent.sh", tc.live, 0755)
			}
			if tc.saved != "" {
				writeTestFile(t, backup, "stock/S97voice-agent.sh", tc.saved, 0755)
			}
			script := "VENDOR_STOCK=\"$BACKUP/stock\"\nVENDOR_BACKUP=\"$BACKUP\"\nVENDOR_SCRIPTS=S97voice-agent.sh\nlog() { :; }\n" + string(body[start:end]) + "\nrestore_vendor\n"
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "INITDIR="+initDir, "BACKUP="+backup, "LOWER_INITDIR="+lower)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("restore: %v: %s", err, out)
			}
			got, err := os.ReadFile(filepath.Join(initDir, "S97voice-agent.sh"))
			if err != nil || string(got) != tc.want {
				t.Fatalf("restored hook = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestStockDispatcherSourcedAndExecuted(t *testing.T) {
	body, err := os.ReadFile("../../deploy/S99sysmon.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	service := filepath.Join(dir, "S99capsulad.sh")
	vendor := filepath.Join(dir, "vendor.sh")
	events := filepath.Join(dir, "events")
	writeTestFile(t, dir, "S99capsulad.sh", "#!/bin/sh\necho \"$1\" >> \""+events+"\"\n", 0755)
	dispatcher := strings.NewReplacer("/etc/init.d/S99capsulad.sh", service, "/data/capsulad/vendor-init/S99sysmon.sh", vendor).Replace(string(body))
	writeTestFile(t, dir, "dispatcher", dispatcher, 0755)
	hook := filepath.Join(dir, "dispatcher")
	for _, cmd := range []*exec.Cmd{
		exec.Command(hook, "start"),
		exec.Command("sh", "-c", "set -- start; . \"$HOOK\""),
	} {
		cmd.Env = append(os.Environ(), "HOOK="+hook)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dispatcher: %v: %s", err, out)
		}
	}
	got, err := os.ReadFile(events)
	if err != nil || string(got) != "start\nstart\n" {
		t.Fatalf("dispatches = %q, %v", got, err)
	}
}

// Exercise the actual hook with only utilities observed on the stock board.
// In particular, sed is not present on Capsule-14.
func TestFatBootHookPreflightOnStockPath(t *testing.T) {
	body, err := os.ReadFile("../../deploy/fat-rockchip-stock/S99capsulad.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, compatible, osRelease string
		ok                          bool
	}{
		{"stock", "rockchip,rk3308-evb-dmic-pdm-v13\x00rockchip,rk3308\x00", "ID=buildroot\n", true},
		{"quoted stock", "rockchip,rk3308-evb-dmic-pdm-v13\x00", "ID=\"buildroot\"\n", true},
		{"wrong board", "rockchip,rk3308\x00", "ID=buildroot\n", false},
		{"wrong OS", "rockchip,rk3308-evb-dmic-pdm-v13\x00", "ID=other\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			data := filepath.Join(root, "data")
			initDir := filepath.Join(root, "init")
			bin := filepath.Join(root, "bin")
			profileDir := filepath.Join(root, "profile.d")
			usrBin := filepath.Join(root, "usr-bin")
			for _, dir := range []string{data, initDir, bin, profileDir, usrBin} {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"tr", "mkdir", "date", "cat", "chmod", "ln"} {
				path, err := exec.LookPath(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(bin, name)); err != nil {
					t.Fatal(err)
				}
			}
			compatible := filepath.Join(root, "compatible")
			osRelease := filepath.Join(root, "os-release")
			if err := os.WriteFile(compatible, []byte(tc.compatible), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(osRelease, []byte(tc.osRelease), 0644); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, data, "capsulad", "#!/bin/sh\nexit 0\n", 0755)
			writeTestFile(t, data, "capsulad-cli", "#!/bin/sh\nexit 0\n", 0755)
			// A large existing log proves the guard precedes even log truncation.
			log := strings.Repeat("x", 65537)
			writeTestFile(t, data, "boot.log", log, 0644)
			script := strings.NewReplacer("DIR=/data/capsulad", "DIR="+data, "INITDIR=/etc/init.d", "INITDIR="+initDir, "/etc/profile.d", profileDir, "/usr/bin", usrBin, "/proc/device-tree/compatible", compatible, "/etc/os-release", osRelease).Replace(string(body))
			writeTestFile(t, root, "hook", script, 0755)
			// Include wc for the log size check, but not sed or awk.
			wc, err := exec.LookPath("wc")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(wc, filepath.Join(bin, "wc")); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(filepath.Join(root, "hook"), "start")
			cmd.Env = []string{"PATH=" + bin}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok {
				t.Fatalf("start error=%v output=%s", err, out)
			}
			if !tc.ok {
				got, err := os.ReadFile(filepath.Join(data, "boot.log"))
				if err != nil || string(got) != log {
					t.Fatalf("guard mutated log: %v", err)
				}
				if len(out) == 0 {
					t.Fatal("guard did not explain refusal")
				}
				for _, path := range []string{filepath.Join(usrBin, "capsulad-cli"), filepath.Join(profileDir, "capsulad.sh")} {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("refused preflight wrote %s", path)
					}
				}
				return
			}
			link := filepath.Join(usrBin, "capsulad-cli")
			if target, err := os.Readlink(link); err != nil || target != filepath.Join(data, "capsulad-cli") {
				t.Fatalf("capsulad-cli link = %q, %v", target, err)
			}
			profile, err := os.ReadFile(filepath.Join(profileDir, "capsulad.sh"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`export CAPSULAD_DATA_DIR="` + data + `"`, `export PATH="` + data + `:$PATH"`} {
				if !strings.Contains(string(profile), want) {
					t.Fatalf("profile missing %q: %s", want, profile)
				}
			}
		})
	}
}

func TestFatFreshHealthFailureHandsBackVendorBeforeRollback(t *testing.T) {
	sameFilesystemHook(t, false)
	oldOS := runtimeGOOS
	runtimeGOOS = "darwin"
	t.Cleanup(func() { runtimeGOOS = oldOS; _, _ = selectDeployProfile("mini-rockchip-stock") })
	root, data, bundle := t.TempDir(), t.TempDir(), t.TempDir()
	initDir, bin := filepath.Join(root, "init"), filepath.Join(root, "bin")
	profileDir, usrBin := filepath.Join(root, "profile.d"), filepath.Join(root, "usr-bin")
	for _, dir := range []string{initDir, bin, profileDir, usrBin} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, bin, "pgrep", "#!/bin/sh\nexit 1\n", 0755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	compatible, osRelease := filepath.Join(root, "compatible"), filepath.Join(root, "os-release")
	if err := os.WriteFile(compatible, []byte("rockchip,rk3308-evb-dmic-pdm-v13\x00"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(osRelease, []byte("ID=buildroot\n"), 0644); err != nil {
		t.Fatal(err)
	}
	original := "#!/bin/sh\nexit 0\n"
	writeTestFile(t, initDir, "S99btctl.sh", original, 0755)
	events := filepath.Join(root, "vendor-started")
	voice := "#!/bin/sh\necho voice >> " + events + "\n"
	supervisor := "#!/bin/sh\necho supervisor >> " + events + "\n"
	writeTestFile(t, initDir, "S97voice-agent.sh", voice, 0755)
	writeTestFile(t, initDir, "S99sysmon.sh", supervisor, 0755)
	body, err := os.ReadFile("../../deploy/fat-rockchip-stock/S99capsulad.sh")
	if err != nil {
		t.Fatal(err)
	}
	hook := strings.NewReplacer("DIR=/data/capsulad", "DIR="+data, "INITDIR=/etc/init.d", "INITDIR="+initDir, "/etc/profile.d", profileDir, "/usr/bin", usrBin, "/proc/device-tree/compatible", compatible, "/etc/os-release", osRelease).Replace(string(body))
	writeTestFile(t, bundle, "boot/S99capsulad.sh", hook, 0755)
	writeTestFile(t, bundle, "boot/S99sysmon.sh", "#!/bin/sh\nexit 0\n", 0755)
	count := filepath.Join(root, "health-count")
	daemon := "#!/bin/sh\ncase \"$1\" in\n-version) echo 'capsulad test'; exit 0;;\n-health) if [ ! -f " + count + " ]; then echo 1 > " + count + "; exit 1; fi; if [ \"$(cat " + count + ")\" = 1 ]; then echo 2 > " + count + "; exit 0; fi; exit 1;;\nesac\nexit 0\n"
	writeTestFile(t, bundle, "capsulad", daemon, 0755)
	_, err = captureStdout(t, func() error {
		return runDeploy([]string{bundle, "-platform", "fat-rockchip-stock", "-init-script", filepath.Join(initDir, "S99capsulad.sh"), "-timeout", "100ms"}, data, "")
	})
	if err == nil || !strings.Contains(err.Error(), "did not become healthy") {
		t.Fatalf("deploy error: %v", err)
	}
	for path, want := range map[string]string{
		filepath.Join(initDir, "S99btctl.sh"):       original,
		filepath.Join(initDir, "S99sysmon.sh"):      supervisor,
		filepath.Join(initDir, "S97voice-agent.sh"): voice,
		events: "voice\nsupervisor\n",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", path, got, err)
		}
	}
	for _, path := range []string{filepath.Join(data, "boot", "disabled"), filepath.Join(initDir, "S99capsulad.sh")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected disabled state %s: %v", path, err)
		}
	}
}
