// Package websecurity implements the HTTPS Web UI's local security store:
// a self-signed server certificate, a PBKDF2-HMAC-SHA-256 admin password,
// static opaque API keys, and server-side browser sessions.
//
// This deliberately replaces the draft's mandatory client-certificate mTLS:
// the HTTPS listener uses a self-signed certificate, browsers log in with the
// admin password, and automation can present a static API key. Keys and
// passwords are stored only as hashes; the plaintext API key is shown once.
//
// Records written before the PBKDF2 migration retain their Argon2id fields and
// stay verifiable, but a browser login never rewrites them. `capsulad-cli auth
// migrate-password` performs the explicit, atomic migration to a PBKDF2-only
// record. Verification and failed attempts leave the old record untouched; the
// committed migration is one-way, so a downgrade requires a password reset.
package websecurity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

const (
	sessionCookie = "capsulad_session"
	maxSessions   = 128
	maxAPIKeys    = 64
)

// Admin password hashing parameters. The persisted record carries the scheme
// name and every work factor explicitly, so verification never has to infer
// them from the record's shape.
const (
	// PasswordSchemePBKDF2 is the current admin password KDF.
	PasswordSchemePBKDF2 = "pbkdf2-sha256"
	// PasswordSchemeArgon2ID is the legacy scheme still accepted for records
	// written before the migration. It is never used for a new password.
	PasswordSchemeArgon2ID = "argon2id"

	pbkdf2Iterations = 600000
	pbkdf2SaltLen    = 16
	pbkdf2KeyLen     = 32

	// Legacy Argon2id bounds. A record outside them is rejected before any
	// expensive work, including before a worker process is spawned.
	legacyMaxTime    = 3
	legacyMaxMemory  = 32 * 1024
	legacyMaxThreads = 2
	legacySaltLen    = 16
	legacyKeyLen     = 32

	maxPasswordLen = 1024
)

// ErrPasswordNotSet reports that the store has no administrator password.
var ErrPasswordNotSet = errors.New("admin password is not set")

// ErrPasswordMismatch reports that a candidate did not match the stored
// credential. It never includes the candidate or the stored hash.
var ErrPasswordMismatch = errors.New("admin password does not match")

// ErrPasswordRecordChanged reports that another writer replaced the password
// record between verification and the atomic update. Nothing was written.
var ErrPasswordRecordChanged = errors.New("admin password record changed during migration; retry")

// ErrPasswordSchemeUnsupported reports a record written by an unknown or newer
// scheme. Migration leaves it untouched rather than guessing.
var ErrPasswordSchemeUnsupported = errors.New("unsupported admin password scheme; record left unchanged")

type Options struct {
	SessionIdle     time.Duration
	SessionAbsolute time.Duration
	// PasswordWorker is the absolute daemon executable, which handles the
	// private KDF command. The admin CLI uses the in-process implementation.
	PasswordWorker string
}

func DefaultOptions() Options {
	return Options{SessionIdle: 30 * time.Minute, SessionAbsolute: 12 * time.Hour}
}

type Store struct {
	root string
	opts Options

	mu       sync.Mutex
	doc      persisted
	sessions map[string]session
}

type persisted struct {
	Password *passwordRecord `json:"password,omitempty"`
	APIKeys  []apiKeyRecord  `json:"api_keys,omitempty"`
}

type passwordRecord struct {
	// v1.0.0 Argon2id fields. Migration replaces them with PBKDF2 only after
	// the current password has been verified.
	Salt    string `json:"salt,omitempty"`
	Hash    string `json:"hash,omitempty"`
	Time    uint32 `json:"time,omitempty"`
	Memory  uint32 `json:"memory,omitempty"`
	Threads uint8  `json:"threads,omitempty"`
	KeyLen  uint32 `json:"key_len,omitempty"`

	// PBKDF2, when present, is authoritative for the new daemon. It is absent
	// on a legacy record; plaintext verification then uses Argon2id and never
	// rewrites the record.
	PBKDF2 *pbkdf2Record `json:"pbkdf2,omitempty"`
}

// pbkdf2Record stores one PBKDF2-HMAC-SHA-256 derivation with its work factors
// explicit. Verification requires the exact scheme, iteration count, salt
// length and key length; anything else is an unsupported record, not a
// different-cost verification.
type pbkdf2Record struct {
	Scheme     string `json:"scheme"`
	Salt       string `json:"salt"`
	Hash       string `json:"hash"`
	Iterations uint32 `json:"iterations"`
	KeyLen     uint32 `json:"key_len"`
}

type apiKeyRecord struct {
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"`
	Hash      string     `json:"hash"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	Scopes    []string   `json:"scopes,omitempty"`
}

type APIKeyInfo struct {
	Name      string
	Prefix    string
	CreatedAt time.Time
	Revoked   bool
	// Scopes is the recorded grant. Missing or invalid scopes give no access.
	Scopes []string
}

// API-key scopes separate status polling, assistant controls, and full
// administration across the HTTP and MCP frontends.
const (
	// ScopeStatus is the read-only service identity: GET /api/status and the
	// public certificate.
	ScopeStatus = "status"
	// ScopeAssistant covers ordinary speaker controls and implies ScopeStatus.
	ScopeAssistant = "assistant"
	// ScopeOperator is full daemon administration, exposed by the MCP frontend
	// as the operator tool set. It implies ScopeAssistant and ScopeStatus.
	ScopeOperator = "operator"
)

// KnownScopes lists the scopes an API key may be issued with.
func KnownScopes() []string { return []string{ScopeStatus, ScopeAssistant, ScopeOperator} }

func scopeLevel(scope string) int {
	switch scope {
	case ScopeStatus:
		return 1
	case ScopeAssistant:
		return 2
	case ScopeOperator:
		return 3
	default:
		return 0
	}
}

// grantLevel returns the highest held scope, or zero for a missing or invalid grant.
func grantLevel(held []string) int {
	level := 0
	for _, scope := range held {
		rank := scopeLevel(scope)
		if rank == 0 {
			return 0
		}
		level = max(level, rank)
	}
	return level
}

// ScopesAllow reports whether a valid grant satisfies a known requirement.
func ScopesAllow(held []string, required string) bool {
	rank := scopeLevel(required)
	return rank != 0 && grantLevel(held) >= rank
}

// normalizeScopes validates and canonicalizes a requested grant. Issuance
// without an explicit scope records a status-only grant.
func normalizeScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return []string{ScopeStatus}, nil
	}
	seen := make(map[string]bool, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.TrimSpace(scope)
		if scopeLevel(scope) == 0 {
			return nil, fmt.Errorf("unknown API key scope %q (known: %s)", scope, strings.Join(KnownScopes(), ", "))
		}
		if seen[scope] {
			continue
		}
		seen[scope] = true
		out = append(out, scope)
	}
	sort.Strings(out)
	return out, nil
}

type session struct {
	created time.Time
	last    time.Time
}

func Open(root string, opts Options) *Store {
	if opts.SessionIdle <= 0 {
		defaults := DefaultOptions()
		opts.SessionIdle, opts.SessionAbsolute = defaults.SessionIdle, defaults.SessionAbsolute
	}
	return &Store{root: root, opts: opts, sessions: map[string]session{}}
}

func (s *Store) Root() string { return s.root }

func (s *Store) CertPath() string        { return filepath.Join(s.root, "server.crt") }
func (s *Store) KeyPath() string         { return filepath.Join(s.root, "server.key") }
func (s *Store) credentialsPath() string { return filepath.Join(s.root, "credentials.json") }

// Load reads persisted credentials. A missing file is a valid uninitialized
// state, not an error.
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := readCredentials(s.credentialsPath())
	if err != nil {
		return err
	}
	s.doc = doc
	return nil
}

// CredentialsPath names the persisted credential document. The daemon watches
// it so an out-of-process local administrator (`capsulad-cli auth ...`) converges
// live sessions without polling.
func (s *Store) CredentialsPath() string { return s.credentialsPath() }

func (s *Store) lockCredentials() (func(), error) {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, err
	}
	return acquireCredentialsLock(filepath.Join(s.root, "credentials.lock"))
}

// readCredentials reads the persisted document. A missing file is an empty
// document, not an error.
func readCredentials(path string) (persisted, error) {
	var doc persisted
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return doc, nil
	}
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, fmt.Errorf("parse credentials: %w", err)
	}
	return doc, nil
}

// Reload re-reads credentials changed by another process and reports whether
// the admin password changed. A password change invalidates every in-memory
// session; API-key edits leave sessions intact. The file lock keeps a reload
// that raced a writer from adopting the pre-write document.
func (s *Store) Reload() (passwordChanged bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockCredentials()
	if err != nil {
		return false, err
	}
	defer unlock()
	doc, err := readCredentials(s.credentialsPath())
	if err != nil {
		return false, err
	}
	before := passwordFingerprint(s.doc.Password)
	after := passwordFingerprint(doc.Password)
	s.doc = doc
	if before != after {
		s.sessions = map[string]session{}
		return true, nil
	}
	return false, nil
}

// updateCredentials runs one persisted mutation against the freshest document
// while holding the cross-process lock, then saves and adopts it. A stale Store
// handle therefore cannot revert a change another process made in the meantime.
func (s *Store) updateCredentials(fn func(*persisted) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockCredentials()
	if err != nil {
		return err
	}
	defer unlock()
	doc, err := readCredentials(s.credentialsPath())
	if err != nil {
		return err
	}
	changed, err := fn(&doc)
	if err != nil {
		return err
	}
	if changed {
		if err := s.persistDoc(doc); err != nil {
			return err
		}
	}
	s.doc = doc
	return nil
}

func (s *Store) persistDoc(doc persisted) error {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.credentialsPath(), data, 0o600)
}

// --- admin password --------------------------------------------------------

func (s *Store) PasswordSet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.doc.Password != nil
}

// PasswordScheme reports the stored credential's explicit scheme: the PBKDF2
// scheme name, PasswordSchemeArgon2ID for a still-unmigrated legacy record, or
// an empty string when no password is set. It does not expose a hash.
func (s *Store) PasswordScheme() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return passwordScheme(s.doc.Password)
}

// SetPassword hashes and stores the admin password with the current scheme,
// invalidating browser sessions. It always writes a PBKDF2-only record.
func (s *Store) SetPassword(password string) error {
	if err := validatePasswordLength(password); err != nil {
		return err
	}
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	hash := derivePBKDF2(password, salt)
	rec := &passwordRecord{PBKDF2: &pbkdf2Record{
		Scheme:     PasswordSchemePBKDF2,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Hash:       base64.StdEncoding.EncodeToString(hash),
		Iterations: pbkdf2Iterations,
		KeyLen:     pbkdf2KeyLen,
	}}
	if err := s.updateCredentials(func(doc *persisted) (bool, error) {
		doc.Password = rec
		return true, nil
	}); err != nil {
		return err
	}
	// A password change invalidates every browser session.
	s.mu.Lock()
	s.sessions = map[string]session{}
	s.mu.Unlock()
	return nil
}

// MigratePassword explicitly upgrades a legacy Argon2id record to PBKDF2 after
// proving the current plaintext. The atomic write replaces the legacy record
// with a PBKDF2-only record, so the migration commit is one-way: a downgrade
// after it requires setting a new password on the older binary. Before the
// commit, verification and a failed attempt leave the old record untouched.
// It is idempotent on an already-migrated credential and writes nothing when
// the candidate is wrong or the record changed underneath it.
//
// The first return value reports whether the record was rewritten.
func (s *Store) MigratePassword(password string) (bool, error) {
	if err := validatePasswordLength(password); err != nil {
		return false, err
	}
	rec, ok := s.snapshotPassword()
	if !ok {
		return false, ErrPasswordNotSet
	}
	if rec.PBKDF2 != nil {
		if rec.PBKDF2.Scheme != PasswordSchemePBKDF2 {
			return false, fmt.Errorf("%w: %q", ErrPasswordSchemeUnsupported, rec.PBKDF2.Scheme)
		}
		if verifyPBKDF2(rec.PBKDF2, password) {
			return false, nil
		}
		return false, ErrPasswordMismatch
	}
	valid, err := s.verifyLegacyPassword(&rec, password)
	if err != nil {
		return false, err
	}
	if !valid {
		return false, ErrPasswordMismatch
	}

	// Derive only after the current plaintext is proven. The atomic update
	// then re-checks the record under the cross-process lock so a concurrent
	// password change cannot be overwritten with a stale derivation.
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return false, err
	}
	hash := derivePBKDF2(password, salt)
	upgraded := &passwordRecord{PBKDF2: &pbkdf2Record{
		Scheme:     PasswordSchemePBKDF2,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Hash:       base64.StdEncoding.EncodeToString(hash),
		Iterations: pbkdf2Iterations,
		KeyLen:     pbkdf2KeyLen,
	}}
	changed := false
	err = s.updateCredentials(func(doc *persisted) (bool, error) {
		cur := doc.Password
		if cur == nil {
			return false, ErrPasswordNotSet
		}
		if cur.PBKDF2 != nil {
			// Another process migrated while this one was verifying. Accept
			// the same plaintext idempotently; a different credential is a
			// stale result and must not be overwritten.
			if cur.PBKDF2.Scheme == PasswordSchemePBKDF2 && verifyPBKDF2(cur.PBKDF2, password) {
				return false, nil
			}
			return false, ErrPasswordRecordChanged
		}
		if !sameLegacyRecord(cur, &rec) {
			return false, ErrPasswordRecordChanged
		}
		// Commit the migration as PBKDF2-only. The legacy Argon2id verifier
		// does not stay durable; it is replaced in the same atomic write.
		doc.Password = upgraded
		changed = true
		return true, nil
	})
	if err != nil {
		return false, err
	}
	if changed {
		s.mu.Lock()
		s.sessions = map[string]session{}
		s.mu.Unlock()
	}
	return changed, nil
}

// VerifyPassword checks a candidate in constant time.
func (s *Store) VerifyPassword(password string) bool {
	valid, _ := s.CheckPassword(password)
	return valid
}

// CheckPassword distinguishes invalid credentials from a failed KDF worker.
func (s *Store) CheckPassword(password string) (bool, error) {
	rec, ok := s.snapshotPassword()
	if !ok || len(password) > maxPasswordLen {
		return false, nil
	}
	if rec.PBKDF2 != nil {
		return verifyPBKDF2(rec.PBKDF2, password), nil
	}
	return s.verifyLegacyPassword(&rec, password)
}

// snapshotPassword copies the current record so verification never reads a
// document another goroutine is replacing.
func (s *Store) snapshotPassword() (passwordRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.doc.Password == nil {
		return passwordRecord{}, false
	}
	rec := *s.doc.Password
	if s.doc.Password.PBKDF2 != nil {
		p := *s.doc.Password.PBKDF2
		rec.PBKDF2 = &p
	}
	return rec, true
}

func validatePasswordLength(password string) error {
	if len(password) < 8 {
		return fmt.Errorf("admin password must be at least 8 characters")
	}
	if len(password) > maxPasswordLen {
		return fmt.Errorf("admin password is too long")
	}
	return nil
}

func passwordScheme(rec *passwordRecord) string {
	if rec == nil {
		return ""
	}
	if rec.PBKDF2 != nil {
		return rec.PBKDF2.Scheme
	}
	if rec.Salt != "" || rec.Hash != "" || rec.Time != 0 || rec.Memory != 0 ||
		rec.Threads != 0 || rec.KeyLen != 0 {
		return PasswordSchemeArgon2ID
	}
	return ""
}

// sameLegacyRecord reports whether two legacy-only records name the same
// credential. PBKDF2 presence is checked separately by the caller.
func sameLegacyRecord(a, b *passwordRecord) bool {
	return a.Salt == b.Salt && a.Hash == b.Hash && a.Time == b.Time &&
		a.Memory == b.Memory && a.Threads == b.Threads && a.KeyLen == b.KeyLen
}

// passwordFingerprint covers every field that changes verification semantics,
// so Reload notices both a scheme migration and an ordinary password change.
func passwordFingerprint(rec *passwordRecord) string {
	if rec == nil {
		return ""
	}
	out := fmt.Sprintf("%s|%s|%d|%d|%d|%d", rec.Salt, rec.Hash, rec.Time, rec.Memory, rec.Threads, rec.KeyLen)
	if rec.PBKDF2 != nil {
		out += fmt.Sprintf("|%s|%s|%s|%d|%d", rec.PBKDF2.Scheme, rec.PBKDF2.Salt,
			rec.PBKDF2.Hash, rec.PBKDF2.Iterations, rec.PBKDF2.KeyLen)
	}
	return out
}

// derivePBKDF2 runs the current scheme in-process. The cost is fixed by the
// scheme constants, so a hostile record cannot make it unbounded.
func derivePBKDF2(password string, salt []byte) []byte {
	return pbkdf2.Key([]byte(password), salt, pbkdf2Iterations, pbkdf2KeyLen, sha256.New)
}

// verifyPBKDF2 enforces the exact scheme and bounds before deriving.
func verifyPBKDF2(rec *pbkdf2Record, password string) bool {
	if rec == nil || rec.Scheme != PasswordSchemePBKDF2 ||
		rec.Iterations != pbkdf2Iterations || rec.KeyLen != pbkdf2KeyLen {
		return false
	}
	salt, err := decodeExact(rec.Salt, pbkdf2SaltLen)
	if err != nil {
		return false
	}
	want, err := decodeExact(rec.Hash, pbkdf2KeyLen)
	if err != nil {
		return false
	}
	got := derivePBKDF2(password, salt)
	return subtle.ConstantTimeCompare(want, got) == 1
}

// verifyLegacyPassword accepts an unmigrated Argon2id record. Work factors are
// bounded strictly before the bounded worker runs; a malformed record fails
// closed rather than attempting a different derivation.
func (s *Store) verifyLegacyPassword(rec *passwordRecord, password string) (bool, error) {
	if rec == nil || rec.Time == 0 || rec.Time > legacyMaxTime ||
		rec.Memory == 0 || rec.Memory > legacyMaxMemory ||
		rec.Threads == 0 || rec.Threads > legacyMaxThreads ||
		rec.KeyLen != legacyKeyLen {
		return false, nil
	}
	salt, err := decodeExact(rec.Salt, legacySaltLen)
	if err != nil {
		return false, nil
	}
	want, err := decodeExact(rec.Hash, legacyKeyLen)
	if err != nil {
		return false, nil
	}
	got, err := s.derivePassword(password, salt, rec.Time, rec.Memory, rec.Threads, rec.KeyLen)
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(want, got) == 1, nil
}

func decodeExact(encoded string, want int) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	if len(raw) != want {
		return nil, fmt.Errorf("invalid credential field length")
	}
	return raw, nil
}

// --- API keys --------------------------------------------------------------

var keyNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// CreateAPIKey issues a status-only key. The plaintext is returned exactly
// once; the stored credential contains only its hash and identifying prefix.
func (s *Store) CreateAPIKey(name string) (string, APIKeyInfo, error) {
	return s.CreateAPIKeyWithScopes(name, nil)
}

// CreateAPIKeyWithScopes issues a key restricted to the given scopes. An empty
// scope list defaults to ScopeStatus at issuance.
func (s *Store) CreateAPIKeyWithScopes(name string, scopes []string) (string, APIKeyInfo, error) {
	if !keyNameRe.MatchString(name) {
		return "", APIKeyInfo{}, fmt.Errorf("key name must match %s", keyNameRe)
	}
	normalized, err := normalizeScopes(scopes)
	if err != nil {
		return "", APIKeyInfo{}, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", APIKeyInfo{}, err
	}
	token := "capsulad_" + base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(token))
	rec := apiKeyRecord{
		Name: name, Prefix: token[:16], Hash: hex.EncodeToString(sum[:]), CreatedAt: time.Now().UTC(),
		Scopes: normalized,
	}
	var created APIKeyInfo
	err = s.updateCredentials(func(doc *persisted) (bool, error) {
		pruneRevoked(doc, time.Now().UTC())
		if activeKeyCount(*doc) >= maxAPIKeys {
			return false, fmt.Errorf("maximum of %d API keys reached", maxAPIKeys)
		}
		for _, existing := range doc.APIKeys {
			if existing.Name == name {
				return false, fmt.Errorf("API key %q already exists", name)
			}
		}
		doc.APIKeys = append(doc.APIKeys, rec)
		created = infoFromRecord(rec)
		return true, nil
	})
	if err != nil {
		return "", APIKeyInfo{}, err
	}
	return token, created, nil
}

func infoFromRecord(rec apiKeyRecord) APIKeyInfo {
	return APIKeyInfo{
		Name: rec.Name, Prefix: rec.Prefix, CreatedAt: rec.CreatedAt,
		Revoked: rec.RevokedAt != nil, Scopes: append([]string(nil), rec.Scopes...),
	}
}

func (s *Store) VerifyAPIKey(token string) bool {
	_, _, ok := s.APIKeyScopes(token)
	return ok
}

// APIKeyScopes resolves a presented key to its info and grant. Revoked or
// unknown keys and records without a valid explicit grant report ok=false.
func (s *Store) APIKeyScopes(token string) (APIKeyInfo, []string, bool) {
	if token == "" {
		return APIKeyInfo{}, nil, false
	}
	sum := sha256.Sum256([]byte(token))
	got := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.doc.APIKeys {
		if rec.RevokedAt != nil {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(got)) == 1 && grantLevel(rec.Scopes) != 0 {
			info := infoFromRecord(rec)
			return info, info.Scopes, true
		}
	}
	return APIKeyInfo{}, nil, false
}

// Revoked keys stay visible for a grace period so an administrator can see
// that a credential was revoked, then they are removed from the store. Keeping
// them forever would eventually exhaust the active-key budget with unusable
// records.
const revokedKeyRetention = 7 * 24 * time.Hour

// pruneRevoked drops tombstones past the retention window and reports whether
// the document changed. It is shared by the listing and the create path so a
// long-lived installation cannot accrete tombstones forever.
func pruneRevoked(doc *persisted, now time.Time) bool {
	kept := doc.APIKeys[:0]
	for _, rec := range doc.APIKeys {
		if rec.RevokedAt != nil && now.Sub(*rec.RevokedAt) >= revokedKeyRetention {
			continue
		}
		kept = append(kept, rec)
	}
	changed := len(kept) != len(doc.APIKeys)
	doc.APIKeys = kept
	return changed
}

// activeKeyCount is the issuance budget: tombstones awaiting their grace period
// do not consume a slot.
func activeKeyCount(doc persisted) int {
	n := 0
	for _, rec := range doc.APIKeys {
		if rec.RevokedAt == nil {
			n++
		}
	}
	return n
}

func (s *Store) ListAPIKeys() []APIKeyInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc := s.doc
	now := time.Now().UTC()
	if unlock, err := s.lockCredentials(); err == nil {
		defer unlock()
		if fresh, err := readCredentials(s.credentialsPath()); err == nil {
			doc = fresh
			if pruneRevoked(&doc, now) {
				// A failed rewrite leaves the tombstones on disk; the next
				// listing retries. The catalog must still render without an
				// I/O error path.
				_ = s.persistDoc(doc)
			}
		}
	} else {
		// Without the lock, prune only the in-memory copy and never rewrite a
		// document another process may be changing.
		pruneRevoked(&doc, now)
	}
	s.doc = doc
	out := make([]APIKeyInfo, 0, len(doc.APIKeys))
	for _, rec := range doc.APIKeys {
		out = append(out, infoFromRecord(rec))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) RevokeAPIKey(name string) error {
	return s.updateCredentials(func(doc *persisted) (bool, error) {
		for i := range doc.APIKeys {
			if doc.APIKeys[i].Name != name {
				continue
			}
			if doc.APIKeys[i].RevokedAt != nil {
				return false, nil
			}
			now := time.Now().UTC()
			doc.APIKeys[i].RevokedAt = &now
			return true, nil
		}
		return false, fmt.Errorf("API key %q not found", name)
	})
}

func (s *Store) ActiveAPIKeyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, rec := range s.doc.APIKeys {
		if rec.RevokedAt == nil && grantLevel(rec.Scopes) != 0 {
			n++
		}
	}
	return n
}

// --- browser sessions ------------------------------------------------------

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) NewSession() (string, time.Time, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", time.Time{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	now := time.Now()
	expiry := now.Add(s.opts.SessionAbsolute)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sessions) >= maxSessions {
		// Evict the least recently used session rather than growing unbounded.
		var oldestKey string
		var oldest time.Time
		for key, sess := range s.sessions {
			if oldestKey == "" || sess.last.Before(oldest) {
				oldestKey, oldest = key, sess.last
			}
		}
		delete(s.sessions, oldestKey)
	}
	s.sessions[hashToken(token)] = session{created: now, last: now}
	return token, expiry, nil
}

func (s *Store) ValidateSession(token string) bool {
	if token == "" {
		return false
	}
	now := time.Now()
	key := hashToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[key]
	if !ok {
		return false
	}
	if now.Sub(sess.last) > s.opts.SessionIdle || now.Sub(sess.created) > s.opts.SessionAbsolute {
		delete(s.sessions, key)
		return false
	}
	sess.last = now
	s.sessions[key] = sess
	return true
}

func (s *Store) RevokeSession(token string) {
	if token == "" {
		return
	}
	s.mu.Lock()
	delete(s.sessions, hashToken(token))
	s.mu.Unlock()
}

func (s *Store) RevokeAllSessions() {
	s.mu.Lock()
	s.sessions = map[string]session{}
	s.mu.Unlock()
}

// --- self-signed server certificate ---------------------------------------

type CertOptions struct {
	Hostname string
	IPs      []string
	Days     int
}

type CertInfo struct {
	Subject     string
	DNSNames    []string
	IPAddresses []string
	NotBefore   time.Time
	NotAfter    time.Time
	Fingerprint string // sha256 hex of the DER certificate
}

func (s *Store) InitServerCert(opts CertOptions) (CertInfo, error) {
	if _, err := os.Stat(s.CertPath()); err == nil {
		return CertInfo{}, fmt.Errorf("server certificate already exists; use renew")
	}
	return s.newServerCert(opts)
}

func (s *Store) RenewServerCert(opts CertOptions) (CertInfo, error) {
	return s.newServerCert(opts)
}

func (s *Store) newServerCert(opts CertOptions) (CertInfo, error) {
	if opts.Days <= 0 {
		opts.Days = 397
	}
	if opts.Hostname == "" {
		opts.Hostname, _ = os.Hostname()
	}
	if opts.Hostname == "" {
		opts.Hostname = "capsula.local"
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return CertInfo{}, err
	}
	now := time.Now().UTC()
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	seenIP := map[string]bool{"127.0.0.1": true, "::1": true}
	for _, raw := range opts.IPs {
		if ip := net.ParseIP(raw); ip != nil && !seenIP[ip.String()] {
			seenIP[ip.String()] = true
			ips = append(ips, ip)
		}
	}
	dns := []string{"localhost"}
	if !containsString(dns, opts.Hostname) {
		dns = append(dns, opts.Hostname)
	}
	tpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: opts.Hostname, Organization: []string{"Capsulad Web UI"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(0, 0, opts.Days),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              dns,
		IPAddresses:           ips,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return CertInfo{}, err
	}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return CertInfo{}, err
	}
	if err := writeAtomic(s.KeyPath(), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustMarshalKey(key)}), 0o600); err != nil {
		return CertInfo{}, err
	}
	if err := writeAtomic(s.CertPath(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return CertInfo{}, err
	}
	return certInfoFrom(tpl, der), nil
}

func certInfoFrom(cert *x509.Certificate, der []byte) CertInfo {
	sum := sha256.Sum256(der)
	info := CertInfo{
		Subject: cert.Subject.CommonName, DNSNames: append([]string(nil), cert.DNSNames...),
		NotBefore: cert.NotBefore, NotAfter: cert.NotAfter,
		Fingerprint: hex.EncodeToString(sum[:]),
	}
	for _, ip := range cert.IPAddresses {
		info.IPAddresses = append(info.IPAddresses, ip.String())
	}
	return info
}

// CertStatus returns the current certificate metadata.
func (s *Store) CertStatus() (CertInfo, error) {
	data, err := os.ReadFile(s.CertPath())
	if err != nil {
		return CertInfo{}, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return CertInfo{}, fmt.Errorf("server certificate is not PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return CertInfo{}, err
	}
	return certInfoFrom(cert, cert.Raw), nil
}

// TLSConfig builds the self-signed HTTPS configuration. No client certificate
// is requested or required; authentication happens at the HTTP layer.
func (s *Store) TLSConfig() (*tls.Config, error) {
	if _, err := os.Stat(s.CertPath()); err != nil {
		return nil, fmt.Errorf("server certificate missing; run `capsulad-cli auth init`")
	}
	pair, err := tls.LoadX509KeyPair(s.CertPath(), s.KeyPath())
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
	}, nil
}

// Ready reports whether the Web UI can start: a certificate and password exist.
func (s *Store) Ready() bool {
	if _, err := os.Stat(s.CertPath()); err != nil {
		return false
	}
	if _, err := os.Stat(s.KeyPath()); err != nil {
		return false
	}
	return s.PasswordSet()
}

// Status is a non-secret summary for diagnostics and the SystemService.
type Status struct {
	HTTPSEnabled      bool
	BootstrapComplete bool
	AdminPasswordSet  bool
	ActiveAPIKeys     int
	ListenAddresses   []string
	ServerFingerprint string
	ServerExpiry      time.Time
	ServerDNSNames    []string
	ServerIPAddresses []string
}

func (s *Store) Status(listen []string) Status {
	st := Status{
		HTTPSEnabled: true, BootstrapComplete: s.Ready(), AdminPasswordSet: s.PasswordSet(),
		ActiveAPIKeys: s.ActiveAPIKeyCount(), ListenAddresses: append([]string(nil), listen...),
	}
	if info, err := s.CertStatus(); err == nil {
		st.ServerFingerprint = info.Fingerprint
		st.ServerExpiry = info.NotAfter
		st.ServerDNSNames = info.DNSNames
		st.ServerIPAddresses = info.IPAddresses
	}
	return st
}

// SessionCookieName is shared with the Web UI.
func SessionCookieName() string { return sessionCookie }

// --- helpers ---------------------------------------------------------------

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func randomSerial() *big.Int {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		panic(err)
	}
	return n
}

func mustMarshalKey(key *ecdsa.PrivateKey) []byte {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		panic(err)
	}
	return der
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
