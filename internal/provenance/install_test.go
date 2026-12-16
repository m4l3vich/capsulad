package provenance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"capsulad/internal/artifact"
	"capsulad/internal/manifest"
	"capsulad/internal/provenance/provenancetest"
)

func writeTestPackage(t *testing.T, manifestTOML string, files map[string]string) (string, *manifest.Manifest) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.toml"), []byte(manifestTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Load(dir, filepath.Join(dir, "manifest.toml"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, m
}

const nativeManifest = `id = "test.native"
name = "Native App"
version = "1.0.0"
[entrypoint]
runtime = "native"
path = "app"
architecture = "aarch64"
abi = "linux-musl"
`
const scriptManifest = `id = "test.script"
name = "Script App"
version = "1.0.0"
[entrypoint]
runtime = "quickjs"
path = "main.js"
`

func sigstoreBundle(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "provenance", "fixtures", "apps-bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func mutateBundle(t *testing.T, raw string, mutate func(map[string]any)) string {
	t.Helper()
	var bundle map[string]any
	if err := json.Unmarshal([]byte(raw), &bundle); err != nil {
		t.Fatal(err)
	}
	mutate(bundle)
	data, err := json.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func bundleObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("bundle member is %T, want an object", value)
	}
	return object
}

func bundlePayload(t *testing.T, value any) string {
	t.Helper()
	return base64.StdEncoding.EncodeToString([]byte(value.(string)))
}

func TestValidateInstallConfirmationMatrix(t *testing.T) {
	digest := strings.Repeat("a", 64)
	nativeMissing := InstallOutcome{AppID: "a", AppName: "A", Runtime: "native", Digest: digest, Evidence: EvidenceNone, Status: InstallNotProvided}
	if err := ValidateInstallConfirmation(nativeMissing, "", false); !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("missing consent = %v", err)
	}
	if err := ValidateInstallConfirmation(nativeMissing, "", true); err != nil {
		t.Fatalf("explicit automation authorization = %v", err)
	}
	if err := ValidateInstallConfirmation(nativeMissing, digest, false); err != nil {
		t.Fatalf("matching consent = %v", err)
	}
	if err := ValidateInstallConfirmation(nativeMissing, strings.Repeat("b", 64), false); !errors.Is(err, ErrConfirmationMismatch) {
		t.Fatalf("mismatched consent = %v", err)
	}
	// A digest already approved cannot be applied to different bytes even when
	// the new bytes happen to carry published evidence.
	verifiedOther := InstallOutcome{AppID: "a", Runtime: "native", Digest: digest, Evidence: EvidenceNone, Status: InstallVerified}
	if err := ValidateInstallConfirmation(verifiedOther, strings.Repeat("c", 64), false); !errors.Is(err, ErrConfirmationMismatch) {
		t.Fatalf("verified package with mismatched consent = %v", err)
	}
	scriptMissing := InstallOutcome{AppID: "s", Runtime: "quickjs", Digest: digest, Evidence: EvidenceNone, Status: InstallNotProvided}
	if err := ValidateInstallConfirmation(scriptMissing, "", false); err != nil {
		t.Fatalf("scripted package gated: %v", err)
	}
}

func TestCheckInstallClassifiesNativeEvidence(t *testing.T) {
	ctx := context.Background()
	digestDir, m := writeTestPackage(t, nativeManifest, map[string]string{"app": "binary"})
	out, err := CheckPackageDir(ctx, nil, digestDir, m)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != InstallNotConfigured || out.Evidence != EvidenceNone || !out.RequiresConfirmation() {
		t.Fatalf("native without evidence = %+v", out)
	}
	if out.Digest == "" || out.Digest != strings.ToLower(out.Digest) {
		t.Fatalf("digest = %q", out.Digest)
	}
	if out.SubjectSHA256 != "" {
		t.Fatalf("unchecked native reported subject %q", out.SubjectSHA256)
	}

	scriptDir, sm := writeTestPackage(t, scriptManifest, map[string]string{"main.js": "print(1)"})
	sout, err := CheckPackageDir(ctx, nil, scriptDir, sm)
	if err != nil {
		t.Fatal(err)
	}
	if sout.RequiresConfirmation() {
		t.Fatalf("scripted package requires confirmation: %+v", sout)
	}

	attached, am := writeTestPackage(t, nativeManifest+`
[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
`, map[string]string{"app": "binary", "bundle.json": sigstoreBundle(t)})
	aout, err := CheckPackageDir(ctx, nil, attached, am)
	if err != nil {
		t.Fatal(err)
	}
	if aout.Evidence != EvidenceAttached || aout.RequiresConfirmation() {
		t.Fatalf("valid attached evidence gated or misclassified: %+v", aout)
	}
	if aout.Status != InstallNotConfigured {
		t.Fatalf("disabled verifier status = %s", aout.Status)
	}

	broken, bm := writeTestPackage(t, nativeManifest+`
[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
`, map[string]string{"app": "binary", "bundle.json": "not a bundle"})
	bout, err := CheckPackageDir(ctx, nil, broken, bm)
	if err != nil {
		t.Fatal(err)
	}
	if bout.Evidence != EvidenceNone || bout.Status != InstallVerificationFailed || !bout.RequiresConfirmation() {
		t.Fatalf("unreadable declaration = %+v", bout)
	}
}

func TestCheckInstallRequiresAuthenticatedVerifierResponse(t *testing.T) {
	ctx := context.Background()
	dir, m := writeTestPackage(t, nativeManifest, map[string]string{"app": "binary"})
	digest, err := artifact.Digest(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := testSigningKey(t)
	wrong := testSigningKey(t)
	cases := []struct {
		name   string
		reply  func(w http.ResponseWriter, r *http.Request)
		status InstallStatus
	}{
		{"unsigned success is unavailable", func(w http.ResponseWriter, r *http.Request) {
			body, _ := json.Marshal(verifiedResult(digest))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}, InstallUnavailable},
		{"wrong key is unavailable", func(w http.ResponseWriter, r *http.Request) {
			if err := provenancetest.WriteSignedBody(w, wrong, http.StatusOK, verifiedResultBody(t, digest, r)); err != nil {
				t.Errorf("write: %v", err)
			}
		}, InstallUnavailable},
		{"signed success verifies", func(w http.ResponseWriter, r *http.Request) {
			if err := provenancetest.WriteSignedBody(w, key, http.StatusOK, verifiedResultBody(t, digest, r)); err != nil {
				t.Errorf("write: %v", err)
			}
		}, InstallVerified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { tc.reply(w, r) }))
			defer srv.Close()
			client := newSignedTestClient(t, srv.URL, key)
			out, err := CheckPackageDir(ctx, client, dir, m)
			if err != nil {
				t.Fatal(err)
			}
			if out.Status != tc.status {
				t.Fatalf("status = %s (%s), want %s", out.Status, out.Detail, tc.status)
			}
			if tc.status != InstallVerified {
				if !out.RequiresConfirmation() {
					t.Fatalf("unsigned/bad response suppressed the install warning: %+v", out)
				}
				if out.VerifiedRepository != "" || out.VerifiedCommitSHA != "" || out.TrustedRootCurrent {
					t.Fatalf("untrusted response left trusted fields: %+v", out)
				}
			}
		})
	}
}

func verifiedResultBody(t *testing.T, digest string, r *http.Request) []byte {
	t.Helper()
	res := verifiedResult(digest)
	res.Nonce = r.Header.Get(NonceHeader)
	body, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestInstallEvidenceRequiresPopulatedBundle(t *testing.T) {
	ctx := context.Background()
	const declaration = nativeManifest + `
[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
`
	realBundle := sigstoreBundle(t)
	cases := []struct {
		name     string
		bundle   string
		attached bool
	}{
		{"empty members", `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":{},"messageSignature":{}}`, false},
		{"null members", `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":null,"messageSignature":null,"dsseEnvelope":null}`, false},
		{"empty dsse envelope", `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":null,"dsseEnvelope":{"payload":"","payloadType":"application/vnd.in-toto+json","signatures":[{"sig":""}]}}`, false},
		{"signature only without dsse", `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":null,"messageSignature":{"signature":"c2ln"}}`, false},
		{"tlog entry only", mutateBundle(t, realBundle, func(bundle map[string]any) {
			delete(bundleObject(t, bundle["verificationMaterial"]), "certificate")
		}), false},
		{"null tlog without certificate", mutateBundle(t, realBundle, func(bundle map[string]any) {
			material := bundleObject(t, bundle["verificationMaterial"])
			delete(material, "certificate")
			material["tlogEntries"] = []any{nil}
		}), false},
		{"certificate is not base64", mutateBundle(t, realBundle, func(bundle map[string]any) {
			bundleObject(t, bundleObject(t, bundle["verificationMaterial"])["certificate"])["rawBytes"] = "%%%"
		}), false},
		{"certificate is not DER", mutateBundle(t, realBundle, func(bundle map[string]any) {
			bundleObject(t, bundleObject(t, bundle["verificationMaterial"])["certificate"])["rawBytes"] = bundlePayload(t, "not a certificate")
		}), false},
		{"payload is not base64", mutateBundle(t, realBundle, func(bundle map[string]any) {
			bundleObject(t, bundle["dsseEnvelope"])["payload"] = "%%%"
		}), false},
		{"type cannot replace in-toto _type", mutateBundle(t, realBundle, func(bundle map[string]any) {
			bundleObject(t, bundle["dsseEnvelope"])["payload"] = bundlePayload(t, `{"type":"https://in-toto.io/Statement/v1","predicateType":"https://slsa.dev/provenance/v1","subject":[{"name":"app"}]}`)
		}), false},
		{"payload has no subject", mutateBundle(t, realBundle, func(bundle map[string]any) {
			bundleObject(t, bundle["dsseEnvelope"])["payload"] = bundlePayload(t, `{"_type":"https://in-toto.io/Statement/v1","predicateType":"https://slsa.dev/provenance/v1","subject":[]}`)
		}), false},
		{"payload is not SLSA provenance", mutateBundle(t, realBundle, func(bundle map[string]any) {
			bundleObject(t, bundle["dsseEnvelope"])["payload"] = bundlePayload(t, `{"_type":"https://in-toto.io/Statement/v1","predicateType":"https://example.com/other","subject":[{"name":"app"}]}`)
		}), false},
		{"signature is not base64", mutateBundle(t, realBundle, func(bundle map[string]any) {
			signatures := bundleObject(t, bundle["dsseEnvelope"])["signatures"].([]any)
			bundleObject(t, signatures[0])["sig"] = "%%%"
		}), false},
		{"jsonl with one populated bundle", `{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","verificationMaterial":{},"messageSignature":{}}` + "\n" + realBundle, true},
		{"real signed bundle", realBundle, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, m := writeTestPackage(t, declaration, map[string]string{"app": "binary", "bundle.json": tc.bundle})
			out, err := CheckPackageDir(ctx, nil, dir, m)
			if err != nil {
				t.Fatal(err)
			}
			if tc.attached {
				if out.Evidence != EvidenceAttached || out.RequiresConfirmation() {
					t.Fatalf("populated bundle = %+v", out)
				}
				if out.Status != InstallNotConfigured {
					t.Fatalf("disabled verifier status = %s", out.Status)
				}
				return
			}
			if out.Evidence != EvidenceNone || out.Status != InstallVerificationFailed || !out.RequiresConfirmation() {
				t.Fatalf("dummy declaration = %+v", out)
			}
		})
	}
}

func TestCheckPackageDirPropagatesDigestCancellation(t *testing.T) {
	const declaration = nativeManifest + `
[github_attestation]
subject = "app"
bundle = "bundle.json"
repository = "owner/repo"
`
	dir, m := writeTestPackage(t, declaration, map[string]string{"app": "binary", "bundle.json": sigstoreBundle(t)})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err := CheckPackageDir(ctx, nil, dir, m)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled digest = %v", err)
	}
	if out.Digest != "" || out.Evidence != EvidenceNone {
		t.Fatalf("cancelled digest left a usable outcome: %+v", out)
	}
}

func TestReceiptStoreSurvivesRestartAndRejectsStale(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenReceiptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("d", 64)
	r := Receipt{AppID: "test.app", Version: "1.0.0", Digest: digest, Status: InstallVerified, Evidence: EvidenceNone, VerifiedRepository: "m4l3vich/capsulad", CheckedAtUnixMS: 5, VerifierFingerprint: "fp"}
	if err := store.Put(r); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "security", "provenance-installs", "test.app.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), dir) || strings.Contains(string(raw), "http") {
		t.Fatalf("receipt leaked a local path or origin: %s", raw)
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(raw, &shape); err != nil || shape["artifact_sha256"] == nil {
		t.Fatalf("receipt shape = %s err=%v", raw, err)
	}
	restarted, err := OpenReceiptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := restarted.Get("test.app")
	if !ok || got.Digest != digest || got.Status != InstallVerified || got.VerifiedRepository != "m4l3vich/capsulad" {
		t.Fatalf("restored receipt = %+v ok=%v", got, ok)
	}
	// A malformed or mismatched per-app document is ignored rather than
	// trusted, and an unrelated app's errors do not fail the store.
	if err := os.WriteFile(filepath.Join(dir, "security", "provenance-installs", "test.bad.json"), []byte(`{"app_id":"test.bad","artifact_sha256":"not-a-digest"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ignored, err := OpenReceiptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ignored.Get("test.bad"); ok {
		t.Fatal("malformed receipt was trusted")
	}
}

func TestReceiptStoresDoNotDropEachOthersWrites(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenReceiptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenReceiptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	if err := a.Put(Receipt{AppID: "app.a", Version: "1", Digest: digest, Status: InstallNotProvided}); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(Receipt{AppID: "app.b", Version: "1", Digest: strings.Repeat("b", 64), Status: InstallVerified}); err != nil {
		t.Fatal(err)
	}
	c, err := OpenReceiptStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Get("app.a"); !ok {
		t.Fatal("writer B dropped app A's receipt")
	}
	if _, ok := b.Get("app.a"); !ok {
		t.Fatal("cached store B did not observe app A's receipt")
	}
	if _, ok := c.Get("app.b"); !ok {
		t.Fatal("app B's receipt missing")
	}
}
