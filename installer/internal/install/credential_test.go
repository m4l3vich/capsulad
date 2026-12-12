package install

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCLIVersion(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want string
		ok   bool
	}{
		{"capsulad-cli 1.0.0 (sdk 1.0)\n", "1.0.0", true},
		{"capsulad-cli v1.1.0 (sdk 1.0)\n", "1.1.0", true},
		{"capsulad-cli 0.1.0-dev (sdk 1.0)\n", "0.1.0-dev", true},
		{"capsulad-cli 1.0.0-3-gabc123 (sdk 1.0)\n", "1.0.0-3-gabc123", true},
		{"capsulad-cli (sdk 1.0)\n", "", false},
		{"usage: capsulad-cli auth ...\n", "", false},
		{"", "", false},
	} {
		got, ok := ParseCLIVersion(tc.out)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("ParseCLIVersion(%q) = %q, %v; want %q, %v", tc.out, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParsePasswordScheme(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want string
	}{
		{"password scheme: argon2id\nadmin password set: true\n", SchemeArgon2id},
		{"password scheme: pbkdf2-sha256\n", SchemePBKDF2SHA256},
		{"password scheme: none\n", SchemeNone},
		{"admin password set: true\n", ""},
		{"password scheme: something-else\n", ""},
		{"Password Scheme: ARGON2ID\n", SchemeArgon2id},
	} {
		if got := ParsePasswordScheme(tc.out); got != tc.want {
			t.Fatalf("ParsePasswordScheme(%q) = %q; want %q", tc.out, got, tc.want)
		}
	}

	state := ParseAuthStatus("password scheme: argon2id\nadmin password set: true\n")
	if !state.Configured || state.Scheme != SchemeArgon2id {
		t.Fatalf("auth state = %+v", state)
	}
	none := ParseAuthStatus("password scheme: none\n")
	if none.Configured || !none.Known || none.Scheme != SchemeNone {
		t.Fatalf("none state = %+v", none)
	}
}

func TestEvaluateCredentialMigration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		installed  string
		known      bool
		target     string
		scheme     string
		configured bool
		needed     bool
		recover    bool
	}{
		{"fresh install", "", false, "1.1.0", "", false, false, false},
		{"same v1.0.0", "1.0.0", true, "1.0.0", "", true, false, false},
		{"v1.0.0 upgrade without scheme", "1.0.0", true, "1.1.0", "", true, true, false},
		{"v1.0.0 patch upgrade", "1.0.0", true, "1.0.1", "", true, true, false},
		{"v1.0.0 upgrade already PBKDF2", "1.0.0", true, "1.1.0", SchemePBKDF2SHA256, true, false, false},
		{"v1.0.0 to newer with scheme", "1.0.0", true, "1.1.0", SchemeArgon2id, true, true, false},
		{"newer prerelease core is newer", "1.0.0", true, "1.1.0-rc.1", "", true, true, false},
		{"v1.0.0 prerelease is not newer", "1.0.0", true, "1.0.0-rc.1", "", true, false, false},
		{"equal precedence metadata is not newer", "1.0.0", true, "1.0.0+build.5", "", true, false, false},
		{"git describe of v1.0.0 is not newer", "1.0.0", true, "1.0.0-3-gabc123", "", true, false, false},
		{"older release is not newer", "1.0.0", true, "0.9.0", "", true, false, false},
		{"malformed target is not guessed", "1.0.0", true, "banana", "", true, false, false},
		{"interrupted upgrade recover", "1.1.0", true, "1.1.0", SchemeArgon2id, true, true, true},
		{"recover across metadata", "1.1.0", true, "1.1.0+build.7", SchemeArgon2id, true, true, true},
		{"next upgrade still legacy", "1.1.0", true, "1.2.0", SchemeArgon2id, true, true, false},
		{"already current", "1.1.0", true, "1.1.0", SchemePBKDF2SHA256, true, false, false},
		{"unknown local target", "1.0.0", true, "local", "", true, false, false},
		{"unknown dev target", "1.0.0", true, "dev", "", true, false, false},
		{"dev install not guessed", "0.1.0-dev", true, "1.1.0", "", true, false, false},
		{"metadata installed is not released v1.0.0", "1.0.0+build", true, "1.1.0", "", true, false, false},
		{"no configured credential", "1.0.0", true, "1.1.0", "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateCredentialMigration(tc.installed, tc.known, tc.target, tc.scheme, tc.configured)
			if got.Needed != tc.needed || got.Recover != tc.recover {
				t.Fatalf("migration = %+v; want needed=%v recover=%v", got, tc.needed, tc.recover)
			}
			if tc.target == LegacyPasswordRelease && tc.known && !got.TargetKnown {
				t.Fatal("a v1.0.0 target must still be reported as a known version")
			}
		})
	}
}

func TestLegacyUpgradeVerifiesThenMigrates(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.release.Version = "1.1.0"
	fx.dev.installedVer = "1.0.0"
	fx.dev.authStatus = "admin password set: true\n"
	password := "existing-Password-1234"
	ctx := context.Background()

	auth, err := fx.inst.AuthStatus(ctx)
	if err != nil || !auth.Configured || auth.Scheme != "" {
		t.Fatalf("v1.0.0 auth state = %+v, %v", auth, err)
	}
	mig, err := fx.inst.ProbeCredentialMigration(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if !mig.Needed || mig.Recover {
		t.Fatalf("migration plan = %+v", mig)
	}

	preflight := func(ctx context.Context) (bool, error) {
		// Deploy assigns the attempt-specific pushed CLI before this runs.
		ok, err := fx.inst.ProbePasswordMigrationCLI(ctx, fx.inst.CLI)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, errors.New("staged CLI has no migration commands")
		}
		if err := fx.inst.VerifyRetainedPassword(ctx, fx.inst.CLI, password); err != nil {
			return false, err
		}
		return true, nil
	}

	dep, err := fx.inst.DeployWithPreflight(ctx, nil, preflight)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if !dep.MigrationSupported {
		t.Fatal("staged CLI migration support was not reported")
	}
	if fx.inst.CLI != filepath.Join("/data/capsulad", "capsulad-cli") {
		t.Fatalf("deployment must adopt the installed CLI, got %q", fx.inst.CLI)
	}
	verify := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "verify-password", "-password-stdin")
	})
	if verify == nil || verify.Stdin != password+"\n" {
		t.Fatalf("verify call = %+v", verify)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "init") || cliHas(c, "auth", "set-password")
	}) != nil {
		t.Fatal("a kept password must not be rewritten before the health gate")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return c.Args[0] == "start-stop-daemon"
	}) == nil {
		t.Fatal("deployment was not launched")
	}

	if err := fx.inst.MigrateRetainedPassword(ctx, password); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	migrate := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "migrate-password", "-password-stdin")
	})
	if migrate == nil || migrate.Stdin != password+"\n" {
		t.Fatalf("migrate call = %+v", migrate)
	}
	if migrate.Args[0] != filepath.Join("/data/capsulad", "capsulad-cli") {
		t.Fatalf("migration must use the installed canonical CLI, got %q", migrate.Args[0])
	}
	for _, c := range fx.dev.calls {
		if strings.Contains(strings.Join(c.Args, " "), password) {
			t.Fatalf("retained password appeared in argv: %v", c.Args)
		}
	}
}

func TestLegacyUpgradeWrongPasswordStopsBeforeLaunch(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.release.Version = "1.1.0"
	fx.dev.installedVer = "1.0.0"
	fx.dev.authStatus = "admin password set: true\n"
	fx.dev.verifyExit = 1
	ctx := context.Background()
	preflight := func(ctx context.Context) (bool, error) {
		return true, fx.inst.VerifyRetainedPassword(ctx, fx.inst.Plan.CLIPath, "wrong-password")
	}
	if _, err := fx.inst.DeployWithPreflight(ctx, nil, preflight); !errors.Is(err, ErrRetainedPasswordRejected) {
		t.Fatalf("deploy error = %v; want a rejected password", err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }) != nil {
		t.Fatal("a rejected password must stop before the detached launch")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "migrate-password") || cliHas(c, "auth", "set-password")
	}) != nil {
		t.Fatal("a rejected password must not be written")
	}
	if fx.dev.lockOwner != "" {
		t.Fatalf("a pre-launch failure left the device lock claimed: %q", fx.dev.lockOwner)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return c.Args[0] == "sh" && strings.Contains(c.Args[2], "capsulad-installer: clean deployment attempt")
	}) == nil {
		t.Fatal("a pre-launch failure did not clean its attempt artifacts")
	}
}

func TestRecoverPlanAfterInterruptedMigration(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.release.Version = "1.1.0"
	fx.dev.installedVer = "1.1.0"
	fx.dev.authStatus = "admin password set: true\n"
	fx.dev.authScheme = SchemeArgon2id
	ctx := context.Background()
	auth, err := fx.inst.AuthStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mig, err := fx.inst.ProbeCredentialMigration(ctx, auth)
	if err != nil {
		t.Fatal(err)
	}
	if !mig.Needed || !mig.Recover {
		t.Fatalf("recovery plan = %+v", mig)
	}
	if err := fx.inst.MigrateRetainedPassword(ctx, "existing-Password-1234"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	call := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "migrate-password", "-password-stdin")
	})
	if call == nil || call.Args[0] != filepath.Join("/data/capsulad", "capsulad-cli") {
		t.Fatalf("migrate call = %+v", call)
	}
}

func TestEnsureUpgradeCertificateOnlyCreatesMissing(t *testing.T) {
	ctx := context.Background()
	fx := newFlowFixture(t, true)
	fx.inst.CLI = "/tmp/capsulad-installer/capsulad-cli"
	if err := fx.inst.EnsureUpgradeCertificate(ctx, "capsula-mini", "192.168.1.20:5555"); err != nil {
		t.Fatal(err)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return cliHas(c, "cert", "init") }) != nil {
		t.Fatal("an existing certificate must not be replaced")
	}

	fx = newFlowFixture(t, true)
	fx.inst.CLI = "/tmp/capsulad-installer/capsulad-cli"
	fx.dev.certPresent = false
	if err := fx.inst.EnsureUpgradeCertificate(ctx, "capsula-mini", "192.168.1.20:5555"); err != nil {
		t.Fatal(err)
	}
	call := findCall(fx.dev.calls, func(c recordedCall) bool { return cliHas(c, "cert", "init") })
	if call == nil {
		t.Fatal("a missing certificate must be created")
	}
	joined := strings.Join(call.Args, " ")
	if !strings.Contains(joined, "-hostname capsula-mini") || !strings.Contains(joined, "-ip 192.168.1.20") || strings.Contains(joined, ":5555") {
		t.Fatalf("cert init argv = %v", call.Args)
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "init") || cliHas(c, "auth", "set-password")
	}) != nil {
		t.Fatal("creating a certificate must not touch the admin password")
	}
}

func TestLegacyStockUpgradeMigratesCanonicalCredential(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.dev.legacyRoot = true
	fx.release.Version = "1.1.0"
	fx.dev.installedVer = "1.0.0"
	fx.dev.authStatus = "admin password set: true\n"
	password := "existing-Password-1234"
	ctx := context.Background()

	if err := fx.inst.ReviewStockLayout(ctx); err != nil {
		t.Fatal(err)
	}
	if fx.inst.DataDir != legacyStockDataDir {
		t.Fatalf("reviewed data dir = %q", fx.inst.DataDir)
	}
	if err := fx.inst.VerifyRetainedPassword(ctx, fx.inst.Plan.CLIPath, password); err != nil {
		t.Fatal(err)
	}
	verify := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "verify-password", "-password-stdin")
	})
	if verify == nil || !strings.Contains(strings.Join(verify.Args, " "), "-data-dir "+legacyStockDataDir) {
		t.Fatalf("preflight must use the legacy data dir, got %v", verify)
	}
	if _, err := fx.inst.Deploy(ctx, nil); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if fx.inst.DataDir != "/data/capsulad" {
		t.Fatalf("post-deploy data dir = %q", fx.inst.DataDir)
	}
	if err := fx.inst.MigrateRetainedPassword(ctx, password); err != nil {
		t.Fatal(err)
	}
	call := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "migrate-password", "-password-stdin")
	})
	if call == nil {
		t.Fatal("missing migration call")
	}
	joined := strings.Join(call.Args, " ")
	if call.Args[0] != "/data/capsulad/capsulad-cli" || !strings.Contains(joined, "-data-dir /data/capsulad") || strings.Contains(joined, legacyStockDataDir) {
		t.Fatalf("migration must use the relocated canonical data dir: %v", call.Args)
	}
}

func TestUpgradeWithoutMigrationCLIPreservesLegacyCredential(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.release.Version = "1.1.0"
	fx.dev.installedVer = "1.0.0"
	fx.dev.authStatus = "admin password set: true\n"
	fx.dev.noMigrateCLI = true
	ctx := context.Background()
	password := "existing-Password-1234"
	preflight := func(ctx context.Context) (bool, error) {
		ok, err := fx.inst.ProbePasswordMigrationCLI(ctx, fx.inst.Plan.CLIPath)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		if err := fx.inst.VerifyRetainedPassword(ctx, fx.inst.Plan.CLIPath, password); err != nil {
			return false, err
		}
		return true, nil
	}
	dep, err := fx.inst.DeployWithPreflight(ctx, nil, preflight)
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if dep.MigrationSupported {
		t.Fatal("a target without the credential commands must not report migration support")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "verify-password", "-password-stdin") ||
			cliHas(c, "auth", "migrate-password", "-password-stdin") ||
			cliHas(c, "auth", "set-password")
	}) != nil {
		t.Fatal("the legacy credential must be preserved without a password write")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return c.Args[0] == "start-stop-daemon" }) == nil {
		t.Fatal("the deployment should still run")
	}
}

func TestRetainedPasswordStdinKeepsReleasedByteCeiling(t *testing.T) {
	fx := newFlowFixture(t, true)
	long := strings.Repeat("Z", MaxRetainedPasswordBytes)
	if err := fx.inst.VerifyRetainedPassword(context.Background(), fx.inst.Plan.CLIPath, long); err != nil {
		t.Fatal(err)
	}
	call := findCall(fx.dev.calls, func(c recordedCall) bool {
		return cliHas(c, "auth", "verify-password", "-password-stdin")
	})
	if call == nil || call.Stdin != long+"\n" {
		t.Fatalf("verify stdin length = %d, want %d", len(call.Stdin), len(long)+1)
	}
}

func TestSemverPrecedence(t *testing.T) {
	ordered := []string{
		"1.0.0-alpha",
		"1.0.0-alpha.1",
		"1.0.0-alpha.beta",
		"1.0.0-beta",
		"1.0.0-beta.2",
		"1.0.0-beta.11",
		"1.0.0-rc.1",
		"1.0.0",
	}
	for i := 0; i+1 < len(ordered); i++ {
		a, ok := parseSemver(ordered[i])
		if !ok {
			t.Fatalf("%q did not parse", ordered[i])
		}
		b, ok := parseSemver(ordered[i+1])
		if !ok {
			t.Fatalf("%q did not parse", ordered[i+1])
		}
		if got := compareSemver(a, b); got >= 0 {
			t.Fatalf("%s vs %s = %d; want < 0", ordered[i], ordered[i+1], got)
		}
		if got := compareSemver(b, a); got <= 0 {
			t.Fatalf("%s vs %s = %d; want > 0", ordered[i+1], ordered[i], got)
		}
	}
	equal := [][2]string{
		{"1.0.0", "1.0.0+build.5"},
		{"1.1.0-rc.1", "1.1.0-rc.1+exp.sha.5114f85"},
	}
	for _, pair := range equal {
		a, _ := parseSemver(pair[0])
		b, _ := parseSemver(pair[1])
		if got := compareSemver(a, b); got != 0 {
			t.Fatalf("%s vs %s = %d; want equal precedence", pair[0], pair[1], got)
		}
	}
	numeric := [][2]string{
		{"1.0.0-alpha.10", "1.0.0-alpha.9"},
		{"1.0.0-2", "1.0.0-10"},
		{"2.0.0", "10.0.0"},
	}
	// The first pair is ordered ascending in the table above; check the
	// remaining numeric comparisons explicitly.
	for _, pair := range numeric[1:] {
		a, _ := parseSemver(pair[0])
		b, _ := parseSemver(pair[1])
		if got := compareSemver(a, b); got >= 0 {
			t.Fatalf("%s vs %s = %d; want < 0", pair[0], pair[1], got)
		}
	}
	a10, _ := parseSemver("1.0.0-alpha.10")
	a9, _ := parseSemver("1.0.0-alpha.9")
	if compareSemver(a10, a9) <= 0 {
		t.Fatal("numeric prerelease 10 must be greater than 9")
	}
	one, _ := parseSemver("1.0.0-1")
	alpha, _ := parseSemver("1.0.0-alpha")
	if compareSemver(one, alpha) >= 0 {
		t.Fatal("a numeric prerelease must sort below an alphanumeric one")
	}
	for _, bad := range []string{"1.0", "1.0.0-", "1.0.0-01", "1.0.0+", "1.0.0+meta..x", "banana", "1.0.0-."} {
		if _, ok := parseSemver(bad); ok {
			t.Fatalf("%q was accepted as SemVer", bad)
		}
	}
}

func TestPreflightDoesNotPersistAcrossDeploys(t *testing.T) {
	fx := newFlowFixture(t, true)
	fx.release.Version = "1.1.0"
	fx.dev.installedVer = "1.0.0"
	runs := 0
	preflight := func(ctx context.Context) (bool, error) {
		runs++
		return true, nil
	}
	ctx := context.Background()
	if _, err := fx.inst.DeployWithPreflight(ctx, nil, preflight); err != nil {
		t.Fatal(err)
	}
	if err := fx.inst.ReleaseDeployment(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.inst.Deploy(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("preflight ran %d times; it must be scoped to one Deploy", runs)
	}
}

func TestRetainedPasswordRejectsReleasedOverflow(t *testing.T) {
	fx := newFlowFixture(t, true)
	password := strings.Repeat("A", MaxRetainedPasswordBytes+1)
	if err := fx.inst.VerifyRetainedPassword(context.Background(), fx.inst.Plan.CLIPath, password); err == nil {
		t.Fatal("an oversized retained password must be refused before any command")
	}
	if findCall(fx.dev.calls, func(c recordedCall) bool { return cliHas(c, "auth", "verify-password") }) != nil {
		t.Fatal("an oversized retained password reached the device")
	}
}
