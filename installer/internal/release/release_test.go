package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// writeArtifact creates deterministic bytes and returns the file plus its
// manifest entry. The path is relative to a release root.
func writeArtifact(t *testing.T, dir, rel string, data []byte) File {
	t.Helper()
	name := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return File{Path: rel, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
}

func marshalManifest(m *Manifest) ([]byte, error) {
	return json.Marshal(m)
}

// writeAppArtifact writes a minimal but valid app package: a gzipped tar with
// a root manifest.toml, which is what staging extracts presentation data from.
func writeAppArtifact(t *testing.T, dir, rel, id, name, description string) File {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte(fmt.Sprintf("id = %q\nname = %q\ndescription = %q\n", id, name, description))
	hdr := &tar.Header{Name: "manifest.toml", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return writeArtifact(t, dir, rel, buf.Bytes())
}

func TestManifestParseAndValidate(t *testing.T) {
	sum := hex.EncodeToString(make([]byte, 32))
	data := []byte(`{
		"schema": 1,
		"version": "1.2.3",
		"firmwares": {
			"mini-rockchip-stock": {
				"label": "stock",
				"bundle": {"path":"mini-rockchip-stock/deploy-bundle.tar.gz","size":10,"sha256":"` + sum + `"},
				"apps": [{"id":"org.capsulad.simon","version":"0.1.0","path":"mini-rockchip-stock/apps/org.capsulad.simon-0.1.0.tar.gz","size":4,"sha256":"` + sum + `"}]
			}
		}
	}`)
	m, err := Load(data)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if m.Version != "1.2.3" {
		t.Fatalf("version = %q", m.Version)
	}
	if _, err := m.App("mini-rockchip-stock", "org.capsulad.simon"); err != nil {
		t.Fatalf("App: %v", err)
	}
	if _, err := m.App("mini-amlogic-alpine", "org.capsulad.simon"); err == nil {
		t.Fatal("expected a missing platform error")
	}
}

func TestManifestRejectsUnsafePathsAndSchema(t *testing.T) {
	sum := hex.EncodeToString(make([]byte, 32))
	for name, doc := range map[string]string{
		"traversal": `{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"bundle":{"path":"../x.tar.gz","size":1,"sha256":"` + sum + `"},"apps":[]}}}`,
		"absolute":  `{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"bundle":{"path":"/x.tar.gz","size":1,"sha256":"` + sum + `"},"apps":[]}}}`,
		"schema":    `{"schema":2,"version":"1","firmwares":{}}`,
		"hash":      `{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"bundle":{"path":"x.tar.gz","size":1,"sha256":"nope"},"apps":[]}}}`,
	} {
		if _, err := Load([]byte(doc)); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func TestDiscoverLocalAndProvider(t *testing.T) {
	root := t.TempDir()
	bundleData := []byte("bundle-bytes")
	writeArtifact(t, root, "mini-rockchip-stock/deploy-bundle.tar.gz", bundleData)
	appData := []byte("app-bytes")
	writeArtifact(t, root, "mini-rockchip-stock/apps/org.capsulad.simon-0.1.0.tar.gz", appData)
	writeArtifact(t, root, "mini-amlogic-alpine/deploy-bundle.tar.gz", []byte("alpine"))
	writeArtifact(t, root, "mini-amlogic-alpine/apps/org.capsulad.pa-2.0.0.tar.gz", []byte("pa"))

	m, err := LoadDir(root)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if m.Version != "local" {
		t.Fatalf("version = %q", m.Version)
	}
	p, err := m.For("mini-rockchip-stock")
	if err != nil {
		t.Fatal(err)
	}
	if p.Bundle.Size != int64(len(bundleData)) {
		t.Fatalf("bundle size = %d", p.Bundle.Size)
	}
	if len(p.Apps) != 1 || p.Apps[0].ID != "org.capsulad.simon" || p.Apps[0].Version != "0.1.0" {
		t.Fatalf("apps = %+v", p.Apps)
	}
	prov := NewLocalProvider(root, m)
	art, err := prov.App(context.Background(), "mini-rockchip-stock", "org.capsulad.simon")
	if err != nil {
		t.Fatalf("App: %v", err)
	}
	if art.Path == "" {
		t.Fatal("empty artifact path")
	}
	// Corrupting the tree after discovery must be refused, not used.
	if err := os.WriteFile(filepath.Join(root, "mini-rockchip-stock/deploy-bundle.tar.gz"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.Bundle(context.Background(), "mini-rockchip-stock"); err == nil {
		t.Fatal("expected a hash mismatch for a modified artifact")
	}
}

func TestFetchOverTLSAndCache(t *testing.T) {
	root := t.TempDir()
	bundle := writeArtifact(t, root, "mini-rockchip-stock/deploy-bundle.tar.gz", []byte("verified bundle"))
	manifest := &Manifest{
		Schema:  Schema,
		Version: "9.9.9",
		Firmwares: map[string]Platform{
			"mini-rockchip-stock": {
				Label:  "stock",
				Bundle: bundle,
				Apps:   []App{},
			},
		},
	}
	data, err := marshalManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path == "/latest/download/release.json" {
			w.Write(data)
			return
		}
		if r.URL.Path == "/latest/download/mini-rockchip-stock/deploy-bundle.tar.gz" {
			w.Write([]byte("verified bundle"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	f := NewFetcher(srv.URL+"/latest/download/", t.TempDir())
	f.Client = srv.Client()
	got, err := f.FetchManifest(context.Background())
	if err != nil {
		t.Fatalf("FetchManifest: %v", err)
	}
	path, err := f.Artifact(context.Background(), got.Version, got.Firmwares["mini-rockchip-stock"].Bundle, BundleMaxBytes)
	if err != nil {
		t.Fatalf("Artifact: %v", err)
	}
	body, _ := os.ReadFile(path)
	if string(body) != "verified bundle" {
		t.Fatalf("downloaded %q", body)
	}
	before := requests
	if _, err := f.Artifact(context.Background(), got.Version, got.Firmwares["mini-rockchip-stock"].Bundle, BundleMaxBytes); err != nil {
		t.Fatalf("cached Artifact: %v", err)
	}
	if requests != before {
		t.Fatalf("cache miss: %d new requests", requests-before)
	}
}

func TestFetchRejectsOversizeAndHashMismatch(t *testing.T) {
	payload := []byte("0123456789")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(payload)
	}))
	defer srv.Close()

	f := NewFetcher(srv.URL+"/", t.TempDir())
	f.Client = srv.Client()
	sum := sha256.Sum256([]byte("different"))
	file := File{Path: "x/bundle.tar.gz", Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:])}
	if _, err := f.Artifact(context.Background(), "1", file, BundleMaxBytes); err == nil {
		t.Fatal("expected a hash mismatch")
	}
	// Declared size over the cap is refused before the body is read.
	big := File{Path: "x/bundle.tar.gz", Size: BundleMaxBytes + 1, SHA256: file.SHA256}
	if _, err := f.Artifact(context.Background(), "1", big, BundleMaxBytes); err == nil {
		t.Fatal("expected a size-cap refusal")
	}
	// A server that streams more than the manifest said is cut off.
	short := File{Path: "x/bundle.tar.gz", Size: 4, SHA256: file.SHA256}
	if _, err := f.Artifact(context.Background(), "1", short, 4); err == nil {
		t.Fatal("expected an over-limit stream to fail")
	}
}

func TestStageReleaseMergesPlatforms(t *testing.T) {
	out := t.TempDir()
	bundleRel := writeArtifact(t, out, "src/deploy-bundle.tar.gz", []byte("bundle"))
	appARel := writeAppArtifact(t, out, "src/apps/org.capsulad.simon-0.1.0.tar.gz", "org.capsulad.simon", "Simon Says", "A small game for the speaker")
	appBRel := writeAppArtifact(t, out, "src/apps/org.capsulad.radio-0.2.0.tar.gz", "org.capsulad.radio", "Internet Radio", "Play internet radio stations")
	bundle := filepath.Join(out, filepath.FromSlash(bundleRel.Path))
	appA := filepath.Join(out, filepath.FromSlash(appARel.Path))
	appB := filepath.Join(out, filepath.FromSlash(appBRel.Path))

	if _, err := Stage(StageOptions{Out: out, Version: "1.0.0", Platform: "mini-rockchip-stock", Bundle: bundle, Apps: []string{appA, appB}}); err != nil {
		t.Fatalf("Stage rockchip: %v", err)
	}
	alpineRel := writeArtifact(t, out, "src2/deploy-bundle.tar.gz", []byte("alpine bundle"))
	alpineBundle := filepath.Join(out, filepath.FromSlash(alpineRel.Path))
	if _, err := Stage(StageOptions{Out: out, Version: "1.0.0", Platform: "mini-amlogic-alpine", Bundle: alpineBundle, Apps: []string{appA}}); err != nil {
		t.Fatalf("Stage alpine: %v", err)
	}
	m, err := LoadFile(filepath.Join(out, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Firmwares) != 2 {
		t.Fatalf("firmwares = %v", m.Firmwares)
	}
	if len(m.Firmwares["mini-rockchip-stock"].Apps) != 2 {
		t.Fatalf("rockchip apps were dropped: %+v", m.Firmwares["mini-rockchip-stock"].Apps)
	}
	if _, err := os.Stat(filepath.Join(out, "mini-amlogic-alpine/apps/org.capsulad.simon-0.1.0.tar.gz")); err != nil {
		t.Fatalf("staged app missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "mini-rockchip-stock/deploy-bundle.tar.gz")); err != nil {
		t.Fatalf("staged bundle missing: %v", err)
	}

	// A bundle-only platform is valid and writes an empty app array.
	stockRel := writeArtifact(t, out, "src3/deploy-bundle.tar.gz", []byte("stock bundle"))
	stockBundle := filepath.Join(out, filepath.FromSlash(stockRel.Path))
	if _, err := Stage(StageOptions{Out: out, Version: "1.0.0", Platform: "mini-amlogic-stock", Bundle: stockBundle}); err != nil {
		t.Fatalf("Stage bundle-only: %v", err)
	}
	m, err = LoadFile(filepath.Join(out, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if apps := m.Firmwares["mini-amlogic-stock"].Apps; apps == nil || len(apps) != 0 {
		t.Fatalf("bundle-only apps = %#v", apps)
	}
}

func TestStageReleaseFlatAssets(t *testing.T) {
	out := t.TempDir()
	bundleRel := writeArtifact(t, out, "src/deploy-bundle.tar.gz", []byte("bundle"))
	appRel := writeAppArtifact(t, out, "src/apps/org.capsulad.simon-0.1.0.tar.gz", "org.capsulad.simon", "Simon Says", "A small game for the speaker")
	bundle := filepath.Join(out, filepath.FromSlash(bundleRel.Path))
	app := filepath.Join(out, filepath.FromSlash(appRel.Path))

	m, err := Stage(StageOptions{
		Out: out, Version: "1.0.0", Platform: "mini-rockchip-stock",
		Bundle: bundle, Apps: []string{app}, Flat: true,
	})
	if err != nil {
		t.Fatalf("Stage flat: %v", err)
	}
	entry := m.Firmwares["mini-rockchip-stock"]
	if got := entry.Bundle.Path; got != "mini-rockchip-stock__deploy-bundle.tar.gz" {
		t.Fatalf("bundle path = %q", got)
	}
	if len(entry.Apps) != 1 || entry.Apps[0].Path != "mini-rockchip-stock__org.capsulad.simon-0.1.0.tar.gz" {
		t.Fatalf("apps = %+v", entry.Apps)
	}
	for _, name := range []string{
		"mini-rockchip-stock__deploy-bundle.tar.gz",
		"mini-rockchip-stock__org.capsulad.simon-0.1.0.tar.gz",
	} {
		if err := CheckRelativePath(name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(out, name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "mini-rockchip-stock")); !os.IsNotExist(err) {
		t.Fatalf("flat stage created a directory: %v", err)
	}
	if _, err := LoadFile(filepath.Join(out, ManifestFile)); err != nil {
		t.Fatalf("manifest: %v", err)
	}
}

func TestStageAppsFlatAndSharedGNU(t *testing.T) {
	out := t.TempDir()
	appRel := writeAppArtifact(t, out, "src/org.capsulad.simon-0.1.0.tar.gz", "org.capsulad.simon", "Simon Says", "A small game for the speaker")
	app := filepath.Join(out, filepath.FromSlash(appRel.Path))

	m, err := StageApps(StageAppsOptions{
		Out: out, Version: "apps-2026.11.23", Core: "0.5.0",
		Platform: "mini-rockchip-stock", Libc: "gnu", Apps: []string{app}, Flat: true,
	})
	if err != nil {
		t.Fatalf("StageApps rockchip: %v", err)
	}
	if m.Core != "0.5.0" || m.Version != "apps-2026.11.23" {
		t.Fatalf("manifest = %+v", m)
	}
	entry := m.Firmwares["mini-rockchip-stock"]
	if len(entry.Apps) != 1 || entry.Apps[0].Path != "gnu__org.capsulad.simon-0.1.0.tar.gz" {
		t.Fatalf("apps = %+v", entry.Apps)
	}
	if _, err := os.Stat(filepath.Join(out, "gnu__org.capsulad.simon-0.1.0.tar.gz")); err != nil {
		t.Fatalf("flat asset: %v", err)
	}

	// The second gnu stock platform references the same asset.
	if _, err := StageApps(StageAppsOptions{
		Out: out, Version: "apps-2026.11.23", Core: "0.5.0",
		Platform: "mini-amlogic-stock", Libc: "gnu", Apps: []string{app}, Flat: true,
	}); err != nil {
		t.Fatalf("StageApps mini-amlogic-stock: %v", err)
	}
	m, err = LoadAppsFile(filepath.Join(out, AppsFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Firmwares) != 2 {
		t.Fatalf("firmwares = %+v", m.Firmwares)
	}
	for _, platform := range []string{"mini-rockchip-stock", "mini-amlogic-stock"} {
		if got := m.Firmwares[platform].Apps[0].Path; got != "gnu__org.capsulad.simon-0.1.0.tar.gz" {
			t.Fatalf("%s path = %q", platform, got)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "mini-rockchip-stock")); !os.IsNotExist(err) {
		t.Fatalf("flat stage created a directory: %v", err)
	}
}

func TestStageExtractsPackageMetadata(t *testing.T) {
	out := t.TempDir()
	bundleRel := writeArtifact(t, out, "src/deploy-bundle.tar.gz", []byte("bundle"))
	appRel := writeAppArtifact(t, out, "src/apps/org.capsulad.simon-0.1.0.tar.gz",
		"org.capsulad.simon", "Simon Says", "Repeat the growing sequence with the four side keys.")
	bundle := filepath.Join(out, filepath.FromSlash(bundleRel.Path))
	app := filepath.Join(out, filepath.FromSlash(appRel.Path))

	if _, err := Stage(StageOptions{
		Out: out, Version: "1.0.0", Platform: "mini-rockchip-stock",
		Bundle: bundle, Apps: []string{app},
	}); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	meta, err := LoadAppsMetaFile(filepath.Join(out, AppsMetaFile))
	if err != nil {
		t.Fatalf("metadata: %v", err)
	}
	got, ok := meta.Lookup("org.capsulad.simon")
	if !ok {
		t.Fatalf("simon metadata missing: %+v", meta.Apps)
	}
	if got.Name != "Simon Says" || got.Description != "Repeat the growing sequence with the four side keys." {
		t.Fatalf("simon metadata = %+v", got)
	}

	// A later flat staging run for another app merges without dropping it.
	radioRel := writeAppArtifact(t, out, "src2/org.capsulad.radio-0.2.0.tar.gz",
		"org.capsulad.radio", "Internet Radio", "Play internet radio stations.")
	radio := filepath.Join(out, filepath.FromSlash(radioRel.Path))
	if _, err := StageApps(StageAppsOptions{
		Out: out, Version: "apps-1", Platform: "mini-amlogic-stock", Libc: "gnu",
		Apps: []string{radio}, Flat: true,
	}); err != nil {
		t.Fatalf("StageApps: %v", err)
	}
	meta, err = LoadAppsMetaFile(filepath.Join(out, AppsMetaFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := meta.Lookup("org.capsulad.simon"); !ok {
		t.Fatalf("simon metadata was dropped: %+v", meta.Apps)
	}
	if got, ok := meta.Lookup("org.capsulad.radio"); !ok || got.Name != "Internet Radio" {
		t.Fatalf("radio metadata = %+v (ok=%v)", got, ok)
	}
}

func TestReadPackageMetaRejectsMalformedPackages(t *testing.T) {
	dir := t.TempDir()
	good := writeAppArtifact(t, dir, "src/org.capsulad.simon-0.1.0.tar.gz",
		"org.capsulad.simon", "Simon Says", "Game")
	if _, err := ReadPackageMeta(filepath.Join(dir, filepath.FromSlash(good.Path)), "org.capsulad.simon"); err != nil {
		t.Fatalf("good package: %v", err)
	}

	plain := filepath.Join(dir, "org.capsulad.simon-0.1.0.tar.gz")
	if err := os.WriteFile(plain, []byte("not a tarball"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPackageMeta(plain, "org.capsulad.simon"); err == nil {
		t.Fatal("expected a non-archive error")
	}

	empty := writeAppArtifact(t, dir, "src/org.capsulad.radio-0.1.0.tar.gz",
		"org.capsulad.radio", "Radio", "Stations")
	if _, err := ReadPackageMeta(filepath.Join(dir, filepath.FromSlash(empty.Path)), "org.capsulad.simon"); err == nil {
		t.Fatal("expected an ID mismatch error")
	}
}

func TestFetchAppsMetaOptional(t *testing.T) {
	payload := []byte(`{"schema":1,"apps":{"org.capsulad.simon":{"name":"Simon Says","description":"Game"}}}`)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apps-meta.json" {
			http.NotFound(w, r)
			return
		}
		w.Write(payload)
	}))
	defer srv.Close()

	f := NewFetcher(srv.URL+"/", t.TempDir())
	f.Client = srv.Client()
	meta, found, err := f.FetchAppsMeta(context.Background())
	if err != nil || !found {
		t.Fatalf("FetchAppsMeta = %+v, %v, %v", meta, found, err)
	}
	if got, ok := meta.Lookup("org.capsulad.simon"); !ok || got.Name != "Simon Says" {
		t.Fatalf("metadata = %+v (ok=%v)", got, ok)
	}

	missing := httptest.NewTLSServer(http.HandlerFunc(http.NotFound))
	defer missing.Close()
	g := NewFetcher(missing.URL+"/", t.TempDir())
	g.Client = missing.Client()
	if meta, found, err := g.FetchAppsMeta(context.Background()); err != nil || found || meta != nil {
		t.Fatalf("missing sidecar = %+v, %v, %v", meta, found, err)
	}
}

func TestDefaultBaseURL(t *testing.T) {
	if got := DefaultBaseURL(""); got != "https://github.com/m4l3vich/capsulad/releases/latest/download/" {
		t.Fatalf("latest = %q", got)
	}
	if got := DefaultBaseURL("v1.2"); got != "https://github.com/m4l3vich/capsulad/releases/download/v1.2/" {
		t.Fatalf("tag = %q", got)
	}
	if got := DefaultAppsBaseURL(""); got != "https://github.com/m4l3vich/capsulad/releases/download/apps/" {
		t.Fatalf("apps latest = %q", got)
	}
	if got := DefaultAppsBaseURL("apps-2"); got != "https://github.com/m4l3vich/capsulad/releases/download/apps-2/" {
		t.Fatalf("apps tag = %q", got)
	}
}

func TestFetchAppsManifest(t *testing.T) {
	payload := []byte(`{"schema":1,"version":"apps-1","firmwares":{"mini-rockchip-stock":{"apps":[]}}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apps.json" {
			t.Errorf("path = %q, want /apps.json", r.URL.Path)
		}
		w.Write(payload)
	}))
	defer srv.Close()

	f := NewFetcher(srv.URL+"/", t.TempDir())
	f.Client = srv.Client()
	m, err := f.FetchAppsManifest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "apps-1" || len(m.Firmwares["mini-rockchip-stock"].Apps) != 0 {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestCombinedProviderUsesAppChannel(t *testing.T) {
	out := t.TempDir()
	rel := writeArtifact(t, out, "gnu__org.capsulad.simon-0.1.0.tar.gz", []byte("simon"))
	path := filepath.Join(out, filepath.FromSlash(rel.Path))

	core := NewLocalProvider(out, &Manifest{
		Schema: Schema, Version: "0.5.0", Firmwares: map[string]Platform{},
	})
	apps := NewLocalAppsProvider(out, &AppsManifest{
		Schema: Schema, Version: "apps-2026.11.23",
		Firmwares: map[string]AppPlatform{
			"mini-rockchip-stock": {Apps: []App{{
				ID: "org.capsulad.simon", Version: "0.1.0",
				Path: rel.Path, Size: rel.Size, SHA256: rel.SHA256,
			}}},
		},
	})
	combined := NewCombinedProvider(core, apps)
	if combined.Version() != "0.5.0" {
		t.Fatalf("version = %q", combined.Version())
	}
	got, err := combined.App(context.Background(), "mini-rockchip-stock", "org.capsulad.simon")
	if err != nil || got.Path != path {
		t.Fatalf("app = %+v, %v", got, err)
	}
	refs, err := combined.Apps("mini-rockchip-stock")
	if err != nil || len(refs) != 1 || refs[0].ID != "org.capsulad.simon" {
		t.Fatalf("apps = %+v, %v", refs, err)
	}
}

func TestManifestRejectsTrailingAndOversizedArtifacts(t *testing.T) {
	sum := hex.EncodeToString(make([]byte, 32))
	base := `{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"bundle":{"path":"b.tar.gz","size":1,"sha256":"` + sum + `"},"apps":[]}}}`
	if _, err := Load([]byte(base)); err != nil {
		t.Fatalf("base manifest: %v", err)
	}
	if _, err := Load([]byte(base + " garbage")); err == nil {
		t.Fatal("expected trailing JSON to be refused")
	}
	bigBundle := `{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"bundle":{"path":"b.tar.gz","size":` +
		fmt.Sprint(BundleMaxBytes+1) + `,"sha256":"` + sum + `"},"apps":[]}}}`
	if _, err := Load([]byte(bigBundle)); err == nil {
		t.Fatal("expected an oversized bundle to be refused")
	}
	bigApp := `{"schema":1,"version":"1","firmwares":{"mini-rockchip-stock":{"bundle":{"path":"b.tar.gz","size":1,"sha256":"` + sum +
		`"},"apps":[{"id":"x","version":"1","path":"x.tar.gz","size":` + fmt.Sprint(AppMaxBytes+1) + `,"sha256":"` + sum + `"}]}}}`
	if _, err := Load([]byte(bigApp)); err == nil {
		t.Fatal("expected an oversized app to be refused")
	}
}
