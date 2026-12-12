package daemon

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/provenance"
	"capsulad/internal/provenance/provenancetest"
)

func confirmationChallenge(t *testing.T, err error) (string, string) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition {
		t.Fatalf("challenge = %v, want FailedPrecondition", err)
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetReason() == "NATIVE_PROVENANCE_CONFIRMATION_REQUIRED" {
			return info.GetMetadata()["app_name"], info.GetMetadata()["artifact_sha256"]
		}
	}
	t.Fatalf("no confirmation ErrorInfo in %v", err)
	return "", ""
}

func stagedUploadsRemain(t *testing.T, d *Daemon) bool {
	t.Helper()
	entries, err := os.ReadDir(d.cfg.AppsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".upload-") {
			return true
		}
	}
	return false
}

func scriptPackageDirForTest(t *testing.T, id, version string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pkg")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m := "id = \"" + id + "\"\nname = \"Script " + id + "\"\nversion = \"" + version + "\"\n[entrypoint]\nruntime = \"quickjs\"\npath = \"main.js\"\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.toml"), []byte(m), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte("print(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInstallNativeMissingEvidenceChallengesThenBindsDigest(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	const appID = "test.unattested"
	dir := packageDirForTest(t, appID, "1.0.0", "bytes")
	digest := packageDigestForTest(t, dir)
	archive := packageArchiveForTest(t, dir)

	_, err := d.InstallPackageStream(context.Background(), bytes.NewReader(archive))
	name, gotDigest := confirmationChallenge(t, err)
	if name == "" || gotDigest != digest {
		t.Fatalf("challenge name=%q digest=%q, want app name and %s", name, gotDigest, digest)
	}
	if _, ok := d.reg.Get(appID); ok {
		t.Fatal("challenge installed the package")
	}
	if stagedUploadsRemain(t, d) {
		t.Fatal("challenge left a staging tree")
	}
	if store, err := provenance.OpenReceiptStore(d.cfg.DataDir); err == nil {
		if _, ok := store.Get(appID); ok {
			t.Fatal("challenge wrote a provenance receipt")
		}
	}

	// Consent for different bytes is refused and still installs nothing.
	_, err = d.InstallPackageStream(context.Background(), bytes.NewReader(archive), strings.Repeat("a", 64))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("mismatched consent = %v", err)
	}
	if _, ok := d.reg.Get(appID); ok {
		t.Fatal("mismatched consent installed the package")
	}

	out, err := d.InstallPackageStream(context.Background(), bytes.NewReader(archive), digest)
	if err != nil {
		t.Fatalf("confirmed install: %v", err)
	}
	if out.App == nil || out.App.ID() != appID {
		t.Fatalf("installed = %+v", out)
	}
	store, err := provenance.OpenReceiptStore(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	receipt, ok := store.Get(appID)
	if !ok || receipt.Digest != digest || receipt.Status != provenance.InstallNotConfigured {
		t.Fatalf("durable receipt = %+v ok=%v", receipt, ok)
	}
	// The install-time observation is visible to cache-only readers.
	res, err := d.binaryProvenance(context.Background(), appID)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED || res.GetDetail() == "" {
		t.Fatalf("install without verifier = %v (%s)", res.GetStatus(), res.GetDetail())
	}
}

func TestInstallNativeVerifiedOfficialSkipsConfirmation(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	const appID = "test.officialnative"
	dir := packageDirForTest(t, appID, "1.0.0", "official")
	digest := packageDigestForTest(t, dir)
	if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, dir))); err != nil {
		t.Fatalf("verified official install = %v", err)
	}
	if rec.count() == 0 || rec.last().SHA256 != digest || rec.last().Kind != provenance.KindFirstPartyApp {
		t.Fatalf("verifier request = %+v count=%d", rec.last(), rec.count())
	}
	res, err := d.binaryProvenance(context.Background(), appID)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("installed verdict = %v err=%v", res, err)
	}
	store, _ := provenance.OpenReceiptStore(d.cfg.DataDir)
	r, ok := store.Get(appID)
	if !ok || r.Status != provenance.InstallVerified || r.Digest != digest || r.SubjectSHA256 != digest {
		t.Fatalf("verified receipt = %+v ok=%v", r, ok)
	}
}

func TestInstallScriptAndAttachedEvidenceSkipConfirmation(t *testing.T) {
	d, _, _ := newTestDaemon(t)
	script := scriptPackageDirForTest(t, "test.scriptpkg", "1.0.0")
	if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, script))); err != nil {
		t.Fatalf("script install = %v", err)
	}

	dir := packageDirForTest(t, "test.attached", "1.0.0", "attached")
	mf, err := os.ReadFile(filepath.Join(dir, "manifest.toml"))
	if err != nil {
		t.Fatal(err)
	}
	mf = append(mf, []byte("\n[github_attestation]\nsubject = \"app\"\nbundle = \"bundle.json\"\nrepository = \"owner/repo\"\n")...)
	if err := os.WriteFile(filepath.Join(dir, "manifest.toml"), mf, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bundle.json"), []byte(sigstoreTestBundle(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, dir))); err != nil {
		t.Fatalf("attached-evidence install with verifier disabled = %v", err)
	}
}

func TestInstallCancelDuringProvenanceCheckInstallsNothing(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv, _ := newVerifyServer(t, func(w http.ResponseWriter, r provenance.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	})
	// Deferred release runs before the server's Cleanup closes it; a handler
	// still parked in the callback would otherwise deadlock srv.Close.
	defer close(release)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	const appID = "test.cancelcheck"
	dir := packageDirForTest(t, appID, "1.0.0", "cancel")
	archive := packageArchiveForTest(t, dir)
	digest := packageDigestForTest(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := d.InstallPackageStream(ctx, bytes.NewReader(archive), digest)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("install never reached the verifier")
	}
	cancel()
	select {
	case err := <-done:
		if status.Code(err) != codes.Canceled {
			t.Fatalf("canceled install = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled install did not return")
	}
	if _, ok := d.reg.Get(appID); ok {
		t.Fatal("canceled install committed a package")
	}
	store, err := provenance.OpenReceiptStore(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get(appID); ok {
		t.Fatal("canceled install wrote a provenance receipt")
	}
}

func TestSameVersionReplacementReplacesVerifiedReceipt(t *testing.T) {
	srv, _ := newVerifyServer(t, nil, func(w http.ResponseWriter, req provenance.Request) {
		writeOutcome(w, req, "not_found", http.StatusOK)
	})
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	const appID = "test.sameversion"
	firstDir := packageDirForTest(t, appID, "1.0.0", "first")
	firstDigest := packageDigestForTest(t, firstDir)
	if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, firstDir)), firstDigest); err != nil {
		t.Fatal(err)
	}
	res, err := d.binaryProvenance(context.Background(), appID)
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("first install verdict = %v err=%v", res, err)
	}

	secondDir := packageDirForTest(t, appID, "1.0.0", "second")
	secondDigest := packageDigestForTest(t, secondDir)
	if secondDigest == firstDigest {
		t.Fatal("test package bytes did not change")
	}
	if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, secondDir)), secondDigest); err != nil {
		t.Fatal(err)
	}
	res, err = d.binaryProvenance(context.Background(), appID)
	if err != nil || res.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("same-version replacement kept verified evidence: %v err=%v", res, err)
	}
	store, err := provenance.OpenReceiptStore(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := store.Get(appID)
	if !ok || r.Digest != secondDigest {
		t.Fatalf("replacement receipt = %+v ok=%v, want digest %s", r, ok, secondDigest)
	}
}

func TestReceiptRestoreBindsDigestAndVerifier(t *testing.T) {
	srv, _ := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	app, ok := d.reg.Get("test.probe")
	if !ok {
		t.Fatal("test.probe missing")
	}
	digest, err := artifact.Digest(app.Dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := provenance.OpenReceiptStore(d.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	r := provenance.Receipt{AppID: app.ID(), Version: app.Manifest.Version, Digest: digest, Status: provenance.InstallVerified, Evidence: provenance.EvidenceNone, SubjectSHA256: digest, VerifiedRepository: "m4l3vich/capsulad", VerifierFingerprint: d.prov.Fingerprint(), SignerFingerprint: d.prov.SignerFingerprint(), CheckedAtUnixMS: 1}
	if err := store.Put(r); err != nil {
		t.Fatal(err)
	}
	d.provReceipts = store
	d.provMu.Lock()
	delete(d.provCache, app.ID())
	d.provMu.Unlock()
	d.restoreInstallProvenance()
	res, err := d.binaryProvenance(context.Background(), app.ID())
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetSubjectSha256Hex() != digest {
		t.Fatalf("restored verdict = %v err=%v", res, err)
	}

	// A receipt written before response signing bound the signer has no signer
	// fingerprint and must not come back as trusted under the same verifier.
	historical := r
	historical.SignerFingerprint = ""
	if err := store.Put(historical); err != nil {
		t.Fatal(err)
	}
	d.provMu.Lock()
	delete(d.provCache, app.ID())
	d.provMu.Unlock()
	d.restoreInstallProvenance()
	res, err = d.binaryProvenance(context.Background(), app.ID())
	if err != nil || res.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetVerifiedRepository() != "" {
		t.Fatalf("historical unsigned receipt kept trust: %v err=%v", res, err)
	}
	if err := store.Put(r); err != nil {
		t.Fatal(err)
	}

	// The same origin with a different response-signing key is a different
	// signer policy and must not inherit the previous badge.
	otherKey, err := provenancetest.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherSigner, err := provenance.NewClientWithResponseKeyForTest(srv.URL, &otherKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	d.prov = otherSigner
	d.provMu.Lock()
	delete(d.provCache, app.ID())
	d.provMu.Unlock()
	d.restoreInstallProvenance()
	res, err = d.binaryProvenance(context.Background(), app.ID())
	if err != nil || res.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetVerifiedRepository() != "" {
		t.Fatalf("signer change kept trust: %v err=%v", res, err)
	}

	// A different verifier must not inherit the previous verifier's badge.
	other, err := provenance.NewClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	d.prov = other
	d.provMu.Lock()
	delete(d.provCache, app.ID())
	d.provMu.Unlock()
	d.restoreInstallProvenance()
	res, err = d.binaryProvenance(context.Background(), app.ID())
	if err != nil || res.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetVerifiedRepository() != "" {
		t.Fatalf("verifier change kept trust: %v err=%v", res, err)
	}

	// A receipt for a different digest cannot bind to the installed tree.
	d.prov = nil
	r.Digest = strings.Repeat("f", 64)
	store.Put(r)
	d.provMu.Lock()
	delete(d.provCache, app.ID())
	d.provMu.Unlock()
	d.restoreInstallProvenance()
	res, err = d.binaryProvenance(context.Background(), app.ID())
	if err != nil || res.GetStatus() == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("stale digest restored: %v err=%v", res, err)
	}
}
