package provenance

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"capsulad/internal/provenance/provenancetest"
)

func testSigningKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := provenancetest.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newSignedTestClient(t *testing.T, origin string, key *ecdsa.PrivateKey) *Client {
	t.Helper()
	client, err := NewClientWithResponseKeyForTest(origin, &key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func writeSignedResult(t *testing.T, w http.ResponseWriter, r *http.Request, key *ecdsa.PrivateKey, status int, res Result) {
	t.Helper()
	res.Nonce = r.Header.Get(NonceHeader)
	data, err := json.Marshal(res)
	if err != nil {
		t.Errorf("marshal signed response: %v", err)
		return
	}
	if err := provenancetest.WriteSignedBody(w, key, status, data); err != nil {
		t.Errorf("write signed response: %v", err)
	}
}

func writeSignedFields(t *testing.T, w http.ResponseWriter, r *http.Request, key *ecdsa.PrivateKey, status int, fields map[string]any) {
	t.Helper()
	if err := provenancetest.WriteSignedJSON(w, key, r.Header.Get(NonceHeader), status, fields); err != nil {
		t.Errorf("write signed response: %v", err)
	}
}

func TestNewClientRejectsUnsafeOrigins(t *testing.T) {
	for _, origin := range []string{
		"",
		"http://example.com",
		"https://",
		"ftp://example.com",
		"https://user:pass@example.com",
		"https://example.com/?x=1",
	} {
		if _, err := NewClient(origin); err == nil {
			t.Fatalf("NewClient(%q) was accepted", origin)
		}
	}
	if _, err := NewClient("https://example.com"); err != nil {
		t.Fatalf("https origin rejected: %v", err)
	}
	if _, err := NewClient("http://127.0.0.1:1234"); err != nil {
		t.Fatalf("loopback http origin rejected: %v", err)
	}
}

func trustedRoot() *bool {
	v := true
	return &v
}

func verifiedResult(sha string) Result {
	return Result{
		Status: StatusVerified, SHA256: sha, Repository: "m4l3vich/capsulad",
		RepositoryID: "1454367395", Workflow: ".github/workflows/release-apps.yml",
		WorkflowRef: "refs/tags/apps-1", CommitSHA: strings.Repeat("b", 40),
		VerifiedAtUnixMS: 1, TrustedRootCurrent: trustedRoot(),
	}
}

func TestVerifyFirstPartySendsOnlyDigest(t *testing.T) {
	var body map[string]any
	key := testSigningKey(t)
	digest := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != VerifyPath {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if !validResponseNonce(r.Header.Get(NonceHeader)) {
			t.Errorf("request nonce = %q, want 32-byte base64url", r.Header.Get(NonceHeader))
		}
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			t.Error(err)
		}
		writeSignedResult(t, w, r, key, http.StatusOK, verifiedResult(digest))
	}))
	defer srv.Close()
	client := newSignedTestClient(t, srv.URL, key)
	res, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusVerified {
		t.Fatalf("status = %s", res.Status)
	}
	if res.Workflow != ".github/workflows/release-apps.yml" || res.WorkflowRef != "refs/tags/apps-1" {
		t.Fatalf("workflow=%q workflow_ref=%q", res.Workflow, res.WorkflowRef)
	}
	if res.TrustedRootCurrent == nil || !*res.TrustedRootCurrent {
		t.Fatal("trusted root not decoded")
	}
	if len(body) != 2 || body["kind"] != KindFirstPartyApp || body["sha256"] != digest {
		t.Fatalf("first-party body = %#v, want kind and sha256 only", body)
	}
}

func TestVerifyGitHubAttestationSendsEvidence(t *testing.T) {
	var body map[string]any
	key := testSigningKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &body)
		writeSignedResult(t, w, r, key, http.StatusOK, Result{Status: StatusNotFound, SHA256: strings.Repeat("c", 64)})
	}))
	defer srv.Close()
	client := newSignedTestClient(t, srv.URL, key)
	digest := strings.Repeat("c", 64)
	res, err := client.Verify(context.Background(), Request{
		Kind: KindGitHubAttestation, SHA256: digest, Repository: "owner/repo",
		Workflow: ".github/workflows/release.yml", Bundle: `{"verificationMaterial":{}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusNotFound {
		t.Fatalf("status = %s", res.Status)
	}
	if body["kind"] != KindGitHubAttestation || body["repository"] != "owner/repo" ||
		body["workflow"] != ".github/workflows/release.yml" || body["bundle"] != `{"verificationMaterial":{}}` {
		t.Fatalf("github body = %#v", body)
	}
}

func TestVerifyRequestValidation(t *testing.T) {
	client, err := NewClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	cases := []Request{
		{Kind: "other", SHA256: digest},
		{Kind: KindFirstPartyApp, SHA256: "short"},
		{Kind: KindFirstPartyApp, SHA256: strings.ToUpper(digest)},
		{Kind: KindFirstPartyApp, SHA256: digest, Repository: "owner/repo"},
		{Kind: KindGitHubAttestation, SHA256: digest},
		{Kind: KindGitHubAttestation, SHA256: digest, Repository: "not a repo", Bundle: "{}"},
	}
	for _, req := range cases {
		if _, err := client.Verify(context.Background(), req); err == nil {
			t.Fatalf("request %+v was accepted", req)
		}
	}
}

func TestVerifyResponseValidation(t *testing.T) {
	digest := strings.Repeat("a", 64)
	verifiedFields := func(mutate func(map[string]any)) map[string]any {
		m := map[string]any{
			"status": "verified", "sha256": digest, "repository": "o/r", "repository_id": "1454367395",
			"workflow": ".github/workflows/release.yml", "workflow_ref": "refs/heads/main",
			"commit_sha": strings.Repeat("b", 40), "verified_at_unix_ms": 1, "trusted_root_current": true,
		}
		if mutate != nil {
			mutate(m)
		}
		return m
	}
	cases := []struct {
		name            string
		code            int
		fields          map[string]any
		raw             func(nonce string) []byte
		unsigned        bool
		wantUnavailable bool
	}{
		{"server error is unavailable", http.StatusServiceUnavailable, nil, func(string) []byte {
			return []byte(`{"status":"unavailable","sha256":"` + digest + `"}`)
		}, true, true},
		{"bad request is an error", http.StatusBadRequest, map[string]any{"status": "invalid_request"}, nil, false, false},
		{"unknown status", http.StatusOK, map[string]any{"status": "maybe", "sha256": digest}, nil, false, false},
		{"digest mismatch", http.StatusOK, map[string]any{"status": "not_found", "sha256": strings.Repeat("b", 64)}, nil, false, false},
		{"verified missing repository", http.StatusOK, verifiedFields(func(m map[string]any) { delete(m, "repository") }), nil, false, false},
		{"verified missing workflow", http.StatusOK, verifiedFields(func(m map[string]any) { delete(m, "workflow") }), nil, false, false},
		{"verified missing workflow ref", http.StatusOK, verifiedFields(func(m map[string]any) { delete(m, "workflow_ref") }), nil, false, false},
		{"verified missing repository id", http.StatusOK, verifiedFields(func(m map[string]any) { delete(m, "repository_id") }), nil, false, false},
		{"verified malformed repository id", http.StatusOK, verifiedFields(func(m map[string]any) { m["repository_id"] = "abc" }), nil, false, false},
		{"verified missing timestamp", http.StatusOK, verifiedFields(func(m map[string]any) { delete(m, "verified_at_unix_ms") }), nil, false, false},
		{"verified stale trusted root", http.StatusOK, verifiedFields(func(m map[string]any) { m["trusted_root_current"] = false }), nil, false, false},
		{"verified with malformed commit", http.StatusOK, verifiedFields(func(m map[string]any) { m["commit_sha"] = "xyz" }), nil, false, false},
		{"trailing data", http.StatusOK, nil, func(nonce string) []byte {
			return []byte(`{"status":"not_found","sha256":"` + digest + `","nonce":"` + nonce + `"}{}`)
		}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := testSigningKey(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nonce := r.Header.Get(NonceHeader)
				if tc.fields != nil {
					writeSignedFields(t, w, r, key, tc.code, tc.fields)
					return
				}
				body := tc.raw(nonce)
				if tc.unsigned {
					w.WriteHeader(tc.code)
					_, _ = w.Write(body)
					return
				}
				if err := provenancetest.WriteSignedBody(w, key, tc.code, body); err != nil {
					t.Errorf("write signed response: %v", err)
				}
			}))
			defer srv.Close()
			client := newSignedTestClient(t, srv.URL, key)
			res, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest})
			if tc.wantUnavailable {
				if err != nil || res.Status != StatusUnavailable {
					t.Fatalf("res=%+v err=%v, want unavailable outcome", res, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("response accepted: %+v", res)
			}
		})
	}
}

func TestVerifyRejectsOffOriginRedirect(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect target was followed")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+VerifyPath, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	client, _ := NewClient(srv.URL)
	_, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: strings.Repeat("a", 64)})
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("off-origin redirect err = %v", err)
	}
}

func TestVerifyRejectsRequestThatEscapesPastBodyLimit(t *testing.T) {
	// A raw bundle under MaxBundleBytes can still exceed the encoded body limit
	// once JSON string escaping is applied; it must be refused locally.
	client, err := NewClient("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	bundle := strings.Repeat(`"`, 600<<10)
	if int64(len(bundle)) > MaxBundleBytes {
		t.Fatalf("test bundle %d exceeds raw cap %d", len(bundle), MaxBundleBytes)
	}
	_, err = client.Verify(context.Background(), Request{
		Kind: KindGitHubAttestation, SHA256: strings.Repeat("a", 64),
		Repository: "owner/repo", Bundle: bundle,
	})
	if err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("oversized encoded request err = %v, want ErrInvalidRequest", err)
	}
}

func TestVerifyDocumentedInvalidRequestOutcome(t *testing.T) {
	digest := strings.Repeat("a", 64)
	github := Request{Kind: KindGitHubAttestation, SHA256: digest, Repository: "owner/repo",
		Workflow: ".github/workflows/release.yml", Bundle: "{}"}
	for _, tc := range []struct {
		name        string
		req         Request
		payload     func(nonce string) string
		unsigned    bool
		wantInvalid bool
	}{
		{"third-party declaration rejected", github, func(nonce string) string {
			return `{"nonce":"` + nonce + `","status":"invalid_request","detail":"workflow is not accepted"}`
		}, false, true},
		{"first-party request is our contract drift", Request{Kind: KindFirstPartyApp, SHA256: digest}, func(nonce string) string {
			return `{"nonce":"` + nonce + `","status":"invalid_request","detail":"workflow is not accepted"}`
		}, false, false},
		{"third-party malformed 400 body", github, func(string) string { return "not json" }, false, false},
		{"third-party signed error replayed with another nonce", github, func(string) string {
			return `{"nonce":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","status":"invalid_request","detail":"workflow is not accepted"}`
		}, false, false},
		{"unsigned 400 detail is untrusted", github, func(string) string {
			return `{"status":"invalid_request","detail":"trusted only if signed"}`
		}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := testSigningKey(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := tc.payload(r.Header.Get(NonceHeader))
				if tc.unsigned {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, body)
					return
				}
				if err := provenancetest.WriteSignedBody(w, key, http.StatusBadRequest, []byte(body)); err != nil {
					t.Errorf("write signed response: %v", err)
				}
			}))
			defer srv.Close()
			client := newSignedTestClient(t, srv.URL, key)
			_, err := client.Verify(context.Background(), tc.req)
			if err == nil || errors.Is(err, ErrInvalidRequest) != tc.wantInvalid {
				t.Fatalf("err=%v, wantInvalid=%v", err, tc.wantInvalid)
			}
			if !tc.wantInvalid && errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("unrelated 400 became a declaration failure: %v", err)
			}
		})
	}
}

func TestVerifyRejectsUnauthenticatedResponses(t *testing.T) {
	digest := strings.Repeat("a", 64)
	verifiedBody := func(nonce string) []byte {
		m := map[string]any{
			"status": "verified", "sha256": digest, "repository": "m4l3vich/capsulad", "repository_id": "1454367395",
			"workflow": ".github/workflows/release-apps.yml", "workflow_ref": "refs/tags/apps-1",
			"commit_sha": strings.Repeat("b", 40), "verified_at_unix_ms": 1, "trusted_root_current": true,
		}
		if nonce != "" {
			m["nonce"] = nonce
		}
		body, _ := json.Marshal(m)
		return body
	}
	cases := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey)
	}{
		{"wrong key", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			body := verifiedBody(r.Header.Get(NonceHeader))
			_ = provenancetest.WriteSignedBody(w, wrong, http.StatusOK, body)
		}},
		{"tampered bytes", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			body := verifiedBody(r.Header.Get(NonceHeader))
			signature, err := provenancetest.Sign(key, body)
			if err != nil {
				t.Errorf("sign: %v", err)
				return
			}
			tampered := append([]byte(nil), body...)
			tampered[len(tampered)-2] ^= 0x01
			w.Header().Set(SignatureHeader, signature)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(tampered)
		}},
		{"missing header", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(verifiedBody(r.Header.Get(NonceHeader)))
		}},
		{"wrong nonce", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			if err := provenancetest.WriteSignedBody(w, key, http.StatusOK, verifiedBody("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")); err != nil {
				t.Errorf("write: %v", err)
			}
		}},
		{"omitted nonce", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			if err := provenancetest.WriteSignedBody(w, key, http.StatusOK, verifiedBody("")); err != nil {
				t.Errorf("write: %v", err)
			}
		}},
		{"repeated signature header", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			body := verifiedBody(r.Header.Get(NonceHeader))
			signature, err := provenancetest.Sign(key, body)
			if err != nil {
				t.Errorf("sign: %v", err)
				return
			}
			w.Header().Add(SignatureHeader, signature)
			w.Header().Add(SignatureHeader, signature)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}},
		{"comma-folded signature header", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			body := verifiedBody(r.Header.Get(NonceHeader))
			signature, err := provenancetest.Sign(key, body)
			if err != nil {
				t.Errorf("sign: %v", err)
				return
			}
			w.Header().Set(SignatureHeader, signature+","+signature)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}},
		{"oversized signature header", func(w http.ResponseWriter, r *http.Request, key, wrong *ecdsa.PrivateKey) {
			w.Header().Set(SignatureHeader, strings.Repeat("A", maxSignatureHeaderBytes+1))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(verifiedBody(r.Header.Get(NonceHeader)))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := testSigningKey(t)
			wrong := testSigningKey(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.handler(w, r, key, wrong)
			}))
			defer srv.Close()
			client := newSignedTestClient(t, srv.URL, key)
			res, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest})
			if err == nil {
				t.Fatalf("unauthenticated response accepted: %+v", res)
			}
			if res.Status == StatusVerified {
				t.Fatal("unauthenticated response produced a trusted verdict")
			}
		})
	}
}

func TestVerifyRejectsReplayedSignedResponse(t *testing.T) {
	digest := strings.Repeat("a", 64)
	key := testSigningKey(t)
	var firstBody []byte
	var firstOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := verifiedResultBody(t, digest, r)
		firstOnce.Do(func() {
			firstBody = append([]byte(nil), body...)
		})
		if err := provenancetest.WriteSignedBody(w, key, http.StatusOK, body); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer srv.Close()
	client := newSignedTestClient(t, srv.URL, key)
	if _, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest}); err != nil {
		t.Fatal(err)
	}
	// The server now replays the first signed body to a request with a new
	// nonce. The signature still verifies over those bytes, but freshness fails.
	replay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := provenancetest.WriteSignedBody(w, key, http.StatusOK, firstBody); err != nil {
			t.Errorf("write replay: %v", err)
		}
	}))
	defer replay.Close()
	replayClient := newSignedTestClient(t, replay.URL, key)
	if _, err := replayClient.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest}); err == nil {
		t.Fatal("replayed signed response was accepted")
	}
}

func TestVerifyLoopbackStillRequiresSignature(t *testing.T) {
	digest := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := verifiedResult(digest)
		res.Nonce = r.Header.Get(NonceHeader)
		body, _ := json.Marshal(res)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	// The production client uses the embedded pin; loopback must not skip the
	// authentication step even when the response is otherwise well formed.
	client, err := NewClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Verify(context.Background(), Request{Kind: KindFirstPartyApp, SHA256: digest}); err == nil {
		t.Fatal("loopback response without a signature was accepted")
	}
}

func TestValidateWorkflowGrammar(t *testing.T) {
	digest := strings.Repeat("a", 64)
	base := Request{Kind: KindGitHubAttestation, SHA256: digest, Repository: "owner/repo", Bundle: "{}"}
	for _, workflow := range []string{
		"",
		".github/workflows/release.yml",
		".github/workflows/release.yaml@refs/tags/v1.2.3",
		".github/workflows/deploy.yml@refs/heads/main",
	} {
		req := base
		req.Workflow = workflow
		if err := validateRequest(req); err != nil {
			t.Fatalf("workflow %q rejected: %v", workflow, err)
		}
	}
	for _, workflow := range []string{
		"release.yml",
		".github/workflows/release.yml@main",
		".github/workflows/release.yml@refs/pull/1",
		".github/workflows/../release.yml",
		"https://github.com/o/r/.github/workflows/release.yml",
	} {
		req := base
		req.Workflow = workflow
		if err := validateRequest(req); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("workflow %q = %v, want ErrInvalidRequest", workflow, err)
		}
	}
}
