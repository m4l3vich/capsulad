package install

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"capsulad/installer/internal/device"
)

// The released v1.0.0 installer provisioned Argon2id administrator
// credentials. Upgrading to any newer release re-hashes that credential with
// PBKDF2-HMAC-SHA-256 after a successful deployment, using the plaintext the
// operator supplies. Nothing here ever reads or writes the credential JSON.
const (
	// LegacyPasswordRelease is the last release whose installer wrote the
	// Argon2id credential format.
	LegacyPasswordRelease = "1.0.0"
	// SchemeArgon2id is the v1.0.0 credential hash. A new daemon keeps
	// verifying it until the credential is migrated.
	SchemeArgon2id = "argon2id"
	// SchemePBKDF2SHA256 is the current credential hash.
	SchemePBKDF2SHA256 = "pbkdf2-sha256"
	// SchemeNone means no administrator password is configured.
	SchemeNone = "none"
)

// ErrRetainedPasswordRejected means the operator's existing password did not
// match the device credential. The caller must prompt again rather than retry
// the same value.
var ErrRetainedPasswordRejected = errors.New("the existing administrator password did not match")

// ErrCredentialMigration means the deployment succeeded but the credential
// could not be re-hashed. The legacy credential remains valid, so the device
// is usable and the migration can be retried without redeploying.
var ErrCredentialMigration = errors.New("the administrator credential could not be migrated")

// ErrBase64PasswordUnsupported means the existing credential contains bytes
// that cannot travel as one text line, but the target CLI predates the
// explicit base64 stdin flag. Nothing is sent in a lossy line mode.
var ErrBase64PasswordUnsupported = errors.New("the target CLI cannot carry this password's exact bytes")

// MaxRetainedPasswordBytes is the released administrator-password ceiling. The
// v1.0.0 CLI and store accepted up to 1024 bytes, so the retained-password
// prompt must accept all of it rather than silently truncating.
const MaxRetainedPasswordBytes = 1024

// ValidateRetainedPassword checks the released credential bounds before either
// command runs. The explicit base64 transport carries any bytes, so line
// breaks and other control bytes are accepted here.
func ValidateRetainedPassword(password string) error {
	if password == "" {
		return errors.New("the existing administrator password is empty")
	}
	if len(password) > MaxRetainedPasswordBytes {
		return fmt.Errorf("the existing administrator password is %d bytes; the released limit is %d", len(password), MaxRetainedPasswordBytes)
	}
	return nil
}

// passwordFitsOneLine reports whether the exact bytes can travel as one
// printable-ASCII line. Anything else (CR, LF, NUL, tab, other control bytes or
// non-ASCII, including invalid UTF-8) uses the explicit base64 stdin flag so a
// legacy ADB PTY cannot retranslate the secret.
func passwordFitsOneLine(password string) bool {
	if password == "" {
		return false
	}
	for i := range len(password) {
		if password[i] < 0x20 || password[i] > 0x7e {
			return false
		}
	}
	return true
}

// passwordStdinArgs returns the argv and stdin that carry password exactly.
// Ordinary printable-ASCII credentials keep the simple line mode; exceptional
// bytes use the explicit base64 flag. Ordinary line input is never decoded.
func passwordStdinArgs(lineArgs, base64Args []string, password string) ([]string, []byte) {
	if passwordFitsOneLine(password) {
		return lineArgs, []byte(password + "\n")
	}
	return base64Args, []byte(base64.StdEncoding.EncodeToString([]byte(password)) + "\n")
}

// CredentialMigration describes whether an upgrade carries a legacy
// administrator credential that must be re-hashed after deployment.
type CredentialMigration struct {
	// Needed means a legacy credential must be migrated for this target.
	Needed bool
	// Recover means the installed release has the same SemVer precedence as
	// the target and the credential still looks legacy. It is diagnostic only:
	// it is not proof that a deployment was accepted, so callers must require
	// in-session exit=0 evidence before a migration-only retry.
	Recover bool
	// Configured reports whether a credential existed before the upgrade.
	Configured bool
	// InstalledVersion and TargetVersion are the normalized strings observed
	// through the public CLI version and the release manifest.
	InstalledVersion string
	TargetVersion    string
	InstalledKnown   bool
	TargetKnown      bool
	// Scheme is the credential scheme reported by `auth status`; empty when
	// the installed CLI predates the additive line.
	Scheme string
}

// InstalledCLI is the installed device CLI after (or before) a deployment.
func (i *Installer) InstalledCLI() string {
	return path.Join(i.DataDir, "capsulad-cli")
}

// AdoptInstalledCLI points later commands at the installed CLI. It is used
// after a deployment or a migration-only recovery, when the staging directory
// may be gone (for example after a reboot).
func (i *Installer) AdoptInstalledCLI() {
	i.CLI = i.InstalledCLI()
}

// normalizeVersion trims a leading v and surrounding space.
func normalizeVersion(s string) string {
	return strings.TrimPrefix(strings.TrimSpace(s), "v")
}

// semver is a parsed SemVer 2.0.0 version. Build metadata does not participate
// in precedence and is validated but not stored.
type semver struct {
	major, minor, patch uint64
	pre                 []string
}

// legacySemver is the released v1.0.0 version used as the upgrade floor.
var legacySemver, _ = parseSemver(LegacyPasswordRelease)

func parseSemver(s string) (semver, bool) {
	v := normalizeVersion(s)
	if v == "" {
		return semver{}, false
	}
	coreAndPre := v
	if i := strings.IndexByte(coreAndPre, '+'); i >= 0 {
		if !validBuildIdentifiers(coreAndPre[i+1:]) {
			return semver{}, false
		}
		coreAndPre = coreAndPre[:i]
	}
	core := coreAndPre
	var pre []string
	if i := strings.IndexByte(coreAndPre, '-'); i >= 0 {
		core = coreAndPre[:i]
		preStr := coreAndPre[i+1:]
		pre = strings.Split(preStr, ".")
		for _, id := range pre {
			if !validPrereleaseIdentifier(id) {
				return semver{}, false
			}
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var nums [3]uint64
	for i, p := range parts {
		n, ok := parseNumericIdentifier(p)
		if !ok {
			return semver{}, false
		}
		nums[i] = n
	}
	return semver{major: nums[0], minor: nums[1], patch: nums[2], pre: pre}, true
}

func parseNumericIdentifier(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	for i := range s {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func semverIdentifierChars(s string) bool {
	if s == "" {
		return false
	}
	for i := range s {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validPrereleaseIdentifier(s string) bool {
	if !semverIdentifierChars(s) {
		return false
	}
	numeric := true
	for i := range s {
		if s[i] < '0' || s[i] > '9' {
			numeric = false
			break
		}
	}
	if numeric && len(s) > 1 && s[0] == '0' {
		return false
	}
	return true
}

func validBuildIdentifiers(s string) bool {
	if s == "" {
		return false
	}
	for _, id := range strings.Split(s, ".") {
		if !semverIdentifierChars(id) {
			return false
		}
	}
	return true
}

// isNumericIdentifier reports whether a prerelease identifier is numeric.
func isNumericIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := range s {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// compareSemver implements SemVer 2.0.0 precedence.
func compareSemver(a, b semver) int {
	switch {
	case a.major < b.major:
		return -1
	case a.major > b.major:
		return 1
	case a.minor < b.minor:
		return -1
	case a.minor > b.minor:
		return 1
	case a.patch < b.patch:
		return -1
	case a.patch > b.patch:
		return 1
	}
	if len(a.pre) == 0 && len(b.pre) == 0 {
		return 0
	}
	if len(a.pre) == 0 {
		return 1
	}
	if len(b.pre) == 0 {
		return -1
	}
	for i := range min(len(a.pre), len(b.pre)) {
		x, y := a.pre[i], b.pre[i]
		xNum, yNum := isNumericIdentifier(x), isNumericIdentifier(y)
		switch {
		case xNum && yNum:
			// Validated numeric identifiers have no leading zeros, so a
			// longer one is numerically larger.
			if len(x) != len(y) {
				if len(x) < len(y) {
					return -1
				}
				return 1
			}
			if x < y {
				return -1
			}
			if x > y {
				return 1
			}
		case xNum != yNum:
			if xNum {
				return -1
			}
			return 1
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	switch {
	case len(a.pre) < len(b.pre):
		return -1
	case len(a.pre) > len(b.pre):
		return 1
	}
	return 0
}

// knownTargetVersion parses a release manifest version. Unknown local/debug
// markers and malformed labels are rejected, never guessed to be newer.
func knownTargetVersion(s string) (semver, string, bool) {
	v := normalizeVersion(s)
	switch strings.ToLower(v) {
	case "", "local", "dev", "unknown":
		return semver{}, "", false
	}
	parsed, ok := parseSemver(v)
	if !ok {
		return semver{}, "", false
	}
	return parsed, v, true
}

// ParseCLIVersion reads the stamped version from `capsulad-cli version`
// ("capsulad-cli 1.0.0 (sdk 1.0)"). It refuses output without a version-like
// token so a help or error line is never mistaken for a release.
func ParseCLIVersion(out string) (string, bool) {
	fields := strings.Fields(out)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] != "capsulad-cli" {
			continue
		}
		v := normalizeVersion(fields[i+1])
		if v == "" || v[0] < '0' || v[0] > '9' {
			return "", false
		}
		if _, ok := parseSemver(v); !ok {
			return "", false
		}
		return v, true
	}
	return "", false
}

// ParsePasswordScheme reads the additive `password scheme:` line. An absent
// line (a v1.0.0 CLI) returns empty, which the caller treats as unknown rather
// than guessing the format.
func ParsePasswordScheme(out string) string {
	const key = "password scheme:"
	for _, line := range strings.Split(out, "\n") {
		low := strings.ToLower(strings.TrimSpace(line))
		if !strings.HasPrefix(low, key) {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(low[len(key):]))
		if len(fields) == 0 {
			return ""
		}
		switch fields[0] {
		case SchemeArgon2id, SchemePBKDF2SHA256, SchemeNone:
			return fields[0]
		}
		return ""
	}
	return ""
}

// EvaluateCredentialMigration decides the upgrade's credential work from
// positive observations only. A migration requires a target strictly newer
// than the released v1.0.0 by SemVer precedence. Same-precedence detection is
// reported separately as Recover, which is diagnostic: it never authorizes a
// migration-only retry without the caller's own observed deployment
// acceptance. Unknown or malformed versions preserve the stored credential.
func EvaluateCredentialMigration(installed string, installedKnown bool, target string, scheme string, configured bool) CredentialMigration {
	m := CredentialMigration{
		Configured:       configured,
		InstalledVersion: normalizeVersion(installed),
		TargetVersion:    normalizeVersion(target),
		InstalledKnown:   installedKnown,
		Scheme:           scheme,
	}
	if !configured || !installedKnown {
		return m
	}
	installedV, installedOK := parseSemver(m.InstalledVersion)
	targetV, targetStr, targetOK := knownTargetVersion(target)
	if targetOK {
		m.TargetVersion = targetStr
		m.TargetKnown = true
	}
	if !installedOK || !targetOK {
		return m
	}
	if compareSemver(targetV, legacySemver) <= 0 {
		// v1.0.0 itself, a prerelease of it, an equal-precedence build, or an
		// older release never triggers an upgrade migration.
		return m
	}
	switch scheme {
	case SchemePBKDF2SHA256, SchemeNone:
		return m
	case SchemeArgon2id:
		m.Needed = true
	default:
		// Without the additive scheme line only the released v1.0.0 string is
		// a known legacy layout. A dev-installed credential is preserved.
		m.Needed = m.InstalledVersion == LegacyPasswordRelease
	}
	if m.Needed && compareSemver(installedV, targetV) == 0 {
		m.Recover = true
	}
	return m
}

// ProbeCredentialMigration reads the installed release version and combines it
// with the already-fetched auth status. A device with no installed CLI (a
// fresh install) reports no migration.
func (i *Installer) ProbeCredentialMigration(ctx context.Context, auth AuthState) (CredentialMigration, error) {
	installed, known := i.InstalledReleaseVersion(ctx)
	return EvaluateCredentialMigration(installed, known, i.Provider.Version(), auth.Scheme, auth.Configured), nil
}

// InstalledReleaseVersion runs the installed CLI's public `version` command.
func (i *Installer) InstalledReleaseVersion(ctx context.Context) (string, bool) {
	res, err := i.Dev.Run(ctx, device.Command{Args: VersionArgs(i.InstalledCLI()), MaxStdout: 4 << 10})
	if err != nil || res.ExitCode != 0 {
		return "", false
	}
	return ParseCLIVersion(string(res.Stdout) + string(res.Stderr))
}

// ProbePasswordMigrationCLI reports whether cli exposes the two secret-safe
// credential commands. It first reads each command's public help, then falls
// back to the CLI's global usage in case the flag help is terse. It never
// inspects the device's credential file. A release without them keeps the
// legacy credential.
func (i *Installer) ProbePasswordMigrationCLI(ctx context.Context, cli string) (bool, error) {
	flagHelp := true
	for _, sub := range []string{"verify-password", "migrate-password"} {
		res, err := i.Dev.Run(ctx, device.Command{
			Args:      DeviceCLI(cli, i.DataDir, "auth", sub, "-h"),
			MaxStdout: 64 << 10,
		})
		if err != nil {
			return false, fmt.Errorf("inspect %s support: %w", sub, err)
		}
		help := strings.ToLower(string(res.Stdout) + string(res.Stderr))
		if !strings.Contains(help, "password-stdin") {
			flagHelp = false
		}
	}
	if flagHelp {
		return true, nil
	}
	res, err := i.Dev.Run(ctx, device.Command{Args: []string{cli, "-h"}, MaxStdout: 64 << 10})
	if err != nil {
		return false, fmt.Errorf("inspect auth command usage: %w", err)
	}
	usage := strings.ToLower(string(res.Stdout) + string(res.Stderr))
	return strings.Contains(usage, "verify-password") && strings.Contains(usage, "migrate-password"), nil
}

// ProbeBase64PasswordCLI reports whether cli exposes the explicit base64 stdin
// flag on both credential commands. A release without it must never receive an
// exceptional password in the ordinary line mode.
func (i *Installer) ProbeBase64PasswordCLI(ctx context.Context, cli string) (bool, error) {
	flagHelp := true
	for _, sub := range []string{"verify-password", "migrate-password"} {
		res, err := i.Dev.Run(ctx, device.Command{
			Args:      DeviceCLI(cli, i.DataDir, "auth", sub, "-h"),
			MaxStdout: 64 << 10,
		})
		if err != nil {
			return false, fmt.Errorf("inspect %s base64 support: %w", sub, err)
		}
		help := strings.ToLower(string(res.Stdout) + string(res.Stderr))
		if !strings.Contains(help, "password-stdin-base64") {
			flagHelp = false
		}
	}
	if flagHelp {
		return true, nil
	}
	res, err := i.Dev.Run(ctx, device.Command{Args: []string{cli, "-h"}, MaxStdout: 64 << 10})
	if err != nil {
		return false, fmt.Errorf("inspect auth base64 usage: %w", err)
	}
	return strings.Contains(strings.ToLower(string(res.Stdout)+string(res.Stderr)), "password-stdin-base64"), nil
}

// VerifyRetainedPassword checks a kept v1.0.0 password against the existing
// credential with the pushed staged CLI, before anything is changed. The value
// travels on stdin and is never included in an error or log.
func (i *Installer) VerifyRetainedPassword(ctx context.Context, cli, password string) error {
	if err := ValidateRetainedPassword(password); err != nil {
		return err
	}
	args, stdin := passwordStdinArgs(
		AuthVerifyPasswordArgs(cli, i.DataDir),
		AuthVerifyPasswordBase64Args(cli, i.DataDir),
		password,
	)
	if !passwordFitsOneLine(password) {
		supported, err := i.ProbeBase64PasswordCLI(ctx, cli)
		if err != nil {
			return err
		}
		if !supported {
			return fmt.Errorf("%w: this existing password needs -password-stdin-base64, which the staged CLI does not support; nothing was changed", ErrBase64PasswordUnsupported)
		}
	}
	res, err := i.Dev.Run(ctx, device.Command{Args: args, Stdin: stdin})
	if err != nil {
		return fmt.Errorf("verify the existing administrator password: device command failed: %w", err)
	}
	if res.ExitCode != 0 {
		return ErrRetainedPasswordRejected
	}
	return nil
}

// MigrateRetainedPassword re-hashes the credential with the installed CLI
// after the health gate. It is idempotent: a credential already on the current
// KDF is accepted without a change. The legacy credential still verifies the
// same plaintext, so a failure leaves the device usable.
func (i *Installer) MigrateRetainedPassword(ctx context.Context, password string) error {
	if err := ValidateRetainedPassword(password); err != nil {
		return err
	}
	args, stdin := passwordStdinArgs(
		AuthMigratePasswordArgs(i.InstalledCLI(), i.DataDir),
		AuthMigratePasswordBase64Args(i.InstalledCLI(), i.DataDir),
		password,
	)
	if !passwordFitsOneLine(password) {
		supported, err := i.ProbeBase64PasswordCLI(ctx, i.InstalledCLI())
		if err != nil {
			return fmt.Errorf("%w: %v", ErrCredentialMigration, err)
		}
		if !supported {
			return fmt.Errorf("%w: the installed CLI does not support -password-stdin-base64, so this password's exact bytes cannot be re-hashed; the existing password still works", ErrCredentialMigration)
		}
	}
	res, err := i.Dev.Run(ctx, device.Command{Args: args, Stdin: stdin})
	if err != nil {
		return fmt.Errorf("%w: device command failed: %v", ErrCredentialMigration, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w (exit %d); the existing password still works", ErrCredentialMigration, res.ExitCode)
	}
	i.logf("administrator credential re-hashed with the current password KDF")
	return nil
}

// StartupSoundEnabled defaults to off when no running installation can answer.
func (i *Installer) StartupSoundEnabled(ctx context.Context) bool {
	res, err := i.Dev.Run(ctx, device.Command{
		Args:      DeviceCLI(i.InstalledCLI(), i.DataDir, "-json", "settings", "show"),
		MaxStdout: device.MaxTextRead,
	})
	if err != nil || res.ExitCode != 0 {
		return false
	}
	var snapshot struct {
		Values struct {
			Enabled bool `json:"startup_sound_enabled"`
		} `json:"values"`
	}
	return json.Unmarshal(res.Stdout, &snapshot) == nil && snapshot.Values.Enabled
}

// SetStartupSound persists whether the daemon keeps playing the startup jingle
// after the installation one-shot. The deployer transactionally cleared the
// one-shot marker after activation; this command only controls later boots and
// is intentionally a separate, non-fatal step after the health gate.
func (i *Installer) SetStartupSound(ctx context.Context, enabled bool) error {
	if _, err := i.run(ctx, device.Command{Args: StartupSoundArgs(i.InstalledCLI(), i.DataDir, enabled)}); err != nil {
		return fmt.Errorf("save startup jingle preference: %w", err)
	}
	if enabled {
		i.logf("startup jingle kept enabled for later boots")
	} else {
		i.logf("startup jingle disabled for later boots")
	}
	return nil
}

// SetPasswordInstalled changes the password with the installed CLI. It is used
// only after the health gate when a v1.0.0 rollback is no longer possible.
func (i *Installer) SetPasswordInstalled(ctx context.Context, password string) error {
	if err := ValidatePassword(password); err != nil {
		return err
	}
	cmd := device.Command{
		Args:  AuthSetPasswordArgs(i.InstalledCLI(), i.DataDir),
		Stdin: []byte(password + "\n"),
	}
	if _, err := i.runSecret(ctx, cmd, "auth set-password"); err != nil {
		return err
	}
	i.logf("admin password updated")
	return nil
}

// EnsureUpgradeCertificate creates the server certificate only when it is
// absent, without touching the admin password. It makes a replacement password
// safe to defer: the old daemon already has a working credential, and a
// rollback still finds a certificate it understands.
func (i *Installer) EnsureUpgradeCertificate(ctx context.Context, hostname, address string) error {
	certPath := path.Join(i.DataDir, "security", "server.crt")
	res, err := i.Dev.Run(ctx, device.Command{Args: []string{"test", "-e", certPath}})
	if err != nil {
		return fmt.Errorf("check the existing certificate before upgrading: %w", err)
	}
	switch res.ExitCode {
	case 0:
		return nil
	case 1:
	default:
		return fmt.Errorf("check the existing certificate before upgrading: exit %d", res.ExitCode)
	}
	ip := hostOnly(address)
	if adb, ok := i.Dev.(*device.ADB); ok && adb.USB {
		ip = ""
	}
	if _, err := i.run(ctx, device.Command{Args: CertInitArgs(i.CLI, i.DataDir, hostname, ip), MaxStdout: 64 << 10}); err != nil {
		return fmt.Errorf("create the missing server certificate before upgrading: %w", err)
	}
	i.logf("created the missing server certificate; the existing admin password was not changed")
	return nil
}
