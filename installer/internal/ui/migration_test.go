package ui

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"capsulad/installer/internal/device"
	"capsulad/installer/internal/install"
	"capsulad/installer/internal/release"
)

// stubDevice is a minimal in-process Device for the UI deployment path.
type stubDevice struct {
	mu        sync.Mutex
	calls     []device.Command
	certPEM   []byte
	healthHit *atomic.Bool
}

func (s *stubDevice) Addr() string                               { return "capsula-test" }
func (s *stubDevice) Kind() string                               { return "ssh" }
func (s *stubDevice) Close() error                               { return nil }
func (s *stubDevice) Connect(context.Context) error              { return nil }
func (s *stubDevice) Push(context.Context, string, string) error { return nil }

func (s *stubDevice) Run(ctx context.Context, cmd device.Command) (device.Result, error) {
	s.mu.Lock()
	s.calls = append(s.calls, cmd)
	s.mu.Unlock()
	if len(cmd.Args) >= 2 && cmd.Args[0] == "cat" && strings.HasSuffix(cmd.Args[1], "security/server.crt") {
		return device.Result{Stdout: s.certPEM}, nil
	}
	if len(cmd.Args) > 0 && strings.HasSuffix(cmd.Args[0], "capsulad-cli") {
		joined := strings.Join(cmd.Args, " ")
		if strings.Contains(joined, "-h") {
			return device.Result{Stdout: []byte("  -password-stdin\n    read the password from stdin\n")}, nil
		}
		if strings.Contains(joined, "migrate-password") || strings.Contains(joined, "set-password") {
			if s.healthHit != nil && !s.healthHit.Load() {
				return device.Result{ExitCode: 1, Stderr: []byte("credential write before health")}, nil
			}
		}
		return device.Result{}, nil
	}
	return device.Result{}, nil
}

func (s *stubDevice) wroteCredential() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "-password-stdin") &&
			(strings.Contains(joined, "migrate-password") || strings.Contains(joined, "set-password")) {
			return true
		}
	}
	return false
}

type refusingProvider struct {
	bundles int
}

func (p *refusingProvider) Version() string { return "1.1.0" }
func (p *refusingProvider) Bundle(context.Context, string) (release.Artifact, error) {
	p.bundles++
	return release.Artifact{}, errors.New("test: deployment bundle unavailable")
}
func (p *refusingProvider) App(context.Context, string, string) (release.Artifact, error) {
	return release.Artifact{}, errors.New("test: app unavailable")
}
func (p *refusingProvider) Apps(string) ([]release.AppRef, error) { return nil, nil }

func TestHealthyInstalledTargetWithoutAcceptedDeployRedeploys(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	dev := &stubDevice{certPEM: certPEM}
	provider := &refusingProvider{}
	inst := &install.Installer{
		Dev:           dev,
		Provider:      provider,
		Platform:      device.PlatformRockchipStock,
		DataDir:       "/data/capsulad",
		CLI:           "/tmp/capsulad-installer/capsulad-cli",
		HealthBaseURL: srv.URL,
		HealthTimeout: time.Second,
	}
	m := newModel(Options{})
	m.ctx = context.Background()
	m.inst = inst
	// A fresh session only sees the installed version and legacy scheme. HTTPS
	// is already healthy, but that is not deployment acceptance.
	m.migration = install.CredentialMigration{Needed: true, Configured: true}
	m.authState = install.AuthState{Configured: true, Known: true}
	m.passMode = passCustom
	m.customPass.SetValue("replacement-Password-1234")
	m.passwordReady = true

	msg := m.deployCmd()().(opDoneMsg)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "deployment bundle unavailable") {
		t.Fatalf("message = %+v; want the ordinary deployment to be attempted", msg)
	}
	if provider.bundles != 1 {
		t.Fatalf("deploy attempts = %d; want the full supported deployment", provider.bundles)
	}
	if msg.deployed || msg.migrated {
		t.Fatalf("an unaccepted deployment must not be reported as recovered: %+v", msg)
	}
	if dev.wroteCredential() {
		t.Fatal("no credential may be written without session-observed deployment acceptance")
	}
}
