package webui

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	frameworkv1 "capsulad/gen/go/capsulad/framework/v1"
	"capsulad/internal/firstparty"
)

func TestCatalogInstallRejectsUntrustedInputs(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"id":"org.capsulad.airplay","version":"1.0.0","url":"https://example.com/app"}`,
		`{"id":"org.capsulad.airplay","version":"1.0.0"} {}`,
	} {
		t.Run(body, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/apps/catalog", strings.NewReader(body))
			w := httptest.NewRecorder()
			(&Server{}).installCatalogApp(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
		})
	}
}

type catalogTransport func(*http.Request) (*http.Response, error)

func (f catalogTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCatalogAuthenticatedInstall(t *testing.T) {
	env := newTestEnv(t)
	env.srv.Platform = "CAPSULA_MINI_ROCKCHIP_STOCK"
	archive := "official package bytes"
	sum := sha256.Sum256([]byte(archive))
	manifest := fmt.Sprintf(`{"schema":1,"version":"1","core":"0.0.1","firmwares":{"mini-rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"airplay.tar.gz","size":%d,"sha256":"%x"}]}}}`, len(archive), sum)
	meta := `{"schema":1,"apps":{"org.capsulad.airplay":{"name":"AirPlay 2 receiver"}}}`
	env.srv.catalogClient = firstparty.NewClientWithTransport(catalogTransport(func(r *http.Request) (*http.Response, error) {
		body := archive
		switch {
		case strings.HasSuffix(r.URL.Path, "/apps-meta.json"):
			body = meta
		case strings.HasSuffix(r.URL.Path, "/apps.json"):
			body = manifest
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
	}))
	called := false
	var lastConfirmed string
	env.srv.InstallOfficial = func(_ context.Context, r io.Reader, id, version, confirmed string) (*frameworkv1.InstallApplicationResult, error) {
		data, err := io.ReadAll(r)
		if err != nil || string(data) != archive || id != "org.capsulad.airplay" || version != "1.1.0" {
			t.Errorf("installation: %q %q %q: %v", data, id, version, err)
		}
		called, lastConfirmed = true, confirmed
		return &frameworkv1.InstallApplicationResult{}, nil
	}
	c := env.client(t)
	body := fmt.Sprintf(`{"id":"org.capsulad.airplay","version":"1.1.0","token":"%x"}`, sum)
	code, _ := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps/catalog", strings.NewReader(body), "application/json", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", code)
	}
	loginSession(t, env, c)
	code, _ = rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps/catalog", strings.NewReader(body), "application/json", nil)
	if code != http.StatusForbidden {
		t.Fatalf("missing CSRF status = %d", code)
	}
	token := csrfToken(t, c, env.ts.URL)
	resp, err := c.Get(env.ts.URL + "/api/apps/catalog")
	if err != nil {
		t.Fatal(err)
	}
	var offers []struct {
		Token string `json:"token"`
		Name  string `json:"name"`
	}
	err = json.NewDecoder(resp.Body).Decode(&offers)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || err != nil || len(offers) != 1 || offers[0].Token != fmt.Sprintf("%x", sum) || offers[0].Name != "AirPlay 2 receiver" {
		t.Fatalf("catalog status = %d, offers = %+v, error = %v", resp.StatusCode, offers, err)
	}
	body = fmt.Sprintf(`{"id":"org.capsulad.airplay","version":"1.1.0","token":%q}`, offers[0].Token)
	code, result := rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps/catalog", strings.NewReader(body), "application/json", map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusOK || !called || lastConfirmed != "" {
		t.Fatalf("install status = %d, result = %v, called = %v, confirmed = %q", code, result, called, lastConfirmed)
	}
	called = false
	confirmedBody := fmt.Sprintf(`{"id":"org.capsulad.airplay","version":"1.1.0","token":%q,"confirmed_unattested_sha256":%q}`,
		offers[0].Token, testUnattestedSHA)
	code, result = rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps/catalog", strings.NewReader(confirmedBody), "application/json", map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusOK || !called || lastConfirmed != testUnattestedSHA {
		t.Fatalf("confirmed catalog install = %d %v, called=%v confirmed=%q", code, result, called, lastConfirmed)
	}
	called = false
	newSum := sha256.Sum256([]byte("replacement package"))
	manifest = strings.Replace(manifest, fmt.Sprintf("%x", sum), fmt.Sprintf("%x", newSum), 1)
	code, result = rawRequest(t, c, http.MethodPost, env.ts.URL+"/api/apps/catalog", strings.NewReader(body), "application/json", map[string]string{"X-Capsulad-CSRF": token})
	if code != http.StatusConflict || called {
		t.Fatalf("changed offer status = %d, result = %v, called = %v", code, result, called)
	}
}

func TestCatalogFixtureServesLocalChannel(t *testing.T) {
	dir := t.TempDir()
	apps := `{"schema":1,"version":"1","core":"0.0.1","firmwares":{"mini-rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"airplay.tar.gz","size":1,"sha256":"` + strings.Repeat("0", 64) + `"}]}}}`
	meta := `{"schema":1,"apps":{"org.capsulad.airplay":{"name":"AirPlay 2 receiver"}}}`
	if err := os.WriteFile(filepath.Join(dir, "apps.json"), []byte(apps), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apps-meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{Platform: "simulator", CatalogFixtureDir: dir, CatalogPlatform: "mini-rockchip-stock"}
	w := httptest.NewRecorder()
	s.appCatalog(w, httptest.NewRequest(http.MethodGet, "/api/apps/catalog", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var offers []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &offers); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(offers) != 1 || offers[0].ID != "org.capsulad.airplay" || offers[0].Name != "AirPlay 2 receiver" {
		t.Fatalf("status = %d, offers = %+v, body = %s", w.Code, offers, w.Body.String())
	}
}

func TestCatalogUnsupportedDevice(t *testing.T) {
	s := &Server{Platform: "simulator"}
	w := httptest.NewRecorder()
	s.appCatalog(w, httptest.NewRequest(http.MethodGet, "/api/apps/catalog", nil))
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "not available for this device") {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
}
