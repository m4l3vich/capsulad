package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupCueRearmRestoresAbsence(t *testing.T) {
	dataDir := t.TempDir()
	marker := filepath.Join(dataDir, "startup-sound.played")
	d := &deployment{dataDir: dataDir, rearmStartupCue: true}
	if err := d.rearmStartupCueMarker(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("new cue\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.restoreStartupCue(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a marker that was absent before deployment survived rollback: %v", err)
	}
}

func TestDeploySpaceRejectionKeepsTheStartupMarker(t *testing.T) {
	sameFilesystemHook(t, false)
	oldFree := freeSpace
	freeSpace = func(string) (uint64, bool, error) { return 2 << 20, true, nil }
	t.Cleanup(func() { freeSpace = oldFree })

	dataDir := t.TempDir()
	marker := filepath.Join(dataDir, "startup-sound.played")
	if err := os.WriteFile(marker, []byte("existing cue marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, dataDir, daemonBinaryName, "#!/bin/sh\n# old daemon\n", 0o755)
	bundle := t.TempDir()
	writeTestFile(t, bundle, daemonBinaryName, deployFakeScript, 0o755)
	calls := filepath.Join(t.TempDir(), "calls")
	initScript := filepath.Join(t.TempDir(), bootHookName)
	writeTestFile(t, filepath.Dir(initScript), bootHookName,
		"#!/bin/sh\necho \"$1\" >> "+calls+"\nexit 0\n", 0o755)
	stockBundleFixture(t, bundle, dataDir, initScript)

	_, err := captureStdout(t, func() error {
		return runDeploy([]string{bundle, "-init-script", initScript, "-rearm-startup-cue"}, dataDir, "")
	})
	if err == nil || !strings.Contains(err.Error(), "free space") {
		t.Fatalf("deploy error = %v, want a data-space rejection", err)
	}
	body, readErr := os.ReadFile(marker)
	if readErr != nil || string(body) != "existing cue marker\n" {
		t.Fatalf("the prelaunch space gate changed the marker: %q, %v", body, readErr)
	}
	if _, err := os.Stat(calls); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the daemon was stopped before the space check: %v", err)
	}
}

func TestDeployRollbackRestoresTheStartupMarker(t *testing.T) {
	sameFilesystemHook(t, false)
	dataDir := t.TempDir()
	marker := filepath.Join(dataDir, "startup-sound.played")
	if err := os.WriteFile(marker, []byte("existing cue marker\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, dataDir, daemonBinaryName, deployFakeScript, 0o755)
	bundle := t.TempDir()
	writeTestFile(t, bundle, daemonBinaryName, deployFakeScript, 0o755)
	// The new hook fails only its restart, after activation and the marker
	// rearm. Verify the marker was cleared before restart, write a new cue
	// marker as a partially started daemon might, and fail so rollback restores
	// the original marker content and mode.
	writeTestFile(t, bundle, "boot/S99capsulad.sh",
		"#!/bin/sh\nif [ \"$1\" = restart ]; then\n  [ ! -e \"$CAPSULAD_DATA_DIR/startup-sound.played\" ] || exit 2\n  printf 'new cue\\n' > \"$CAPSULAD_DATA_DIR/startup-sound.played\"\n  exit 1\nfi\nexit 0\n", 0o755)
	writeTestFile(t, bundle, "boot/S99sysmon.sh", "#!/bin/sh\nexit 0\n", 0o755)
	initScript := filepath.Join(t.TempDir(), bootHookName)
	writeTestFile(t, filepath.Dir(initScript), bootHookName, "#!/bin/sh\nexit 0\n", 0o755)
	stockBundleFixture(t, bundle, dataDir, initScript)

	_, err := captureStdout(t, func() error {
		return runDeploy([]string{bundle, "-init-script", initScript, "-rearm-startup-cue", "-timeout", "500ms"}, dataDir, "")
	})
	if err == nil {
		t.Fatal("the restart failure must fail the deployment")
	}
	body, readErr := os.ReadFile(marker)
	if readErr != nil || string(body) != "existing cue marker\n" {
		t.Fatalf("rollback did not restore the startup marker: %q, %v", body, readErr)
	}
	if info, statErr := os.Stat(marker); statErr != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("rollback marker mode = %v, %v", info.Mode().Perm(), statErr)
	}
}
