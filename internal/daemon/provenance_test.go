package daemon

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/provenance"
	"capsulad/internal/provenance/provenancetest"
)

const testNonceHeader = "X-Test-Provenance-Nonce"

var daemonTestSigningKey = func() *ecdsa.PrivateKey {
	key, err := provenancetest.GenerateKey()
	if err != nil {
		panic(err)
	}
	return key
}()

func sigstoreTestBundle(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "provenance", "fixtures", "apps-bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type verifyRecorder struct {
	mu   sync.Mutex
	reqs []provenance.Request
	// responses lets one test change an outcome after the first request.
	responses []func(w http.ResponseWriter, req provenance.Request)
}

func (r *verifyRecorder) add(req provenance.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
}

func (r *verifyRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *verifyRecorder) last() provenance.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

func newVerifyServer(t *testing.T, responses ...func(w http.ResponseWriter, req provenance.Request)) (*httptest.Server, *verifyRecorder) {
	t.Helper()
	rec := &verifyRecorder{responses: responses}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != provenance.VerifyPath {
			http.NotFound(w, r)
			return
		}
		var req provenance.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		rec.add(req)
		w.Header().Set(testNonceHeader, r.Header.Get(provenance.NonceHeader))
		rec.mu.Lock()
		var fn func(http.ResponseWriter, provenance.Request)
		if len(rec.responses) > 0 {
			fn = rec.responses[0]
			rec.responses = rec.responses[1:]
		}
		rec.mu.Unlock()
		if fn == nil {
			writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
			return
		}
		fn(w, req)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func writeVerified(w http.ResponseWriter, req provenance.Request, repo, workflow string) {
	writeVerifiedRef(w, req, repo, workflow, "refs/tags/apps-1")
}

func writeVerifiedRef(w http.ResponseWriter, req provenance.Request, repo, workflow, workflowRef string) {
	_ = provenancetest.WriteSignedJSON(w, daemonTestSigningKey, w.Header().Get(testNonceHeader), http.StatusOK, map[string]any{
		"status": "verified", "sha256": req.SHA256, "detail": "attestation matches",
		"repository": repo, "repository_id": "1454367395", "workflow": workflow,
		"workflow_ref": workflowRef,
		"commit_sha":   strings.Repeat("a", 40), "verified_at_unix_ms": 1790000000000,
		"trusted_root_current": true,
	})
}

func writeOutcome(w http.ResponseWriter, req provenance.Request, status string, code int) {
	_ = provenancetest.WriteSignedJSON(w, daemonTestSigningKey, w.Header().Get(testNonceHeader), code, map[string]any{"status": status, "sha256": req.SHA256, "detail": "outcome " + status})
}

func enableVerifier(t *testing.T, d *Daemon, rawURL string) {
	t.Helper()
	client, err := provenance.NewClientWithResponseKeyForTest(rawURL, &daemonTestSigningKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	d.prov = client
}

func installForProvenance(t *testing.T, d *Daemon, id, version, marker string) string {
	t.Helper()
	dir := packageDirForTest(t, id, version, marker)
	if _, err := installPackageDirForTest(t, d, context.Background(), dir); err != nil {
		t.Fatalf("install %s: %v", id, err)
	}
	return dir
}

func TestBinaryProvenanceFirstPartyPackageUsesCanonicalDigest(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	dir := installForProvenance(t, d, "test.probe", "2.0.0", "provenance")
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("status = %v, want VERIFIED (%s)", res.GetStatus(), res.GetDetail())
	}
	if res.GetVerifiedRepository() != "m4l3vich/capsulad" || res.GetVerifiedCommitSha() == "" {
		t.Fatalf("verified identity = %+v", res)
	}
	want := packageDigestForTest(t, dir)
	if got := rec.last(); got.Kind != provenance.KindFirstPartyApp || got.SHA256 != want ||
		got.Repository != "" || got.Workflow != "" || got.Bundle != "" {
		t.Fatalf("request = %+v, want first_party_app digest %s only", got, want)
	}
	if res.GetSubjectSha256Hex() != want {
		t.Fatalf("subject = %s, want %s", res.GetSubjectSha256Hex(), want)
	}

	// Snapshots are a read of the install record only: no new verifier traffic.
	before := rec.count()
	for range 3 {
		if _, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"}); err != nil {
			t.Fatal(err)
		}
	}
	if rec.count() != before {
		t.Fatalf("provenance read issued %d verifier requests", rec.count()-before)
	}
}

func TestBinaryProvenanceBuiltinAndMissingRecordSkipVerifier(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: clockAppID})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_BUILT_IN {
		t.Fatalf("builtin status = %v, want BUILT_IN (%s)", res.GetStatus(), res.GetDetail())
	}
	if res.GetSubjectSha256Hex() != "" || res.GetVerifiedRepository() != "" {
		t.Fatalf("builtin result claimed package evidence: %+v", res)
	}

	// A package that was never installed through the daemon has no receipt.
	missing, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if missing.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(missing.GetDetail(), "no install provenance record") {
		t.Fatalf("missing record = %v (%s)", missing.GetStatus(), missing.GetDetail())
	}
	if rec.count() != 0 {
		t.Fatalf("builtin and missing-record provenance contacted the verifier %d times", rec.count())
	}
}

func TestBinaryProvenanceThirdPartyDeclaration(t *testing.T) {
	bundle := sigstoreTestBundle(t)
	manifest := []byte(`id = "test.thirdparty"
name = "Third party"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"

[github_attestation]
subject = "app"
bundle = "provenance/bundle.json"
repository = "owner/repo"
workflow = ".github/workflows/release.yml"
`)
	probe := buildProbe(t)
	srv, rec := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		writeVerified(w, req, "owner/repo", ".github/workflows/release.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.thirdparty", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"provenance/bundle.json": []byte(bundle)}})
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	dir := filepath.Join(d.cfg.AppsDir, "test.thirdparty")
	if _, err := d.InstallPackageStream(ctx, bytes.NewReader(packageArchiveForTest(t, dir)), packageDigestForTest(t, dir)); err != nil {
		t.Fatal(err)
	}

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.thirdparty"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("status = %v, want VERIFIED (%s)", res.GetStatus(), res.GetDetail())
	}
	app, _ := d.reg.Get("test.thirdparty")
	want := sha256File(t, filepath.Join(app.Dir, "app"))
	got := rec.last()
	if got.Kind != provenance.KindGitHubAttestation || got.SHA256 != want || got.Repository != "owner/repo" ||
		got.Workflow != ".github/workflows/release.yml" || got.Bundle != bundle {
		t.Fatalf("request = %+v, want declared executable digest and bundle", got)
	}
	if res.GetSubjectSha256Hex() != want {
		t.Fatalf("subject = %s, want entrypoint digest %s", res.GetSubjectSha256Hex(), want)
	}
}

func TestBinaryProvenanceRejectsUnrelatedSubjectAndMalformedBundle(t *testing.T) {
	probe := buildProbe(t)
	base := `id = "test.bad"
name = "Bad"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"

[github_attestation]
subject = %q
bundle = %q
repository = %q
`
	cases := []struct {
		name    string
		subject string
		bundle  string
		repo    string
		files   map[string][]byte
	}{
		{"subject mismatch", "helper", "bundle.json", "owner/repo", map[string][]byte{
			"helper": []byte("another binary"), "bundle.json": []byte(sigstoreTestBundle(t)),
		}},
		{"not a bundle", "app", "notes.txt", "owner/repo", map[string][]byte{
			"notes.txt": []byte("this is not a sigstore bundle"),
		}},
		{"invalid repository", "app", "bundle.json", "not a repo", map[string][]byte{
			"bundle.json": []byte(sigstoreTestBundle(t)),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := newVerifyServer(t)
			manifest := []byte(fmt.Sprintf(base, tc.subject, tc.bundle, tc.repo))
			d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
				appInstall{id: "test.bad", binaryName: "app", binaryPath: probe, manifest: manifest, files: tc.files})
			ctx := context.Background()
			client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
			dir := filepath.Join(d.cfg.AppsDir, "test.bad")
			if _, err := d.InstallPackageStream(ctx, bytes.NewReader(packageArchiveForTest(t, dir)), packageDigestForTest(t, dir)); err != nil {
				t.Fatal(err)
			}
			res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.bad"})
			if err != nil {
				t.Fatal(err)
			}
			if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
				t.Fatalf("status = %v, want VERIFICATION_FAILED (%s)", res.GetStatus(), res.GetDetail())
			}
			if rec.count() != 0 {
				t.Fatalf("malformed declaration reached the verifier %d times", rec.count())
			}
		})
	}
}

func TestBinaryProvenanceNoEvidenceAndFailure(t *testing.T) {
	srv, _ := newVerifyServer(t,
		func(w http.ResponseWriter, req provenance.Request) { writeOutcome(w, req, "not_found", http.StatusOK) },
		func(w http.ResponseWriter, req provenance.Request) {
			writeOutcome(w, req, "verification_failed", http.StatusOK)
		},
	)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	installForProvenance(t, d, "test.probe", "2.0.0", "no evidence")
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED {
		t.Fatalf("not_found mapped to %v, want NOT_PROVIDED", res.GetStatus())
	}

	installForProvenance(t, d, "test.probe2", "1.0.0", "failure")
	res2, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe2"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
		t.Fatalf("verification_failed mapped to %v", res2.GetStatus())
	}
}

func TestBinaryProvenanceOutageIsUnverifiedAndPersisted(t *testing.T) {
	srv, _ := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		writeOutcome(w, req, "unavailable", http.StatusServiceUnavailable)
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	installForProvenance(t, d, "test.probe", "2.0.0", "outage")
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))

	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || !strings.Contains(res.GetDetail(), "not a verification failure") {
		t.Fatalf("outage = %v (%s), want UNVERIFIED non-failure", res.GetStatus(), res.GetDetail())
	}
	if res.GetSubjectSha256Hex() == "" {
		t.Fatal("outage result lost the computed subject digest")
	}
	store, err := provenance.OpenReceiptStore(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := store.Get("test.probe"); !ok || r.Status != provenance.InstallUnavailable {
		t.Fatalf("outage receipt = %+v ok=%v, want a persisted unavailable outcome", r, ok)
	}
}

func TestBinaryProvenanceReplacementUsesNewInstallRecord(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	first := installForProvenance(t, d, "test.probe", "2.0.0", "first")
	firstDigest := rec.last().SHA256
	if firstDigest != packageDigestForTest(t, first) {
		t.Fatalf("first request digest = %s", firstDigest)
	}
	second := installForProvenance(t, d, "test.probe", "3.0.0", "second")
	secondDigest := packageDigestForTest(t, second)
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.probe"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetSubjectSha256Hex() != secondDigest {
		t.Fatalf("replacement result = %v subject=%s, want verified %s", res, res.GetSubjectSha256Hex(), secondDigest)
	}
	if rec.last().SHA256 != secondDigest || secondDigest == firstDigest {
		t.Fatalf("replacement request digest = %s, want new %s (old %s)", rec.last().SHA256, secondDigest, firstDigest)
	}
}

func TestBinaryProvenanceScriptedPackage(t *testing.T) {
	script := filepath.Join(t.TempDir(), "main.js")
	if err := os.WriteFile(script, []byte("print('hi')\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`id = "test.script"
name = "Script"
version = "1.0.0"

[entrypoint]
runtime = "quickjs"
path = "main.js"
`)
	cases := []struct {
		name   string
		reply  func(w http.ResponseWriter, req provenance.Request)
		status frameworkv1.ProvenanceStatus
	}{
		{"official release verifies", func(w http.ResponseWriter, req provenance.Request) {
			writeVerified(w, req, "m4l3vich/capsulad", ".github/workflows/release-apps.yml")
		}, frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED},
		{"unofficial script has no published archive", func(w http.ResponseWriter, req provenance.Request) {
			writeOutcome(w, req, "not_found", http.StatusOK)
		}, frameworkv1.ProvenanceStatus_PROVENANCE_NOT_PROVIDED},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec := newVerifyServer(t, tc.reply)
			d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
				appInstall{id: "test.script", binaryName: "main.js", binaryPath: script, manifest: manifest})
			ctx := context.Background()
			client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
			dir := filepath.Join(d.cfg.AppsDir, "test.script")
			if _, err := d.InstallPackageStream(ctx, bytes.NewReader(packageArchiveForTest(t, dir)), packageDigestForTest(t, dir)); err != nil {
				t.Fatal(err)
			}
			res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.script"})
			if err != nil {
				t.Fatal(err)
			}
			if res.GetStatus() != tc.status {
				t.Fatalf("status = %v, want %v (%s)", res.GetStatus(), tc.status, res.GetDetail())
			}
			if rec.last().Kind != provenance.KindFirstPartyApp {
				t.Fatalf("scripted package used kind %q, want first_party_app", rec.last().Kind)
			}
		})
	}
}

func TestBinaryProvenanceRejectsMismatchedVerifiedIdentity(t *testing.T) {
	bundle := sigstoreTestBundle(t)
	manifest := []byte(`id = "test.identity"
name = "Identity"
version = "1.0.0"

[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"

[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
`)
	probe := buildProbe(t)
	srv, _ := newVerifyServer(t, func(w http.ResponseWriter, req provenance.Request) {
		// The digest verifies, but against a different repository than declared.
		writeVerified(w, req, "evil/repo", ".github/workflows/release.yml")
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.identity", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"bundle.json": []byte(bundle)}})
	ctx := context.Background()
	client := frameworkv1.NewApplicationServiceClient(dialTest(t, d.cfg.SocketPath))
	dir := filepath.Join(d.cfg.AppsDir, "test.identity")
	if _, err := d.InstallPackageStream(ctx, bytes.NewReader(packageArchiveForTest(t, dir)), packageDigestForTest(t, dir)); err != nil {
		t.Fatal(err)
	}
	res, err := client.GetBinaryProvenance(ctx, &frameworkv1.GetBinaryProvenanceRequest{AppId: "test.identity"})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED {
		t.Fatalf("status = %v, want UNVERIFIED malformed response (%s)", res.GetStatus(), res.GetDetail())
	}
	if res.GetVerifiedRepository() != "" || res.GetVerifiedWorkflow() != "" || res.GetVerifiedCommitSha() != "" {
		t.Fatalf("malformed verified response left identity fields: %+v", res)
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
