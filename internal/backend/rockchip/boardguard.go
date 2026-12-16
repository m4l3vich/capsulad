package rockchip

import (
	"fmt"
	"os"
	"strings"
)

// BoardCompatible checks that cfg's platform matches the live device. A root
// without a device-tree compatible file is an offline fixture and is accepted;
// a live board must identify itself exactly. Fat additionally requires the
// jailbroken Buildroot stock userland.
func BoardCompatible(platform string, rootPrefix string) error {
	data, err := os.ReadFile(rootPrefix + "/proc/device-tree/compatible")
	if err != nil {
		if rootPrefix != "" && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read device-tree compatible: %w", err)
	}
	tokens := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	fat := false
	for _, tok := range tokens {
		if strings.TrimSpace(tok) == "rockchip,rk3308-evb-dmic-pdm-v13" {
			fat = true
		}
	}
	switch platform {
	case "fat-rockchip-stock", "fat-capsula":
		if !fat {
			return fmt.Errorf("platform %q requires the exact Fat Capsula compatible rockchip,rk3308-evb-dmic-pdm-v13", platform)
		}
		osr, err := os.ReadFile(rootPrefix + "/etc/os-release")
		if err != nil {
			return fmt.Errorf("read os-release: %w", err)
		}
		if osReleaseID(string(osr)) != "buildroot" {
			return fmt.Errorf("platform %q requires Buildroot stock userland", platform)
		}
	case "mini-rockchip-stock", "rockchip":
		if fat {
			return fmt.Errorf("platform %q does not match Fat Capsula hardware", platform)
		}
	}
	return nil
}

func osReleaseID(data string) string {
	for _, line := range strings.Split(data, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || !strings.EqualFold(key, "ID") {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		return strings.ToLower(value)
	}
	return ""
}
