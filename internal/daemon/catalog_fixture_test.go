package daemon

import (
	"context"
	"strings"
	"testing"
)

func TestCatalogFixtureIsDevelopmentOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "device platform",
			cfg:  Config{Platform: "mini-rockchip-stock", CatalogFixtureDir: "fixture", DevAdminSocket: "admin.sock", CatalogPlatform: "mini-rockchip-stock"},
			want: "only available with -platform simulator",
		},
		{
			name: "without dev admin",
			cfg:  Config{Platform: "simulator", CatalogFixtureDir: "fixture", CatalogPlatform: "mini-rockchip-stock"},
			want: "requires -dev-admin",
		},
		{
			name: "without platform",
			cfg:  Config{Platform: "simulator", CatalogFixtureDir: "fixture", DevAdminSocket: "admin.sock"},
			want: "catalog fixture platform",
		},
		{
			name: "unsupported platform",
			cfg:  Config{Platform: "simulator", CatalogFixtureDir: "fixture", DevAdminSocket: "admin.sock", CatalogPlatform: "simulator"},
			want: "catalog fixture platform",
		},
		{
			name: "platform without fixture",
			cfg:  Config{Platform: "simulator", DevAdminSocket: "admin.sock", CatalogPlatform: "mini-rockchip-stock"},
			want: "requires -catalog-fixture",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(context.Background(), tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
