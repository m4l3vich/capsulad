package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/provenance"
	"capsulad/internal/provenance/provenancetest"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func sigstoreTestBundle(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "provenance", "fixtures", "apps-bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func nativeCLIPackage(t *testing.T, id string) string {
	t.Helper()
	original := writeCLITestPackage(t, id)
	pkg, err := artifact.Open(original)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Close()
	if err := os.WriteFile(filepath.Join(pkg.Dir, "app"), append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 64)...), 0755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "native.tar.gz")
	if err := artifact.Write(pkg.Dir, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestUnattestedConsent(t *testing.T) {
	terminal := true
	for _, tc := range []struct {
		answer string
		want   bool
	}{{"y\n", true}, {"YES\n", true}, {"n\n", false}, {"\n", false}, {"", false}, {"yup\n", false}} {
		var output bytes.Buffer
		opt := installOptions{stdin: strings.NewReader(tc.answer), stderr: &output, terminal: &terminal}
		got, err := opt.confirmUnattestedInstall("Bad\x1b[31m\nName", strings.Repeat("a", 64))
		if err != nil || got != tc.want {
			t.Fatalf("answer %q: %v, %v", tc.answer, got, err)
		}
		if !strings.Contains(output.String(), unattestedWarning+"\n\nAre you sure you want to install ") || !strings.Contains(output.String(), "? [y/N] ") || strings.Contains(output.String(), "\x1b") {
			t.Fatalf("unsafe prompt: %q", output.String())
		}
	}
	nonterminal := false
	_, err := (installOptions{terminal: &nonterminal}).confirmUnattestedInstall("test", "")
	if err == nil || !strings.Contains(err.Error(), "-allow-unattested") {
		t.Fatalf("noninteractive refusal: %v", err)
	}
	ok, err := (installOptions{terminal: &nonterminal, allowUnattested: true}).confirmUnattestedInstall("test", "")
	if err != nil || !ok {
		t.Fatalf("explicit opt-in: %v %v", ok, err)
	}
}

func TestOfflineConsentAndReceipt(t *testing.T) {
	archive := nativeCLIPackage(t, "test.cli.consent")
	data := t.TempDir()
	socket := shortSocketPath(t)
	terminal := true
	var output bytes.Buffer
	err := installAppPackage(archive, data, socket, "", installOptions{stdin: strings.NewReader("n\n"), stderr: &output, terminal: &terminal})
	if !errors.Is(err, errInstallCancelled) {
		t.Fatalf("decline: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "apps", "test.cli.consent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("decline installed package: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(data, "apps"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging remains: %v %v", entries, err)
	}
	if err := installAppPackage(archive, data, socket, "", installOptions{stdin: strings.NewReader("yes\n"), stderr: &output, terminal: &terminal}); err != nil {
		t.Fatal(err)
	}
	store, err := provenance.OpenReceiptStore(data)
	if err != nil {
		t.Fatal(err)
	}
	receipt, ok := store.Get("test.cli.consent")
	if !ok || receipt.Digest == "" || receipt.Status != provenance.InstallNotConfigured {
		t.Fatalf("receipt: %+v, %v", receipt, ok)
	}
	// The receipt survives reopening the store, which is what a restarted
	// daemon sees, and removal deletes it.
	reopened, err := provenance.OpenReceiptStore(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Get("test.cli.consent"); !ok {
		t.Fatal("receipt did not persist")
	}
	if err := removeOffline("test.cli.consent", data, socket); err != nil {
		t.Fatal(err)
	}
	after, err := provenance.OpenReceiptStore(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Get("test.cli.consent"); ok {
		t.Fatal("removal kept the receipt")
	}
}

type consentServer struct {
	frameworkv1.UnimplementedApplicationServiceServer
	mu        sync.Mutex
	attempts  int
	first     []byte
	confirmed string
}

func (s *consentServer) InstallApplication(stream grpc.ClientStreamingServer[frameworkv1.InstallApplicationRequest, frameworkv1.InstallApplicationResult]) error {
	open, err := stream.Recv()
	if err != nil {
		return err
	}
	var content []byte
	for {
		msg, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		content = append(content, msg.GetContent()...)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	sha := strings.Repeat("a", 64)
	if s.attempts == 1 {
		s.first = append([]byte(nil), content...)
		st, err := status.New(codes.FailedPrecondition, "confirmation required").WithDetails(&errdetails.ErrorInfo{Reason: nativeProvenanceConfirmationReason, Metadata: map[string]string{"app_name": "Test app", "artifact_sha256": sha}})
		if err != nil {
			return err
		}
		return st.Err()
	}
	s.confirmed = open.GetOpen().GetConfirmedUnattestedSha256()
	if s.confirmed != sha || !bytes.Equal(s.first, content) {
		return status.Error(codes.InvalidArgument, "package changed")
	}
	return stream.SendAndClose(&frameworkv1.InstallApplicationResult{Application: &frameworkv1.InstalledApplication{AppId: "test.cli.live", Version: "1.0.0"}})
}

func TestLiveConsentRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		answer   string
		terminal bool
		allow    bool
		wantErr  bool
		attempts int
	}{
		{name: "interactive yes", answer: "y\n", terminal: true, attempts: 2},
		{name: "interactive no", answer: "n\n", terminal: true, wantErr: true, attempts: 1},
		{name: "interactive eof", answer: "", terminal: true, wantErr: true, attempts: 1},
		{name: "noninteractive without opt-in", terminal: false, wantErr: true, attempts: 1},
		{name: "noninteractive explicit opt-in", terminal: false, allow: true, attempts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := shortSocketPath(t)
			lis, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer()
			fake := &consentServer{}
			frameworkv1.RegisterApplicationServiceServer(server, fake)
			go server.Serve(lis)
			defer server.Stop()
			var output bytes.Buffer
			err = installAppPackage(nativeCLIPackage(t, "test.cli.live"), t.TempDir(), socket, "", installOptions{stdin: strings.NewReader(tc.answer), stderr: &output, terminal: &tc.terminal, allowUnattested: tc.allow})
			if tc.wantErr {
				if err == nil {
					t.Fatal("install succeeded without consent")
				}
				if !tc.terminal && !tc.allow && !strings.Contains(err.Error(), "-allow-unattested") {
					t.Fatalf("noninteractive refusal lacks the hint: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if fake.attempts != tc.attempts {
				t.Fatalf("attempts: %d want %d", fake.attempts, tc.attempts)
			}
			if tc.attempts == 2 && fake.confirmed != strings.Repeat("a", 64) {
				t.Fatalf("confirmed digest: %q", fake.confirmed)
			}
		})
	}
}

func TestConfirmationRequiredRejectsOtherErrors(t *testing.T) {
	info := &errdetails.ErrorInfo{Reason: nativeProvenanceConfirmationReason, Metadata: map[string]string{"app_name": "x", "artifact_sha256": strings.Repeat("a", 64)}}
	if _, ok := confirmationRequired(status.Error(codes.Unavailable, "offline")); ok {
		t.Fatal("unavailable status asked for consent")
	}
	if _, ok := confirmationRequired(status.Error(codes.FailedPrecondition, "no details")); ok {
		t.Fatal("plain failed precondition asked for consent")
	}
	st, err := status.New(codes.FailedPrecondition, "x").WithDetails(&errdetails.ErrorInfo{Reason: "OTHER", Metadata: info.Metadata})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := confirmationRequired(st.Err()); ok {
		t.Fatal("unrelated reason asked for consent")
	}
	st, err = status.New(codes.FailedPrecondition, "x").WithDetails(info)
	if err != nil {
		t.Fatal(err)
	}
	challenge, ok := confirmationRequired(st.Err())
	if !ok || challenge.artifactSHA != strings.Repeat("a", 64) || challenge.appName != "x" {
		t.Fatalf("challenge: %+v, %v", challenge, ok)
	}
}

func TestDeclaredEvidenceConsent(t *testing.T) {
	validBundle := sigstoreTestBundle(t)
	for _, tc := range []struct {
		name       string
		bundleName string
		bundleBody string // empty means do not write bundle file
		wantPrompt bool
	}{
		{
			name:       "valid attached bundle skips prompt",
			bundleName: "attestation.json",
			bundleBody: validBundle,
		},
		{
			name:       "empty verificationMaterial prompts",
			bundleName: "attestation.json",
			bundleBody: `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":{},"messageSignature":{}}`,
			wantPrompt: true,
		},
		{
			name:       "null verificationMaterial prompts",
			bundleName: "attestation.json",
			bundleBody: `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":null,"dsseEnvelope":null}`,
			wantPrompt: true,
		},
		{
			name:       "missing declared bundle prompts",
			bundleName: "absent.json",
			wantPrompt: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "pkg")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			manifest := `id = "test.cli.evidence"
name = "Evidence App"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "arm64"
abi = "darwin"

[github_attestation]
subject = "app"
bundle = "` + tc.bundleName + `"
repository = "example/app"
`
			if err := os.WriteFile(filepath.Join(dir, "manifest.toml"), []byte(manifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "app"), append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 64)...), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.bundleBody != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.bundleName), []byte(tc.bundleBody), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			archive := filepath.Join(t.TempDir(), "evidence.tar.gz")
			if err := artifact.Write(dir, archive); err != nil {
				t.Fatal(err)
			}
			nonterminal := false
			var output bytes.Buffer
			err := installAppPackage(archive, t.TempDir(), shortSocketPath(t), "", installOptions{terminal: &nonterminal, stderr: &output})
			if tc.wantPrompt {
				if err == nil || !strings.Contains(err.Error(), "-allow-unattested") {
					t.Fatalf("missing or empty declaration must still ask: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("attached evidence still gated: %v", err)
			}
			if output.Len() != 0 {
				t.Fatalf("unexpected prompt: %q", output.String())
			}
		})
	}
}

func TestProvenanceTimeoutWithoutDigestAborts(t *testing.T) {
	valid := strings.Repeat("a", 64)
	for _, digest := range []string{"", "not-a-digest", strings.ToUpper(valid), strings.Repeat("a", 63)} {
		out, err := informationalCheckTimeout(provenance.InstallOutcome{Digest: digest}, context.DeadlineExceeded)
		if !errors.Is(err, context.DeadlineExceeded) || out.Status == provenance.InstallUnavailable {
			t.Fatalf("digest %q converted deadline: %+v %v", digest, out, err)
		}
	}
	out, err := informationalCheckTimeout(provenance.InstallOutcome{Digest: valid}, context.DeadlineExceeded)
	if err != nil || out.Status != provenance.InstallUnavailable || out.Digest != valid {
		t.Fatalf("canonical digest did not become informational: %+v %v", out, err)
	}
}

func TestOfflineVerifiedPackageInstallsWithoutPrompt(t *testing.T) {
	var seen string
	key, err := provenancetest.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Kind   string `json:"kind"`
			SHA256 string `json:"sha256"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		seen = req.SHA256
		if err := provenancetest.WriteSignedJSON(w, key, r.Header.Get(provenance.NonceHeader), http.StatusOK, map[string]any{
			"status": "verified", "sha256": req.SHA256,
			"repository": "m4l3vich/capsulad", "repository_id": "1454367395",
			"workflow":            ".github/workflows/release-apps.yml",
			"workflow_ref":        "refs/tags/apps-1",
			"commit_sha":          strings.Repeat("b", 40),
			"verified_at_unix_ms": 1, "trusted_root_current": true,
		}); err != nil {
			t.Errorf("write signed response: %v", err)
		}
	}))
	defer srv.Close()
	previous := provenanceClientForTest
	provenanceClientForTest = func() (*provenance.Client, error) {
		return provenance.NewClientWithResponseKeyForTest(srv.URL, &key.PublicKey)
	}
	defer func() { provenanceClientForTest = previous }()
	archive := nativeCLIPackage(t, "test.cli.verified")
	data := t.TempDir()
	nonterminal := false
	var output bytes.Buffer
	if err := installAppPackage(archive, data, shortSocketPath(t), "", installOptions{terminal: &nonterminal, stderr: &output}); err != nil {
		t.Fatalf("verified install: %v", err)
	}
	if output.Len() != 0 {
		t.Fatalf("verified package prompted: %q", output.String())
	}
	store, err := provenance.OpenReceiptStore(data)
	if err != nil {
		t.Fatal(err)
	}
	receipt, ok := store.Get("test.cli.verified")
	if !ok || receipt.Status != provenance.InstallVerified || receipt.Digest != seen || seen == "" {
		t.Fatalf("verified receipt: %+v, %v, seen=%q", receipt, ok, seen)
	}
}

func TestAppInstallFlagParsing(t *testing.T) {
	archive := nativeCLIPackage(t, "test.cli.flags")
	data := t.TempDir()
	socket := shortSocketPath(t)
	if err := runApp([]string{"install", archive, "-allow-unattested"}, data, socket, ""); err != nil {
		t.Fatalf("flagged install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "apps", "test.cli.flags", "manifest.toml")); err != nil {
		t.Fatalf("flagged install wrote nothing: %v", err)
	}
	second := t.TempDir()
	oldStdin := os.Stdin
	pipe, pipeWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipe.Close(); _ = pipeWriter.Close(); os.Stdin = oldStdin }()
	os.Stdin = pipe
	err = runApp([]string{"install", nativeCLIPackage(t, "test.cli.noflag")}, second, socket, "")
	if err == nil || !strings.Contains(err.Error(), "-allow-unattested") {
		t.Fatalf("noninteractive install without opt-in: %v", err)
	}
	if _, err := os.Stat(filepath.Join(second, "apps", "test.cli.noflag")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unconfirmed package was installed: %v", err)
	}
}

func TestOfflineChangedBytesAfterConfirmationAreRefused(t *testing.T) {
	archive := nativeCLIPackage(t, "test.cli.changed")
	data := t.TempDir()
	_, err := installOfflineAttempt(archive, data, shortSocketPath(t), "", strings.Repeat("f", 64), false)
	if err == nil || !strings.Contains(err.Error(), "changed after provenance confirmation") {
		t.Fatalf("changed digest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "apps", "test.cli.changed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("changed package was installed: %v", err)
	}
}
