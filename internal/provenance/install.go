package provenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"capsulad/internal/artifact"
	"capsulad/internal/firstparty"
	"capsulad/internal/manifest"
)

// InstallStatus is the evidence verdict for one package.
type InstallStatus string

const (
	InstallVerified           InstallStatus = "verified"
	InstallNotProvided        InstallStatus = "not_provided"
	InstallVerificationFailed InstallStatus = "verification_failed"
	InstallUnavailable        InstallStatus = "unavailable"
	InstallNotConfigured      InstallStatus = "not_configured"
)

// InstallEvidence records whether the package itself carries a readable
// Sigstore bundle. A declaration whose bundle is missing or malformed is not
// attached evidence.
type InstallEvidence string

const (
	EvidenceNone     InstallEvidence = "none"
	EvidenceAttached InstallEvidence = "github_attestation"
)

// InstallOutcome is the shared install-time provenance evaluation. Digest is
// always the canonical artifact digest of the exact staged bytes; for attached
// evidence SubjectSHA256 is the executable the attestation names.
type InstallOutcome struct {
	AppID, AppName, Runtime, Digest, SubjectSHA256                                string
	Status                                                                        InstallStatus
	Evidence                                                                      InstallEvidence
	Detail                                                                        string
	VerifiedRepository, VerifiedRepositoryID, VerifiedWorkflow, VerifiedCommitSHA string
	VerifiedAtUnixMS                                                              int64
	VerifierFingerprint                                                           string
	SignerFingerprint                                                             string
	TrustedRootCurrent                                                            bool
}

// RequiresConfirmation reports the one consent gate: a native package with no
// actual attached evidence and no verified official attestation.
func (o InstallOutcome) RequiresConfirmation() bool {
	return o.Runtime == string(manifest.RuntimeNative) && o.Evidence == EvidenceNone && o.Status != InstallVerified
}

// ErrConfirmationRequired and ErrConfirmationMismatch classify the install
// policy errors. Callers use errors.Is and the concrete errors for fields.
var ErrConfirmationRequired = errors.New("native provenance confirmation required")
var ErrConfirmationMismatch = errors.New("confirmed package digest does not match staged package")

// ConfirmationRequiredError names the package a consent prompt is for.
type ConfirmationRequiredError struct{ AppID, AppName, Digest string }

func (e *ConfirmationRequiredError) Error() string {
	return fmt.Sprintf("%s: %s", ErrConfirmationRequired, e.AppName)
}
func (e *ConfirmationRequiredError) Unwrap() error { return ErrConfirmationRequired }

// ConfirmationMismatchError reports that approved and staged bytes differ.
type ConfirmationMismatchError struct{ AppID, Confirmed, Actual string }

func (e *ConfirmationMismatchError) Error() string { return ErrConfirmationMismatch.Error() }
func (e *ConfirmationMismatchError) Unwrap() error { return ErrConfirmationMismatch }

// ValidateInstallConfirmation enforces the shared consent contract. A
// non-empty confirmedSHA must equal the staged digest even when the new bytes
// carry evidence. allow is the explicit non-interactive automation opt-in.
func ValidateInstallConfirmation(o InstallOutcome, confirmedSHA string, allow bool) error {
	if confirmedSHA != "" && confirmedSHA != o.Digest {
		return &ConfirmationMismatchError{o.AppID, confirmedSHA, o.Digest}
	}
	if o.RequiresConfirmation() && confirmedSHA == "" && !allow {
		return &ConfirmationRequiredError{o.AppID, o.AppName, o.Digest}
	}
	return nil
}

// DefaultOrigin is the online build-provenance verifier used by the daemon and
// the CLI. Verification is not configurable: there is no flag, environment
// variable or data-dir file that changes or disables this origin.
const DefaultOrigin = "https://capsulad-provenance.vercel.app"

// NewDefaultClient builds the verifier client for DefaultOrigin.
func NewDefaultClient() (*Client, error) {
	return NewClient(DefaultOrigin)
}

// CheckInstall evaluates a staged artifact.Package with the shared policy.
func CheckInstall(ctx context.Context, c *Client, pkg *artifact.Package) (InstallOutcome, error) {
	if pkg == nil || pkg.Manifest == nil || pkg.Dir == "" {
		return InstallOutcome{}, errors.New("package is required")
	}
	return CheckPackageDir(ctx, c, pkg.Dir, pkg.Manifest)
}

// CheckPackageDir evaluates one staged or installed package tree. It never
// reads outside dir and performs at most one bound verifier request. A digest
// failure is returned to the caller rather than downgraded to an evidence
// verdict, so staging cannot proceed without a canonical digest.
func CheckPackageDir(ctx context.Context, c *Client, dir string, m *manifest.Manifest) (InstallOutcome, error) {
	if m == nil || dir == "" {
		return InstallOutcome{}, errors.New("package is required")
	}
	o := InstallOutcome{AppID: m.ID, AppName: m.Name, Runtime: string(m.Entrypoint.Runtime), Evidence: EvidenceNone, VerifierFingerprint: c.Fingerprint(), SignerFingerprint: c.SignerFingerprint()}
	if o.AppName == "" {
		o.AppName = o.AppID
	}
	digest, err := artifact.DigestContext(ctx, dir)
	if err != nil {
		return o, err
	}
	o.Digest = digest
	req := Request{Kind: KindFirstPartyApp, SHA256: digest}
	o.SubjectSHA256 = digest

	if decl := m.GitHubAttestation; decl != nil {
		bundle, bundleErr := packageFile(dir, decl.Bundle, MaxBundleBytes)
		if bundleErr != nil || !installBundleShaped(bundle) {
			o.Status = InstallVerificationFailed
			o.Detail = "the declared attestation bundle is unreadable or malformed"
			return o, nil
		}
		o.Evidence = EvidenceAttached
		if decl.Subject == "" || path.Clean(decl.Subject) != path.Clean(m.Entrypoint.Path) {
			o.Status = InstallVerificationFailed
			o.Detail = "the declared attestation subject does not match the native entrypoint"
			o.SubjectSHA256 = ""
			return o, nil
		}
		hash, err := hashPackageFile(ctx, dir, m.Entrypoint.Path)
		if err != nil {
			if ctx.Err() != nil {
				return o, ctx.Err()
			}
			o.Status = InstallVerificationFailed
			o.Detail = "the declared native executable could not be read"
			o.SubjectSHA256 = ""
			return o, nil
		}
		o.SubjectSHA256 = hash
		req = Request{Kind: KindGitHubAttestation, SHA256: hash, Repository: decl.Repository, Workflow: decl.Workflow, Bundle: string(bundle)}
	}

	if c == nil {
		o.Status = InstallNotConfigured
		o.Detail = "provenance verification is not configured"
		if o.Evidence == EvidenceNone {
			o.SubjectSHA256 = ""
		}
		return o, nil
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	res, err := c.Verify(verifyCtx, req)
	if err != nil {
		if ctx.Err() != nil {
			return o, ctx.Err()
		}
		if errors.Is(err, ErrInvalidRequest) {
			o.Status = InstallVerificationFailed
			o.Detail = "the declared provenance evidence is invalid"
		} else {
			o.Status = InstallUnavailable
			o.Detail = "the provenance verifier is unavailable; this is not a verification failure"
		}
		return o, nil
	}
	switch res.Status {
	case StatusVerified:
		mismatch := false
		if o.Evidence == EvidenceNone {
			mismatch = !strings.EqualFold(res.Repository, firstparty.Repository) || res.RepositoryID != firstparty.RepositoryID || res.Workflow != firstparty.AppWorkflow || !strings.HasPrefix(res.WorkflowRef, "refs/tags/")
		} else {
			d := m.GitHubAttestation
			parts := strings.SplitN(d.Workflow, "@", 2)
			mismatch = !strings.EqualFold(res.Repository, d.Repository) || (parts[0] != "" && res.Workflow != parts[0]) || (len(parts) == 2 && res.WorkflowRef != parts[1])
		}
		if mismatch {
			o.Status = InstallUnavailable
			o.Detail = "the verifier returned inconsistent evidence"
			return o, nil
		}
		o.Status = InstallVerified
		o.Detail = "published build attestation matches the installed bytes"
		o.VerifiedRepository = res.Repository
		o.VerifiedRepositoryID = res.RepositoryID
		o.VerifiedWorkflow = res.Workflow
		if res.WorkflowRef != "" {
			o.VerifiedWorkflow += "@" + res.WorkflowRef
		}
		o.VerifiedCommitSHA = res.CommitSHA
		o.VerifiedAtUnixMS = res.VerifiedAtUnixMS
		o.TrustedRootCurrent = res.TrustedRootCurrent != nil && *res.TrustedRootCurrent
	case StatusNotFound:
		o.Status = InstallNotProvided
		o.Detail = "no published build attestation matches the installed bytes"
	case StatusVerificationFailed:
		o.Status = InstallVerificationFailed
		o.Detail = "the provenance evidence did not verify"
	default:
		o.Status = InstallUnavailable
		o.Detail = "the provenance verifier is unavailable; this is not a verification failure"
	}
	return o, nil
}
func packageFile(root, rel string, max int64) ([]byte, error) {
	clean := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return nil, errors.New("invalid package path")
	}
	cur := root
	for _, part := range strings.Split(clean, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("symlink in package path")
		}
	}
	f, err := os.Open(cur)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > max {
		return nil, errors.New("invalid package file")
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("package file too large")
	}
	return b, nil
}

func hashPackageFile(ctx context.Context, root, rel string) (string, error) {
	clean := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("invalid package path")
	}
	cur := root
	for _, part := range strings.Split(clean, "/") {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("symlink in package path")
		}
	}
	f, err := os.Open(cur)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 48<<20 {
		return "", errors.New("invalid executable")
	}
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var nread int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, e := f.Read(buf)
		if n > 0 {
			nread += int64(n)
			if nread > 48<<20 {
				return "", errors.New("executable too large")
			}
			_, _ = h.Write(buf[:n])
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", e
		}
	}
	if nread != info.Size() {
		return "", errors.New("executable changed while hashing")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// installBundleShaped reports whether data is a Sigstore bundle document, or a
// JSONL list of them, with populated trust and signature material. It is a
// structural check only: nothing is verified locally. Empty members and
// declarations, null members and non-DSSE bundles are not attached evidence.
func installBundleShaped(data []byte) bool {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return false
	}
	if json.Valid(data) {
		return installBundleDocumentShaped(data)
	}
	seen := false
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !json.Valid(line) {
			return false
		}
		if installBundleDocumentShaped(line) {
			seen = true
		}
	}
	return seen
}

func installBundleDocumentShaped(data []byte) bool {
	var bundle struct {
		MediaType            string          `json:"mediaType"`
		VerificationMaterial json.RawMessage `json:"verificationMaterial"`
		DSSEEnvelope         json.RawMessage `json:"dsseEnvelope"`
	}
	if json.Unmarshal(data, &bundle) != nil {
		return false
	}
	if !strings.HasPrefix(strings.ToLower(bundle.MediaType), "application/vnd.dev.sigstore.bundle.") {
		return false
	}
	if !installVerificationMaterialShaped(bundle.VerificationMaterial) {
		return false
	}
	return installDSSEEnvelopeShaped(bundle.DSSEEnvelope)
}

// installVerificationMaterialShaped requires a real GitHub signing
// certificate. A transparency-log entry alone is not GitHub provenance, and
// this check never validates the certificate's trust or chain locally.
func installVerificationMaterialShaped(data json.RawMessage) bool {
	var material struct {
		Certificate *struct {
			RawBytes string `json:"rawBytes"`
		} `json:"certificate"`
		CertificateChain *struct {
			Certificates []struct {
				RawBytes string `json:"rawBytes"`
			} `json:"certificates"`
		} `json:"x509CertificateChain"`
	}
	if len(data) == 0 || json.Unmarshal(data, &material) != nil {
		return false
	}
	if material.Certificate != nil && installCertificateShaped(material.Certificate.RawBytes) {
		return true
	}
	if material.CertificateChain != nil {
		for _, cert := range material.CertificateChain.Certificates {
			if installCertificateShaped(cert.RawBytes) {
				return true
			}
		}
	}
	return false
}

func installCertificateShaped(raw string) bool {
	der, ok := installBase64(raw)
	if !ok || len(der) == 0 {
		return false
	}
	_, err := x509.ParseCertificate(der)
	return err == nil
}

// installDSSEEnvelopeShaped requires a decodable in-toto SLSA provenance
// statement and a decodable signature. The statement's subject digest is not
// compared with anything here; the verifier remains authoritative.
func installDSSEEnvelopeShaped(data json.RawMessage) bool {
	var envelope struct {
		Payload     string `json:"payload"`
		PayloadType string `json:"payloadType"`
		Signatures  []struct {
			Sig string `json:"sig"`
		} `json:"signatures"`
	}
	if len(data) == 0 || json.Unmarshal(data, &envelope) != nil {
		return false
	}
	if envelope.PayloadType != "application/vnd.in-toto+json" {
		return false
	}
	payload, ok := installBase64(envelope.Payload)
	if !ok || len(payload) == 0 {
		return false
	}
	var statement struct {
		Type          string `json:"_type"`
		PredicateType string `json:"predicateType"`
		Subject       []struct {
			Name   string            `json:"name"`
			Digest map[string]string `json:"digest"`
		} `json:"subject"`
	}
	if json.Unmarshal(payload, &statement) != nil {
		return false
	}
	if !strings.HasPrefix(statement.Type, "https://in-toto.io/Statement/") ||
		!strings.HasPrefix(statement.PredicateType, "https://slsa.dev/provenance/") ||
		len(statement.Subject) == 0 {
		return false
	}
	subject := false
	for _, entry := range statement.Subject {
		if strings.TrimSpace(entry.Name) != "" {
			subject = true
			break
		}
	}
	if !subject {
		return false
	}
	for _, signature := range envelope.Signatures {
		decoded, ok := installBase64(signature.Sig)
		if ok && len(decoded) > 0 {
			return true
		}
	}
	return false
}

func installBase64(value string) ([]byte, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, false
	}
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil {
		return decoded, true
	}
	decoded, err := base64.RawStdEncoding.DecodeString(value)
	return decoded, err == nil
}
func (o InstallOutcome) InstallReceipt(appID, version string) Receipt {
	return Receipt{AppID: appID, Version: version, Digest: o.Digest, Status: o.Status, Evidence: o.Evidence, SubjectSHA256: o.SubjectSHA256, Detail: o.Detail, VerifiedRepository: o.VerifiedRepository, VerifiedRepositoryID: o.VerifiedRepositoryID, VerifiedWorkflow: o.VerifiedWorkflow, VerifiedCommitSHA: o.VerifiedCommitSHA, VerifiedAtUnixMS: o.VerifiedAtUnixMS, TrustedRootCurrent: o.TrustedRootCurrent, CheckedAtUnixMS: time.Now().UnixMilli(), VerifierFingerprint: o.VerifierFingerprint, SignerFingerprint: o.SignerFingerprint}
}
