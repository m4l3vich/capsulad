package firstparty

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}
}
func fixtureClient(t *testing.T, artifact string) *Client {
	t.Helper()
	sum := sha256.Sum256([]byte(artifact))
	core := fmt.Sprintf(`{"schema":1,"version":"1.2.0","firmwares":{"mini-rockchip-stock":{"label":"Mini","bundle":{"path":"bundle.tar.gz","size":%d,"sha256":"%x"},"apps":[]}}}`, len(artifact), sum)
	apps := fmt.Sprintf(`{"schema":1,"version":"20261123","core":"1.0.0","firmwares":{"mini-rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"gnu__airplay.tar.gz","size":%d,"sha256":"%x"}]}}}`, len(artifact), sum)
	meta := `{"schema":1,"apps":{"org.capsulad.airplay":{"name":"AirPlay 2 receiver","description":"Receiver"}}}`
	return NewClientWithTransport(fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "github.com" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/release.json"):
			return response(r, 200, core), nil
		case strings.HasSuffix(r.URL.Path, "/apps-meta.json"):
			return response(r, 200, meta), nil
		case strings.HasSuffix(r.URL.Path, "/apps.json"):
			return response(r, 200, apps), nil
		default:
			return response(r, 200, artifact), nil
		}
	}))
}
func TestOffersAndVerifiedDownloads(t *testing.T) {
	ctx := context.Background()
	c := fixtureClient(t, "bundle")
	offer, err := c.Core(ctx, "mini-rockchip-stock", "1.1.0")
	if err != nil || !offer.Available || offer.Latest != "1.2.0" {
		t.Fatalf("offer %+v: %v", offer, err)
	}
	var out bytes.Buffer
	if err := c.Download(ctx, offer.File, &out); err != nil || out.String() != "bundle" {
		t.Fatalf("download %q: %v", out.String(), err)
	}
	offer, err = c.Core(ctx, "mini-rockchip-stock", "1.3.0")
	if err != nil || offer.Available {
		t.Fatalf("downgrade offer %+v: %v", offer, err)
	}
	if _, err := c.Core(ctx, "fat-rockchip-stock", "1.0.0"); err == nil {
		t.Fatal("missing firmware accepted")
	}
	if _, err := c.Core(ctx, "mini-rockchip-stock", "dev"); err == nil {
		t.Fatal("unknown current version accepted")
	}
	apps, err := c.Apps(ctx, "mini-rockchip-stock", "1.0.0")
	if err != nil || len(apps) != 1 || apps[0].ID != "org.capsulad.airplay" || apps[0].Name != "AirPlay 2 receiver" {
		t.Fatalf("apps %+v: %v", apps, err)
	}
	out.Reset()
	if err := c.Download(ctx, apps[0].File, &out); err != nil || out.String() != "bundle" {
		t.Fatalf("app download %q: %v", out.String(), err)
	}
	if _, err := c.Apps(ctx, "mini-rockchip-stock", "0.9.0"); err == nil {
		t.Fatal("incompatible core accepted")
	}
	if err := c.Download(ctx, PinnedFile{}, &out); err == nil {
		t.Fatal("unselected artifact accepted")
	}
}
func TestAppsMetadataIsAdvisory(t *testing.T) {
	apps := fmt.Sprintf(`{"schema":1,"version":"20261123","core":"1.0.0","firmwares":{"mini-rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"gnu__airplay.tar.gz","size":%d,"sha256":"%s"}]}}}`, len("bundle"), strings.Repeat("0", 64))
	c := NewClientWithTransport(fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/apps.json") {
			return response(r, 200, apps), nil
		}
		return response(r, 404, "missing"), nil
	}))
	offers, err := c.Apps(context.Background(), "mini-rockchip-stock", "1.0.0")
	if err != nil || len(offers) != 1 || offers[0].Name != "" {
		t.Fatalf("offers %+v: %v", offers, err)
	}
}

func TestReleasePlatformIdentifiers(t *testing.T) {
	for _, tc := range []struct{ platform, slug string }{
		{"CAPSULA_MINI_ROCKCHIP_STOCK", "mini-rockchip-stock"},
		{"FAT_ROCKCHIP_STOCK", "fat-rockchip-stock"},
		{"CAPSULA_MINI_AMLOGIC_STOCK", "mini-amlogic-stock"},
		{"CAPSULA_MINI_AMLOGIC_ALPINE", "mini-amlogic-alpine"},
	} {
		got, err := releasePlatform(tc.platform)
		if err != nil || got != tc.slug {
			t.Fatalf("%s: got %q, %v", tc.platform, got, err)
		}
	}
	c := fixtureClient(t, "bundle")
	if offers, err := c.Apps(context.Background(), "CAPSULA_MINI_ROCKCHIP_STOCK", "1.0.0"); err != nil || len(offers) != 1 {
		t.Fatalf("daemon platform apps: %+v, %v", offers, err)
	}
	if offer, err := c.Core(context.Background(), "CAPSULA_MINI_ROCKCHIP_STOCK", "1.0.0"); err != nil || !offer.Available {
		t.Fatalf("daemon platform core: %+v, %v", offer, err)
	}
}
func TestDownloadRejectsChangedBytesAndRedirect(t *testing.T) {
	ctx := context.Background()
	c := fixtureClient(t, "bundle")
	offer, err := c.Core(ctx, "mini-rockchip-stock", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	c.client.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) { return response(r, 200, "tamper"), nil })
	if err := c.Download(ctx, offer.File, io.Discard); err == nil {
		t.Fatal("changed bytes accepted")
	}
	c.client.Transport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		resp := response(r, 302, "")
		resp.Header.Set("Location", "https://evil.example/file")
		return resp, nil
	})
	if err := c.Download(ctx, offer.File, io.Discard); err == nil {
		t.Fatal("untrusted redirect accepted")
	}
}
func TestManifestValidationAndVersions(t *testing.T) {
	if _, err := ParseApps([]byte(`{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"apps":[]}},"extra":1}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	if _, err := ParseAppsMeta([]byte(`{"schema":2,"apps":{}}`)); err == nil {
		t.Fatal("unsupported metadata schema accepted")
	}
	if _, err := ParseAppsMeta([]byte(`{"schema":1,"apps":{"org.capsulad.airplay":{"name":""}}}`)); err == nil {
		t.Fatal("metadata without a name accepted")
	}
	if _, err := ParseAppsMeta([]byte(`{"schema":1,"apps":{"org.capsulad.airplay":{"name":"AirPlay","extra":1}}}`)); err == nil {
		t.Fatal("unknown metadata field accepted")
	}
	for _, p := range []string{"../bundle", "%2e%2e/bundle", "/bundle", "a?b", "a\\b"} {
		if err := checkFile(File{p, 1, strings.Repeat("0", 64)}, BundleLimit); err == nil {
			t.Errorf("unsafe path %q accepted", p)
		}
	}
	for _, v := range []string{"dev", "1", "1.0", "1.0.0-01"} {
		if _, err := CompareVersions(v, "1.0.0"); err == nil {
			t.Errorf("invalid version %q accepted", v)
		}
	}
	if cmp, err := CompareVersions("1.0.0-rc.1", "1.0.0"); err != nil || cmp >= 0 {
		t.Fatalf("prerelease: %d %v", cmp, err)
	}
}
