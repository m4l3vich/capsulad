package firstparty

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, dir, archive string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(archive))
	apps := fmt.Sprintf(`{"schema":1,"version":"20261123","core":"1.0.0","firmwares":{"mini-rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"airplay.tar.gz","size":%d,"sha256":"%x"}]}}}`, len(archive), sum)
	meta := `{"schema":1,"apps":{"org.capsulad.airplay":{"name":"AirPlay 2 receiver","description":"Receiver"}}}`
	if err := os.WriteFile(filepath.Join(dir, "apps.json"), []byte(apps), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "apps-meta.json"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "airplay.tar.gz"), []byte(archive), 0o644); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sum)
}

func TestLocalClientServesFixture(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	writeFixture(t, dir, "package bytes")
	c := NewLocalClient(dir)

	offers, err := c.Apps(ctx, "CAPSULA_MINI_ROCKCHIP_STOCK", "1.0.0")
	if err != nil || len(offers) != 1 {
		t.Fatalf("offers %+v: %v", offers, err)
	}
	if offers[0].ID != "org.capsulad.airplay" || offers[0].Name != "AirPlay 2 receiver" || offers[0].File.Size() != int64(len("package bytes")) {
		t.Fatalf("offer %+v", offers[0])
	}
	var out bytes.Buffer
	if err := c.Download(ctx, offers[0].File, &out); err != nil || out.String() != "package bytes" {
		t.Fatalf("download %q: %v", out.String(), err)
	}
	if _, err := c.Apps(ctx, "mini-rockchip-stock", "0.9.0"); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("incompatible core error = %v", err)
	}
	if _, err := c.Apps(ctx, "simulator", "1.0.0"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unsupported platform error = %v", err)
	}
}

func TestLocalClientRejectsChangedArchive(t *testing.T) {
	dir := t.TempDir()
	sum := writeFixture(t, dir, "package bytes")
	c := NewLocalClient(dir)
	offers, err := c.Apps(context.Background(), "mini-rockchip-stock", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "airplay.tar.gz"), []byte("tampered bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Download(context.Background(), offers[0].File, &bytes.Buffer{}); err == nil {
		t.Fatalf("changed bytes accepted for %s", sum)
	}
}

func TestLocalClientRequiresValidManifest(t *testing.T) {
	dir := t.TempDir()
	c := NewLocalClient(dir)
	if _, err := c.Apps(context.Background(), "mini-rockchip-stock", "1.0.0"); err == nil || !strings.Contains(err.Error(), "catalog fixture") {
		t.Fatalf("missing manifest error = %v", err)
	}
	apps := `{"schema":1,"version":"1","core":"1.0.0","firmwares":{"mini-rockchip-stock":{"apps":[{"id":"org.capsulad.airplay","version":"1.1.0","path":"../airplay.tar.gz","size":1,"sha256":"` + strings.Repeat("0", 64) + `"}]}}}`
	if err := os.WriteFile(filepath.Join(dir, "apps.json"), []byte(apps), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Apps(context.Background(), "mini-rockchip-stock", "1.0.0"); err == nil {
		t.Fatal("unsafe path accepted")
	}
}
