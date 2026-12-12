package webui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"capsulad/internal/artifact"
)

// The browser package routes are the only way an administrator installs or
// removes an application without a shell. These tests pin the error mapping
// (a daemon refusal stays a client-visible 4xx with the daemon's own text,
// while an unexpected failure never reflects host detail), transport size
// bounds, and package removal.

func TestAppInstallErrorMapping(t *testing.T) {
	cases := []struct {
		name         string
		installErr   error
		wantStatus   int
		wantSubstr   string
		forbidSubstr []string
		forbidCode   bool
	}{
		{
			name: "running app conflict",
			installErr: status.Error(codes.FailedPrecondition,
				"app org.example.player is running (run run-2); stop it before replacing the package"),
			wantStatus: http.StatusConflict,
			wantSubstr: "is running",
			forbidCode: true,
		},
		{
			name:         "unexpected internal failure",
			installErr:   errors.New("stage package: mkdir /data/apps/.upload-1: no space left on device"),
			wantStatus:   http.StatusInternalServerError,
			forbidSubstr: []string{"/data", "mkdir"},
		},
		{
			name:       "admission busy",
			installErr: status.Error(codes.ResourceExhausted, "another package is being installed; try again when it finishes"),
			wantStatus: http.StatusTooManyRequests,
			wantSubstr: "another package is being installed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			c := env.client(t)
			loginSession(t, env, c)
			token := csrfToken(t, c, env.ts.URL)

			env.back.mu.Lock()
			env.back.installErr = tc.installErr
			env.back.mu.Unlock()

			code, body := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps",
				strings.NewReader("archive"), "application/gzip", map[string]string{"X-Capsulad-CSRF": token})
			if code != tc.wantStatus {
				t.Fatalf("status = %d %v, want %d", code, body, tc.wantStatus)
			}
			message, _ := body["error"].(string)
			if tc.wantSubstr != "" && !strings.Contains(message, tc.wantSubstr) {
				t.Fatalf("error = %q, want substring %q", message, tc.wantSubstr)
			}
			for _, forbid := range tc.forbidSubstr {
				if strings.Contains(message, forbid) {
					t.Fatalf("error = %q, must not contain %q", message, forbid)
				}
			}
			if tc.forbidCode {
				if _, present := body["code"]; present {
					t.Fatalf("ordinary conflict carried a provenance code: %v", body)
				}
			}
		})
	}
}

func TestAppInstallRejectsArchiveOverTheTransportBound(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	csrf := csrfCookie(t, c, env.ts.URL)

	// The route refuses a declared upload larger than the archive bound before
	// reading anything, so an oversized body is never streamed to the device.
	req := httptest.NewRequest(http.MethodPost, "/api/apps", strings.NewReader("archive"))
	req.ContentLength = artifact.MaxArchiveBytes + 1
	req.Header.Set("Content-Type", "application/gzip")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Capsulad-CSRF", csrf)
	// The session and CSRF cookies are both required: the middleware compares
	// the header with the request's CSRF cookie.
	u, err := url.Parse(env.ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range c.Jar.Cookies(u) {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized install = %d %s, want 413", rec.Code, rec.Body.String())
	}
	env.back.mu.Lock()
	received := len(env.back.installedArchive)
	env.back.mu.Unlock()
	if received != 0 {
		t.Fatalf("daemon received %d archive bytes, want none", received)
	}
}

func TestAppRemoveAddressesOneApp(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	token := csrfToken(t, c, env.ts.URL)

	code, body := rawRequest(t, c, http.MethodDelete, env.ts.URL+"/api/apps/org.example.player", nil, "",
		map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusOK {
		t.Fatalf("remove = %d %v, want 200", code, body)
	}
	if got := body["app_id"]; got != "org.example.player" {
		t.Fatalf("app_id = %v, want org.example.player", got)
	}
	env.back.mu.Lock()
	calls := append([]string(nil), env.back.uninstallCalls...)
	env.back.mu.Unlock()
	if len(calls) != 1 || calls[0] != "org.example.player" {
		t.Fatalf("uninstall calls = %v, want exactly org.example.player", calls)
	}

	env.back.mu.Lock()
	env.back.uninstallErr = status.Error(codes.FailedPrecondition, "app org.example.player is running (run run-2); stop it before removing")
	env.back.mu.Unlock()
	code, body = rawRequest(t, c, http.MethodDelete, env.ts.URL+"/api/apps/org.example.player", nil, "",
		map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusConflict {
		t.Fatalf("running-app remove = %d %v, want 409", code, body)
	}
}

// csrfCookie returns the CSRF cookie value the session middleware issued, so a
// test can build a request outside the browser's cookie jar.
func csrfCookie(t *testing.T, c *http.Client, target string) string {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range c.Jar.Cookies(u) {
		if cookie.Name == "capsulad_csrf" {
			return cookie.Value
		}
	}
	t.Fatal("no CSRF cookie in the jar")
	return ""
}
