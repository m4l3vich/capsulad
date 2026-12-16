package rockchip

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBoardCompatible(t *testing.T) {
	root := t.TempDir()
	// missing compatible: offline fixture accepted for both
	if err := BoardCompatible("fat-rockchip-stock", root); err != nil {
		t.Fatalf("missing compat Fat: %v", err)
	}
	if err := BoardCompatible("mini-rockchip-stock", root); err != nil {
		t.Fatalf("missing compat Mini: %v", err)
	}
	// write exact Fat compatible
	dir := filepath.Join(root, "proc/device-tree")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compatible"), []byte("rockchip,rk3308-evb-dmic-pdm-v13\x00rockchip,rk3308\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=buildroot\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := BoardCompatible("fat-rockchip-stock", root); err != nil {
		t.Fatalf("Fat on Fat: %v", err)
	}
	if err := BoardCompatible("mini-rockchip-stock", root); err == nil {
		t.Fatal("Mini on Fat accepted")
	}
}
