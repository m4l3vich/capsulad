package platformslug

// Canonical translates Mini slugs shipped in v1.0.0 boot scripts and manifests.
func Canonical(name string) string {
	switch name {
	case "rockchip-stock", "amlogic-stock", "amlogic-alpine":
		return "mini-" + name
	}
	return name
}
