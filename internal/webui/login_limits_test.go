package webui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoginLimiterAdmitsOneDerivation(t *testing.T) {
	l := newLoginLimiter()
	first, retry, ok := l.Begin("10.0.0.1")
	if !ok || retry != 0 {
		t.Fatalf("first admission = ok %v retry %v", ok, retry)
	}
	if _, retry, ok := l.Begin("10.0.0.2"); ok || retry <= 0 {
		t.Fatalf("second admission = ok %v retry %v, want busy refusal", ok, retry)
	}
	l.Finish(first, authNeutral)
	if _, _, ok := l.Begin("10.0.0.2"); !ok {
		t.Fatal("slot was not released")
	}
}

func TestLoginLimiterPerSourceRecovery(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }

	for i := range authPerSourceThreshold {
		ticket, _, ok := l.Begin("10.0.0.1")
		if !ok {
			t.Fatalf("attempt %d refused early", i+1)
		}
		l.Finish(ticket, authRejected)
	}
	_, retry, ok := l.Begin("10.0.0.1")
	if ok {
		t.Fatal("source admitted after the failure budget was spent")
	}
	if retry < authPerSourceBaseDelay-time.Second || retry > authPerSourceBaseDelay {
		t.Fatalf("retry = %v, want about %v", retry, authPerSourceBaseDelay)
	}

	now = now.Add(authPerSourceBaseDelay + time.Second)
	ticket, _, ok := l.Begin("10.0.0.1")
	if !ok {
		t.Fatal("source did not recover after the pause expired")
	}
	l.Finish(ticket, authRejected)
	if _, _, ok := l.Begin("10.0.0.1"); !ok {
		t.Fatal("recovered source was refused before a fresh full budget")
	}
}

func TestLoginLimiterSuccessClearsSource(t *testing.T) {
	l := newLoginLimiter()
	for i := range authPerSourceThreshold - 1 {
		ticket, _, ok := l.Begin("10.0.0.1")
		if !ok {
			t.Fatalf("attempt %d refused early", i+1)
		}
		l.Finish(ticket, authRejected)
	}
	ticket, _, ok := l.Begin("10.0.0.1")
	if !ok {
		t.Fatal("source refused before threshold")
	}
	l.Finish(ticket, authAccepted)

	for i := range authPerSourceThreshold - 1 {
		ticket, _, ok := l.Begin("10.0.0.1")
		if !ok {
			t.Fatalf("attempt %d after success refused early", i+1)
		}
		l.Finish(ticket, authRejected)
	}
	if _, _, ok := l.Begin("10.0.0.1"); !ok {
		t.Fatal("success did not reset the source budget")
	}
}

func TestLoginLimiterSharedBudget(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }
	l.perSourceThreshold = 1000
	l.globalBudget = 3

	for i := range l.globalBudget {
		key := fmt.Sprintf("10.0.0.%d", i)
		ticket, _, ok := l.Begin(key)
		if !ok {
			t.Fatalf("attempt %d refused early", i+1)
		}
		l.Finish(ticket, authRejected)
	}
	_, retry, ok := l.Begin("10.0.0.99")
	if ok {
		t.Fatal("a fresh source bypassed the shared budget")
	}
	if retry <= 0 || retry > authGlobalWindow {
		t.Fatalf("shared retry = %v, want within %v", retry, authGlobalWindow)
	}

	now = now.Add(authGlobalWindow + time.Second)
	if _, _, ok := l.Begin("10.0.0.99"); !ok {
		t.Fatal("shared budget did not recover after its window")
	}
}

func TestLoginLimiterStateIsBoundedAndExpires(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }
	l.maxSources = 2
	l.sourceRetention = 30 * time.Second

	for i := range l.maxSources {
		key := fmt.Sprintf("10.0.0.%d", i)
		ticket, _, ok := l.Begin(key)
		if !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
		l.Finish(ticket, authRejected)
	}
	if _, retry, ok := l.Begin("10.0.0.99"); ok || retry <= 0 {
		t.Fatalf("full table admission: ok=%v retry=%v", ok, retry)
	}
	if len(l.entries) != l.maxSources || l.entries["10.0.0.0"].failures != 1 {
		t.Fatalf("failure state lost at cap: %v", l.entries)
	}
	now = now.Add(authSourceSweepInterval + time.Second)
	ticket, _, ok := l.Begin("10.0.0.99")
	if !ok {
		t.Fatal("fresh source refused after expiry")
	}
	l.Finish(ticket, authNeutral)
	if len(l.entries) != 0 {
		t.Fatalf("neutral attempt retained source state: %d entries", len(l.entries))
	}
}

func TestThrottledAndBusyAdmissionsDeferSourceSweep(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := newLoginLimiter()
	l.now = func() time.Time { return now }
	l.perSourceThreshold = 1
	ticket, _, ok := l.Begin("blocked")
	if !ok {
		t.Fatal("initial admission refused")
	}
	l.Finish(ticket, authRejected)
	nextSweep := l.nextSweep
	now = now.Add(authSourceSweepInterval + time.Second)
	// Keep the source block active while the sweep is due.
	l.entries["blocked"].blockedUntil = now.Add(time.Minute)
	if _, _, ok := l.Begin("blocked"); ok {
		t.Fatal("blocked source admitted")
	}
	if !l.nextSweep.Equal(nextSweep) {
		t.Fatal("throttled request swept source table")
	}
	l.globalBudget = 1
	l.global = []time.Time{now}
	if _, _, ok := l.Begin("other"); ok {
		t.Fatal("globally throttled request admitted")
	}
	if !l.nextSweep.Equal(nextSweep) {
		t.Fatal("globally throttled request swept source table")
	}
	l.inflight = 1
	if _, _, ok := l.Begin("other"); ok {
		t.Fatal("busy gate admitted request")
	}
	if !l.nextSweep.Equal(nextSweep) {
		t.Fatal("busy request swept source table")
	}
}

func TestAuthRejectsOversizedBody(t *testing.T) {
	for _, tc := range []struct {
		name          string
		path          string
		contentType   string
		body          string
		streamed      bool
		authenticated bool
	}{
		{"login-json", "/api/login", "application/json", `{"password":"` + strings.Repeat("x", maxLoginBodyBytes) + `"}`, false, false},
		{"login-form", "/api/login", "application/x-www-form-urlencoded", "password=" + strings.Repeat("x", maxLoginBodyBytes), false, false},
		{"change-json", "/api/password", "application/json", `{"current":"` + strings.Repeat("x", maxChangePasswordBodyBytes) + `","next":"abcdefgh","confirm":"abcdefgh"}`, false, true},
		{"login-streamed", "/api/login", "application/json", `{"password":"correct horse battery"}` + strings.Repeat(" ", maxLoginBodyBytes), true, false},
		{"change-streamed", "/api/password", "application/json", `{"current":"correct horse battery","next":"new password","confirm":"new password"}` + strings.Repeat(" ", maxChangePasswordBodyBytes), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			client := env.client(t)
			if tc.authenticated {
				loginSession(t, env, client)
			}
			csrf := csrfToken(t, client, env.ts.URL)
			var bodyReader io.Reader = strings.NewReader(tc.body)
			if tc.streamed {
				bodyReader = io.NopCloser(bodyReader)
			}
			req, err := http.NewRequest(http.MethodPost, env.ts.URL+tc.path, bodyReader)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("X-Capsulad-CSRF", csrf)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413", resp.StatusCode)
			}
			if !env.store.VerifyPassword("correct horse battery") {
				t.Fatal("oversized request changed password")
			}
			_, session, _ := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/session", nil, nil)
			if session["authenticated"] != tc.authenticated {
				t.Fatalf("unexpected session state: %v", session)
			}
		})
	}
}

func TestLoginRejectsStreamedMultipart(t *testing.T) {
	env := newTestEnv(t)
	client := env.client(t)
	csrf := csrfToken(t, client, env.ts.URL)
	body := "--boundary\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\n" +
		"correct horse battery\r\n--boundary--\r\n" + strings.Repeat("x", maxLoginBodyBytes)
	req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/login", io.NopCloser(strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
	req.Header.Set("X-Capsulad-CSRF", csrf)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("multipart login status = %d, want 400", resp.StatusCode)
	}
	_, session, _ := doJSON(t, client, http.MethodGet, env.ts.URL+"/api/session", nil, nil)
	if session["authenticated"] != false {
		t.Fatalf("multipart request created a session: %v", session)
	}
}

func TestBeginAuthSkipsCanceledRequest(t *testing.T) {
	s := &Server{limiter: newLoginLimiter()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest(http.MethodPost, "/api/login", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	if _, ok := s.beginAuth(w, r); ok {
		t.Fatal("canceled request was admitted")
	}
	if s.getLimiter().inflight != 0 {
		t.Fatalf("inflight = %d after canceled request", s.getLimiter().inflight)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("canceled request wrote a body: %q", w.Body.String())
	}
}

func TestWriteAuthThrottledSetsRetryAfter(t *testing.T) {
	w := httptest.NewRecorder()
	writeAuthThrottled(w, 1500*time.Millisecond)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"retry_after":2`) || !strings.Contains(body, "try again") {
		t.Fatalf("body = %s", body)
	}
}

func escapeJSONASCII(s string) string {
	var b strings.Builder
	for _, r := range s {
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

func TestEscapedMaximumPasswordFieldsAreAccepted(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)

	change := func(current, next, confirm string) (int, map[string]any) {
		t.Helper()
		token := csrfToken(t, c, env.ts.URL)
		body := `{"current":"` + current + `","next":"` + next + `","confirm":"` + confirm + `"}`
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/password", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Capsulad-CSRF", token)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	maxA := strings.Repeat("A", 1024)
	maxB := strings.Repeat("B", 1024)
	escA := strings.Repeat(`\u0041`, 1024)
	escB := strings.Repeat(`\u0042`, 1024)

	code, body := change(escapeJSONASCII("correct horse battery"), escA, escA)
	if code != http.StatusOK {
		t.Fatalf("escaped change over the old 8 KiB cap = %d %v", code, body)
	}
	if !env.store.VerifyPassword(maxA) {
		t.Fatal("escaped maximum password was not stored")
	}

	threeMaxFields := len(`{"current":"","next":"","confirm":""}`) + 3*len(escA)
	if threeMaxFields <= maxLoginBodyBytes || threeMaxFields >= maxChangePasswordBodyBytes {
		t.Fatalf("escaped three-field body = %d bytes, outside the supported range", threeMaxFields)
	}
	code, body = change(escA, escB, escB)
	if code != http.StatusOK {
		t.Fatalf("escaped change with three maximum fields = %d %v", code, body)
	}
	if !env.store.VerifyPassword(maxB) {
		t.Fatal("second escaped maximum password was not stored")
	}

	loginBody := `{"password":"` + escB + `"}`
	if len(loginBody) >= maxLoginBodyBytes {
		t.Fatalf("escaped login body = %d bytes, at or above the login cap", len(loginBody))
	}
	req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/login", strings.NewReader(loginBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Capsulad-CSRF", csrfToken(t, c, env.ts.URL))
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	loginResp := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&loginResp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("escaped maximum login = %d %v", resp.StatusCode, loginResp)
	}
}

func TestLoginAcceptsFormBody(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	token := csrfToken(t, c, env.ts.URL)

	form := "password=correct+horse+battery&next=%2Foverview&csrf=" + token
	req, err := http.NewRequest(http.MethodPost, env.ts.URL+"/api/login", strings.NewReader(form))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusOK || body["next"] != "/overview" {
		t.Fatalf("form login = %d %v", resp.StatusCode, body)
	}
}

func TestLoginThrottleReturnsRetryAfter(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	env.srv.getLimiter().perSourceThreshold = 1

	token := csrfToken(t, c, env.ts.URL)
	code, body, _ := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/login",
		map[string]string{"password": "wrong password"},
		map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusUnauthorized {
		t.Fatalf("first failure = %d %v, want 401", code, body)
	}

	token = csrfToken(t, c, env.ts.URL)
	code, body, headers := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/login",
		map[string]string{"password": "correct horse battery"},
		map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusTooManyRequests {
		t.Fatalf("throttled login = %d %v, want 429", code, body)
	}
	if retry := headers.Get("Retry-After"); retry == "" || retry == "0" {
		t.Fatalf("Retry-After = %q", retry)
	}
	if _, session, _ := doJSON(t, c, http.MethodGet, env.ts.URL+"/api/session", nil, nil); session["authenticated"] != false {
		t.Fatalf("throttled login created a session: %v", session)
	}
}

func TestChangePasswordWrongCurrentIsThrottled(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(t)
	loginSession(t, env, c)
	env.srv.getLimiter().perSourceThreshold = 2

	for i := range 2 {
		token := csrfToken(t, c, env.ts.URL)
		code, body, _ := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/password",
			map[string]string{"current": "wrong password", "next": "abcdefgh", "confirm": "abcdefgh"},
			map[string]string{"X-Capsulad-CSRF": token})
		if code != http.StatusForbidden {
			t.Fatalf("attempt %d = %d %v, want 403", i+1, code, body)
		}
	}

	token := csrfToken(t, c, env.ts.URL)
	code, body, headers := doJSON(t, c, http.MethodPost, env.ts.URL+"/api/password",
		map[string]string{"current": "correct horse battery", "next": "abcdefgh", "confirm": "abcdefgh"},
		map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusTooManyRequests {
		t.Fatalf("correct current after failures = %d %v, want 429", code, body)
	}
	if retry := headers.Get("Retry-After"); retry == "" || retry == "0" {
		t.Fatalf("Retry-After = %q", retry)
	}
	if !env.store.VerifyPassword("correct horse battery") {
		t.Fatal("throttled change altered the stored password")
	}
}
