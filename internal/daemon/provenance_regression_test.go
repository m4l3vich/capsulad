package daemon

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/artifact"
	"capsulad/internal/provenance"
)

func TestProvenanceCachePrunedOnUninstallAndReinstall(t *testing.T) {
	srv, _ := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	ctx := context.Background()
	installForProvenance(t, d, "test.probe", "2.0.0", "first")
	d.provMu.Lock()
	_, cached := d.provCache["test.probe"]
	d.provMu.Unlock()
	if !cached {
		t.Fatal("install did not populate the provenance cache")
	}
	if err := d.UninstallPackage("test.probe"); err != nil {
		t.Fatal(err)
	}
	d.provMu.Lock()
	_, cached = d.provCache["test.probe"]
	d.provMu.Unlock()
	if cached {
		t.Fatal("cache retained an uninstalled app")
	}
	if _, err := d.binaryProvenance(ctx, "test.probe"); status.Code(err) != codes.NotFound {
		t.Fatalf("after uninstall = %v, want NotFound", err)
	}

	installForProvenance(t, d, "test.probe", "3.0.0", "reinstalled")
	res, err := d.binaryProvenance(ctx, "test.probe")
	if err != nil {
		t.Fatal(err)
	}
	app, ok := d.reg.Get("test.probe")
	if !ok {
		t.Fatal("reinstalled app missing")
	}
	wantDigest, derr := artifact.Digest(app.Dir)
	if derr != nil {
		t.Fatal(derr)
	}
	if res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED || res.GetSubjectSha256Hex() != wantDigest {
		t.Fatalf("reinstalled result = %v subject=%s, want verified %s", res, res.GetSubjectSha256Hex(), wantDigest)
	}
}

func TestProvenanceDeclaredWorkflowRef(t *testing.T) {
	probe := buildProbe(t)
	for _, tc := range []struct {
		ref  string
		want frameworkv1.ProvenanceStatus
	}{{"refs/tags/v1", frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED}, {"refs/heads/main", frameworkv1.ProvenanceStatus_PROVENANCE_UNVERIFIED}} {
		t.Run(tc.ref, func(t *testing.T) {
			srv, _ := newVerifyServer(t, func(w http.ResponseWriter, r provenance.Request) {
				if r.Workflow != ".github/workflows/release.yml@refs/tags/v1" {
					t.Errorf("request workflow %q", r.Workflow)
				}
				writeVerifiedRef(w, r, "owner/repo", ".github/workflows/release.yml", tc.ref)
			})
			mf := []byte(`id = "test.ref"
name = "Ref"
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
workflow = ".github/workflows/release.yml@refs/tags/v1"
`)
			d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) }, appInstall{id: "test.ref", binaryName: "app", binaryPath: probe, manifest: mf, files: map[string][]byte{"bundle.json": []byte(sigstoreTestBundle(t))}})
			dir := filepath.Join(d.cfg.AppsDir, "test.ref")
			if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, dir)), packageDigestForTest(t, dir)); err != nil {
				t.Fatal(err)
			}
			r, err := d.binaryProvenance(context.Background(), "test.ref")
			if err != nil || r.GetStatus() != tc.want {
				t.Fatalf("result=%v err=%v", r, err)
			}
			if tc.want == frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED && r.GetVerifiedWorkflow() != ".github/workflows/release.yml@refs/tags/v1" {
				t.Fatalf("workflow=%q", r.GetVerifiedWorkflow())
			}
		})
	}
}

func TestProvenanceRejectsInvalidWorkflowGrammar(t *testing.T) {
	probe := buildProbe(t)
	manifest := []byte(`id = "test.workflow"
name = "Workflow"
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
workflow = "release.yml"
`)
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) },
		appInstall{id: "test.workflow", binaryName: "app", binaryPath: probe, manifest: manifest,
			files: map[string][]byte{"bundle.json": []byte(sigstoreTestBundle(t))}})
	dir := filepath.Join(d.cfg.AppsDir, "test.workflow")
	if _, err := d.InstallPackageStream(context.Background(), bytes.NewReader(packageArchiveForTest(t, dir)), packageDigestForTest(t, dir)); err != nil {
		t.Fatal(err)
	}
	res, err := d.binaryProvenance(context.Background(), "test.workflow")
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFICATION_FAILED {
		t.Fatalf("invalid workflow = %v err=%v", res, err)
	}
	if rec.count() != 0 {
		t.Fatal("invalid workflow reached the verifier")
	}
}

func TestInstallingOtherAppKeepsRecordedVerdict(t *testing.T) {
	srv, rec := newVerifyServer(t)
	d, _, _ := newTestDaemonPrepared(t, func(d *Daemon) { enableVerifier(t, d, srv.URL) })
	installForProvenance(t, d, "test.probe", "2.0.0", "probe")
	before := rec.count()
	installForProvenance(t, d, "test.otherpkg", "1.0.0", "other")
	res, err := d.binaryProvenance(context.Background(), "test.probe")
	if err != nil || res.GetStatus() != frameworkv1.ProvenanceStatus_PROVENANCE_VERIFIED {
		t.Fatalf("unaffected verdict after another install = %v err=%v", res, err)
	}
	if rec.count() != before+1 {
		// The only new request is the install-time check of the other package.
		t.Fatalf("installing another app rechecked provenance: requests %d, want %d", rec.count(), before+1)
	}
}
