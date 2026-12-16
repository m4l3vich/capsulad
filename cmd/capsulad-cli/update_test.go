package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"capsulad/internal/firstparty"
	"capsulad/internal/updater"
)

type updateTransport func(*http.Request) (*http.Response, error)

func (f updateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedUpdateWorker(t *testing.T) {
	for _, tc := range []struct {
		name, requested, payload, initialPlatform, finalPlatform, finalVersion string
		identityErr, deployErr                                                 bool
		wantCalls                                                              int
		wantState                                                              string
	}{
		{"verified", "1.2.0", "bundle", "mini-rockchip-stock", "mini-rockchip-stock", "1.2.0", false, false, 1, "succeeded"},
		{"stale version", "1.1.0", "bundle", "mini-rockchip-stock", "mini-rockchip-stock", "1.2.0", false, false, 0, "failed"},
		{"changed bytes", "1.2.0", "tamper", "mini-rockchip-stock", "mini-rockchip-stock", "1.2.0", false, false, 0, "failed"},
		{"unmanaged identity", "1.2.0", "bundle", "", "mini-rockchip-stock", "1.2.0", true, false, 0, "failed"},
		{"wrong board", "1.2.0", "bundle", "fat-rockchip-stock", "mini-rockchip-stock", "1.2.0", false, false, 0, "failed"},
		{"deploy failure", "1.2.0", "bundle", "mini-rockchip-stock", "mini-rockchip-stock", "1.2.0", false, true, 1, "failed"},
		{"health version mismatch", "1.2.0", "bundle", "mini-rockchip-stock", "mini-rockchip-stock", "1.0.0", false, false, 1, "failed"},
		{"health board mismatch", "1.2.0", "bundle", "mini-rockchip-stock", "fat-rockchip-stock", "1.2.0", false, false, 1, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stage := t.TempDir()
			sum := sha256.Sum256([]byte("bundle"))
			manifest := fmt.Sprintf(`{"schema":1,"version":"1.2.0","firmwares":{"mini-rockchip-stock":{"label":"Mini","bundle":{"path":"bundle.tar.gz","size":6,"sha256":"%x"},"apps":[]}}}`, sum)
			client := firstparty.NewClientWithTransport(updateTransport(func(r *http.Request) (*http.Response, error) {
				body := tc.payload
				if strings.HasSuffix(r.URL.Path, "/release.json") {
					body = manifest
				}
				return &http.Response{StatusCode: 200, Status: "200 OK", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
			}))
			calls, identities := 0, 0
			deps := updateWorkerDeps{client: client,
				identity: func(context.Context) (string, string, error) {
					identities++
					if tc.identityErr {
						return "", "", errors.New("unmanaged")
					}
					if identities == 1 {
						return tc.initialPlatform, "1.0.0", nil
					}
					return tc.finalPlatform, tc.finalVersion, nil
				},
				space: func(string, int64) error { return nil },
				deploy: func(path, platform, fromVersion, toVersion string) error {
					calls++
					b, err := os.ReadFile(path)
					if err != nil || string(b) != "bundle" || platform != "mini-rockchip-stock" {
						t.Fatalf("deploy got %q %q: %v", b, platform, err)
					}
					if fromVersion != "1.0.0" || toVersion != tc.requested {
						t.Fatalf("deploy migration versions = %q -> %q", fromVersion, toVersion)
					}
					if tc.deployErr {
						return errors.New("health failed and rollback attempted")
					}
					return nil
				},
			}
			err := executeUpdate(context.Background(), dir, stage, tc.requested, deps)
			if (err == nil) != (tc.wantState == "succeeded") {
				t.Fatalf("result: %v", err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("deploy calls %d, want %d", calls, tc.wantCalls)
			}
			status, err := updater.ReadStatus(dir)
			if err != nil || status.State != tc.wantState {
				t.Fatalf("status %+v: %v", status, err)
			}
			if tc.name == "changed bytes" {
				if _, err := os.Stat(filepath.Join(stage, "bundle.tar.gz")); !os.IsNotExist(err) {
					t.Fatalf("unverified archive retained: %v", err)
				}
			}
		})
	}
}

func TestUpdateVersionGateRollsBackBeforeAcceptance(t *testing.T) {
	sameFilesystemHook(t, false)
	dataDir, bundle, initDir := t.TempDir(), t.TempDir(), t.TempDir()
	old := "#!/bin/sh\n# original daemon\n"
	writeTestFile(t, dataDir, daemonBinaryName, old, 0755)
	writeTestFile(t, bundle, daemonBinaryName, deployFakeScript, 0755)
	writeTestFile(t, dataDir, "lib/runtime.dat", "old runtime", 0644)
	runtimePath := filepath.Join(dataDir, "lib", "runtime.dat")
	if err := os.Chmod(runtimePath, 0664); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("runtime.dat", filepath.Join(dataDir, "lib", "alias")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, bundle, "lib/runtime.dat", "new runtime", 0644)
	writeTestFile(t, bundle, "lib/alias", "new alias", 0644)
	writeTestFile(t, bundle, "lib/new.dat", "new file", 0644)
	calls := filepath.Join(initDir, "calls")
	writeTestFile(t, initDir, bootHookName, "#!/bin/sh\necho \"$1\" >> "+calls+"\nexit 0\n", 0755)
	_, err := captureStdout(t, func() error {
		return runDeployWithCheck([]string{bundle, "-init-script", filepath.Join(initDir, bootHookName)}, dataDir, "", nil, func() error { return errors.New("release version mismatch") })
	})
	if err == nil || !strings.Contains(err.Error(), "release version mismatch") {
		t.Fatalf("deployment result: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dataDir, daemonBinaryName))
	if err != nil || string(b) != old {
		t.Fatalf("previous daemon not restored: %q %v", b, err)
	}
	b, err = os.ReadFile(runtimePath)
	if err != nil || string(b) != "old runtime" {
		t.Fatalf("old runtime not restored: %q %v", b, err)
	}
	if info, err := os.Stat(runtimePath); err != nil || info.Mode().Perm() != 0664 {
		t.Fatalf("runtime permissions not restored: %v %v", info, err)
	}
	link, err := os.Readlink(filepath.Join(dataDir, "lib", "alias"))
	if err != nil || link != "runtime.dat" {
		t.Fatalf("runtime link not restored: %q %v", link, err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "lib", "new.dat")); !os.IsNotExist(err) {
		t.Fatalf("new runtime file retained: %v", err)
	}
	b, err = os.ReadFile(calls)
	if err != nil || string(b) != "stop\nrestart\nstop\nrestart\n" {
		t.Fatalf("boot calls: %q %v", b, err)
	}
}

func TestStagedReleaseVersion(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "daemon", "#!/bin/sh\necho 'capsulad 1.2.0 (sdk 1.0.0)'\n", 0755)
	path := filepath.Join(dir, "daemon")
	if err := checkStagedRelease(path, "1.2.0"); err != nil {
		t.Fatal(err)
	}
	if err := checkStagedRelease(path, "1.3.0"); err == nil {
		t.Fatal("accepted mismatched staged version")
	}
}
