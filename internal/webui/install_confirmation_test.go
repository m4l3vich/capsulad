package webui

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const testUnattestedSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// provenanceChallenge builds the daemon's typed consent refusal exactly as the
// framework service publishes it.
func provenanceChallenge(t *testing.T, appName, digest string) error {
	t.Helper()
	withDetails, err := status.New(codes.FailedPrecondition,
		"This application is a binary executable without GitHub build attestations.").
		WithDetails(&errdetails.ErrorInfo{
			Reason: provenanceReason,
			Domain: "capsulad.framework.v1",
			Metadata: map[string]string{
				provenanceMetadataAppName: appName,
				provenanceMetadataDigest:  digest,
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	return withDetails.Err()
}

func TestAppInstallReturnsStructuredProvenanceChallenge(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfToken(t, c, env.ts.URL)

	env.back.mu.Lock()
	env.back.installErr = provenanceChallenge(t, "Test Player", testUnattestedSHA)
	env.back.mu.Unlock()

	code, body := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps",
		strings.NewReader("archive"), "application/gzip", map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusConflict {
		t.Fatalf("challenge status = %d %v, want 409", code, body)
	}
	if body["code"] != provenanceConfirmationCode || body["app_name"] != "Test Player" ||
		body["artifact_sha256"] != testUnattestedSHA {
		t.Fatalf("challenge body = %v", body)
	}
	if message, _ := body["error"].(string); !strings.Contains(message, "attestations") {
		t.Fatalf("challenge message = %q", message)
	}
	env.back.mu.Lock()
	if len(env.back.installedArchive) != 0 {
		env.back.mu.Unlock()
		t.Fatal("challenge installed bytes")
	}
	env.back.installErr = nil
	env.back.mu.Unlock()

	archive := []byte("\x1f\x8b\x08\x00package-bytes")
	code, body = rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps",
		bytes.NewReader(archive), "application/gzip", map[string]string{
			"X-Capsulad-CSRF":            csrf,
			provenanceConfirmationHeader: testUnattestedSHA,
		})
	if code != http.StatusOK {
		t.Fatalf("confirmed retry = %d %v, want 200", code, body)
	}
	if body["app_id"] != "org.example.new" || body["version"] != "1.2.0" ||
		body["previous_version"] != "1.1.0" || body["replaced"] != true {
		t.Fatalf("install outcome = %v", body)
	}
	env.back.mu.Lock()
	received := append([]byte(nil), env.back.installedArchive...)
	confirmed := env.back.installConfirmedSHA
	env.back.mu.Unlock()
	if !bytes.Equal(received, archive) {
		t.Fatalf("daemon received %q, want %q", received, archive)
	}
	if confirmed != testUnattestedSHA {
		t.Fatalf("daemon confirmation = %q, want the challenged digest", confirmed)
	}
}

func TestAppURLInstallRetriesWithConfirmedDigest(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfToken(t, c, env.ts.URL)

	archive := []byte("\x1f\x8b\x08\x00url-provenance")
	fetches := 0
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/fixtures/org.example.new.tar.gz" {
			http.NotFound(w, r)
			return
		}
		fetches++
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archive)
	}))
	defer origin.Close()
	env.back.mu.Lock()
	env.back.installErr = provenanceChallenge(t, "URL Player", testUnattestedSHA)
	env.back.mu.Unlock()

	target := origin.URL + "/fixtures/org.example.new.tar.gz"
	code, body, _ := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/apps/url",
		map[string]string{"url": target}, map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusConflict || body["code"] != provenanceConfirmationCode {
		t.Fatalf("challenge = %d %v", code, body)
	}
	if fetches != 1 {
		t.Fatalf("first attempt fetched %d times", fetches)
	}
	env.back.mu.Lock()
	env.back.installErr = nil
	env.back.mu.Unlock()

	code, body, _ = doJSON(t, c, http.MethodPost, env.ts.URL+"/api/apps/url",
		map[string]string{"url": target, "confirmed_unattested_sha256": testUnattestedSHA},
		map[string]string{"X-Capsulad-CSRF": csrf})
	if code != http.StatusOK || body["app_id"] != "org.example.new" {
		t.Fatalf("confirmed retry = %d %v", code, body)
	}
	env.back.mu.Lock()
	defer env.back.mu.Unlock()
	if !bytes.Equal(env.back.installedArchive, archive) {
		t.Fatalf("daemon received %q, want %q", env.back.installedArchive, archive)
	}
	if env.back.installConfirmedSHA != testUnattestedSHA {
		t.Fatalf("daemon confirmation = %q", env.back.installConfirmedSHA)
	}
}

func TestMCPInstallAppReturnsChallengeAndAcceptsDigest(t *testing.T) {
	env := newTestEnv(t)
	key := operatorKey(t, env, "ops")
	session := mcpInitialize(t, env, key)
	archive := []byte("mcp unattested package")

	env.back.mu.Lock()
	env.back.installErr = provenanceChallenge(t, "MCP Player", testUnattestedSHA)
	env.back.mu.Unlock()

	isErr, result := callTool(t, env, key, session, "install_app", map[string]any{
		"content_base64": base64.StdEncoding.EncodeToString(archive),
	})
	if !isErr {
		t.Fatalf("challenge was not a failed tool call: %v", result)
	}
	challenge := resultJSON(t, result)
	if challenge["code"] != provenanceConfirmationCode || challenge["confirmation_required"] != true || challenge["app_name"] != "MCP Player" ||
		challenge["artifact_sha256"] != testUnattestedSHA || challenge["retry_argument"] != "confirmed_unattested_sha256" {
		t.Fatalf("challenge = %v", challenge)
	}
	env.back.mu.Lock()
	if len(env.back.installedArchive) != 0 {
		env.back.mu.Unlock()
		t.Fatal("challenge installed bytes")
	}
	env.back.installErr = nil
	env.back.mu.Unlock()

	isErr, result = callTool(t, env, key, session, "install_app", map[string]any{
		"content_base64":              base64.StdEncoding.EncodeToString(archive),
		"confirmed_unattested_sha256": testUnattestedSHA,
	})
	if isErr {
		t.Fatalf("confirmed install_app failed: %v", result)
	}
	env.back.mu.Lock()
	defer env.back.mu.Unlock()
	if env.back.installConfirmedSHA != testUnattestedSHA {
		t.Fatalf("daemon confirmation = %q", env.back.installConfirmedSHA)
	}
}
