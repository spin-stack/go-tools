package sigcheck

import (
	"crypto/ed25519"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	v1 "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const (
	ciAtMain      = "https://github.com/spin-stack/ami/.github/workflows/ci.yml@refs/heads/main"
	releaseAtMain = "https://github.com/spin-stack/ami/.github/workflows/release.yml@refs/heads/main"
)

func identity(t *testing.T, san string) verify.CertificateIdentity {
	t.Helper()
	id, err := verify.NewShortCertificateIdentity(Issuer, "", san, "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A policy takes a signature by one of its identities over these bytes, and nothing else: another
// workflow, another ref, other bytes, or no identity to hold it to at all.
func TestAPolicyTakesOnlyItsIdentitiesOverTheseBytes(t *testing.T) {
	sigstore, err := ca.NewVirtualSigstoreWithSigningAlg(v1.PublicKeyDetails_PKIX_ECDSA_P384_SHA_384)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("statement")
	sum := sha512.Sum384(body)
	for _, tc := range []struct {
		name     string
		signedAs string
		policy   []string
		over     []byte
		// withSCT is the policy as it runs, which asks for a timestamp the test's certificate
		// authority does not give: that it refuses one is the check that it asks.
		withSCT bool
		takes   bool
	}{
		{name: "its identity", signedAs: ciAtMain, policy: []string{ciAtMain}, over: body, takes: true},
		{name: "no certificate timestamp", signedAs: ciAtMain, policy: []string{ciAtMain}, over: body, withSCT: true},
		{name: "one of its identities", signedAs: releaseAtMain, policy: []string{ciAtMain, releaseAtMain}, over: body, takes: true},
		{name: "a branch", signedAs: "https://github.com/spin-stack/ami/.github/workflows/ci.yml@refs/pull/9/merge",
			policy: []string{ciAtMain, releaseAtMain}, over: body},
		{name: "another repository", signedAs: "https://github.com/spin-stack/spin/.github/workflows/ci.yml@refs/heads/main",
			policy: []string{ciAtMain}, over: body},
		{name: "other bytes", signedAs: ciAtMain, policy: []string{ciAtMain}, over: []byte("statemenu")},
		{name: "no identity", signedAs: ciAtMain, over: body},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entity, err := sigstore.Sign(tc.signedAs, Issuer, tc.over)
			if err != nil {
				t.Fatal(err)
			}
			var workflows []string
			for _, san := range tc.policy {
				workflows = append(workflows, strings.TrimSuffix(san, "@refs/heads/main"))
			}
			p, err := WorkflowsUnder(sigstore, "refs/heads/main", workflows...)
			if err != nil {
				t.Fatal(err)
			}
			p.noSCT = !tc.withSCT
			err = p.check(entity, sum[:])
			if tc.takes && err != nil {
				t.Fatal(err)
			}
			if !tc.takes && err == nil {
				t.Fatal("taken")
			}
		})
	}
}

// A workflow signs with an ECDSA P-384 key, and a policy takes no other: not cosign's default
// P-256, not Ed25519. Each key signs an attestation: Sigstore's library refuses an Ed25519
// signature over a digest by itself, but takes an attestation by any of these keys, which is the
// shape GHSA-2j42-fv92-333f forged.
func TestOnlyAnECDSAP384CertificatesSignatureIsTaken(t *testing.T) {
	sum := sha512.Sum384([]byte("artifact"))
	statement := []byte(`{"_type":"https://in-toto.io/Statement/v1","subject":[{"name":"artifact","digest":{"sha384":"` +
		hex.EncodeToString(sum[:]) + `"}}],"predicateType":"https://spin-stack.github.io/test","predicate":{}}`)
	for _, tc := range []struct {
		name  string
		key   v1.PublicKeyDetails
		takes bool
	}{
		{name: "ECDSA P-256", key: v1.PublicKeyDetails_PKIX_ECDSA_P256_SHA_256},
		{name: "ECDSA P-384", key: v1.PublicKeyDetails_PKIX_ECDSA_P384_SHA_384, takes: true},
		{name: "Ed25519", key: v1.PublicKeyDetails_PKIX_ED25519},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sigstore, err := ca.NewVirtualSigstoreWithSigningAlg(tc.key)
			if err != nil {
				t.Fatal(err)
			}
			p, err := WorkflowsUnder(sigstore, "refs/heads/main", strings.TrimSuffix(ciAtMain, "@refs/heads/main"))
			if err != nil {
				t.Fatal(err)
			}
			p.noSCT = true
			err = p.check(attest(t, sigstore, tc.key, statement), sum[:])
			if tc.takes && err != nil {
				t.Fatal(err)
			}
			if !tc.takes && err == nil {
				t.Fatal("taken")
			}
		})
	}
}

// attest is sigstore's attestation of statement by ciAtMain. ca's own takes an ECDSA key alone, so
// an Ed25519 key's is made here as ca makes it.
func attest(t *testing.T, sigstore *ca.VirtualSigstore, key v1.PublicKeyDetails, statement []byte) verify.SignedEntity {
	t.Helper()
	if key != v1.PublicKeyDetails_PKIX_ED25519 {
		e, err := sigstore.AttestHashedRekordV2(ciAtMain, Issuer, statement)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	leaf, private, err := sigstore.GenerateLeafCert(ciAtMain, Issuer)
	if err != nil {
		t.Fatal(err)
	}
	k, ok := private.(ed25519.PrivateKey)
	if !ok {
		t.Fatalf("key = %T", private)
	}
	const inToto = "application/vnd.in-toto+json"
	sig := ed25519.Sign(k, dsse.PAE(inToto, statement))
	envelope := &dsse.Envelope{
		PayloadType: inToto,
		Payload:     base64.StdEncoding.EncodeToString(statement),
		Signatures:  []dsse.Signature{{Sig: base64.StdEncoding.EncodeToString(sig)}},
	}
	timestamp, err := sigstore.TimestampResponse(sig)
	if err != nil {
		t.Fatal(err)
	}
	// Five minutes on, inside the leaf's validity, as ca's Attest logs it.
	entry, err := sigstore.GenerateTlogEntry(leaf, envelope, sig, time.Now().Add(5*time.Minute).Unix(), false)
	if err != nil {
		t.Fatal(err)
	}
	return attestation{leaf: leaf, envelope: envelope, timestamp: timestamp, entry: entry}
}

type attestation struct {
	leaf      *x509.Certificate
	envelope  *dsse.Envelope
	timestamp []byte
	entry     *tlog.Entry
}

func (a attestation) VerificationContent() (verify.VerificationContent, error) {
	return bundle.NewCertificate(a.leaf), nil
}

func (a attestation) SignatureContent() (verify.SignatureContent, error) {
	return &bundle.Envelope{Envelope: a.envelope}, nil
}

func (a attestation) Timestamps() ([][]byte, error)       { return [][]byte{a.timestamp}, nil }
func (a attestation) TlogEntries() ([]*tlog.Entry, error) { return []*tlog.Entry{a.entry}, nil }
func (a attestation) HasInclusionPromise() bool           { return true }
func (a attestation) HasInclusionProof() bool             { return false }
func (a attestation) Version() (string, error)            { return "v0.3", nil }

// A bundle signed with a key has no certificate to read a key from: it is refused, not a panic.
func TestABundleSignedWithAKeyIsRefused(t *testing.T) {
	signed, err := os.ReadFile("testdata/spin-boot-v20260928.07.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}
	var b map[string]any
	if err := json.Unmarshal(signed, &b); err != nil {
		t.Fatal(err)
	}
	material, ok := b["verificationMaterial"].(map[string]any)
	if !ok {
		t.Fatalf("bundle = %v", b)
	}
	delete(material, "certificate")
	material["publicKey"] = map[string]string{"hint": "a key"}
	keyed, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	err = Policy{Identities: []verify.CertificateIdentity{identity(t, ciAtMain)}}.Check(keyed, [sha512.Size384]byte{})
	if err == nil || !strings.Contains(err.Error(), "no certificate") {
		t.Fatalf("err = %v", err)
	}
}

// What is not a bundle is refused before anything is verified.
func TestASignatureThatIsNotABundleIsRefused(t *testing.T) {
	err := Policy{Identities: []verify.CertificateIdentity{identity(t, ciAtMain)}}.Check([]byte("{}"), [sha512.Size384]byte{})
	if err == nil || !strings.Contains(err.Error(), "not a bundle") {
		t.Fatalf("err = %v", err)
	}
}

// A policy with no trust root refuses a signature that passes everything else, not a panic.
func TestAPolicyWithNoTrustRootRefuses(t *testing.T) {
	bundle, sum := stowage(t)
	p, err := WorkflowsUnder(nil, stowageRef, stowageRelease)
	if err != nil {
		t.Fatal(err)
	}
	err = p.Check(bundle, sum)
	if err == nil || !strings.Contains(err.Error(), "no trust root") {
		t.Fatalf("err = %v", err)
	}
}

// The policy as it runs reads go-tools' pinned root and names each workflow at the ref.
func TestWorkflowsIsUnderThePinnedRoot(t *testing.T) {
	p, err := Workflows("refs/heads/main", "https://github.com/spin-stack/ami/.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	if p.Trust == nil || len(p.Identities) != 1 || p.noSCT {
		t.Fatalf("policy = %+v", p)
	}
}

const (
	stowageRelease = "https://github.com/norvexlabs/stowage/.github/workflows/release.yml"
	stowageRef     = "refs/tags/v0.64.0"
)

// stowage is a real P-384 signature: the release workflow of a public repository at v0.64.0 ran
// cosign sign-blob --signing-algorithm=ecdsa-sha2-384-nistp384 over its SHA256SUMS on
// 2026-12-11, and Sigstore's public Fulcio certified the P-384 key (sigstore-intermediate) and its
// Rekor logged it. No spin-stack workflow had signed so yet.
func stowage(t *testing.T) ([]byte, [sha512.Size384]byte) {
	t.Helper()
	bundle, err := os.ReadFile("testdata/stowage-v0.64.0-SHA256SUMS.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}
	sums, err := os.ReadFile("testdata/stowage-v0.64.0-SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	return bundle, sha512.Sum384(sums)
}

// A real P-384 signature passes the policy as it runs, under go-tools' pinned root - one signed
// certificate timestamp, one log entry and one observed timestamp, which is what a bundle cosign
// made carries and no more - and nothing but that workflow at that tag, over those bytes, passes it.
func TestARealP384SignaturePassesThePolicyAsItRuns(t *testing.T) {
	bundle, sum := stowage(t)
	for _, tc := range []struct {
		name, workflow, ref string
		sum                 [sha512.Size384]byte
		passes              bool
	}{
		{name: "the release workflow at its tag", workflow: stowageRelease, ref: stowageRef, sum: sum, passes: true},
		{name: "another tag", workflow: stowageRelease, ref: "refs/tags/v0.63.0", sum: sum},
		{name: "main", workflow: stowageRelease, ref: "refs/heads/main", sum: sum},
		{name: "another workflow", workflow: "https://github.com/norvexlabs/stowage/.github/workflows/ci.yml", ref: stowageRef, sum: sum},
		{name: "other bytes", workflow: stowageRelease, ref: stowageRef},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Workflows(tc.ref, tc.workflow)
			if err != nil {
				t.Fatal(err)
			}
			err = p.Check(bundle, tc.sum)
			if tc.passes && err != nil {
				t.Fatal(err)
			}
			if !tc.passes && err == nil {
				t.Fatal("passed")
			}
		})
	}
}

// A real P-256 signature, cosign's default - spin's release workflow over spin-boot of
// v20260928.07, under Sigstore's trust root as TUF served it then, which the policy took before
// P-384 - is refused for its key, before anything else about it is asked.
func TestARealP256SignatureIsRefused(t *testing.T) {
	trust, err := root.NewTrustedRootFromPath("testdata/trusted_root.json")
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := os.ReadFile("testdata/spin-boot-v20260928.07.sigstore.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := WorkflowsUnder(trust, "refs/tags/v20260928.07", "https://github.com/spin-stack/spin/.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	err = p.Check(bundle, [sha512.Size384]byte{})
	if err == nil || !strings.Contains(err.Error(), "not ECDSA P-384") {
		t.Fatalf("err = %v", err)
	}
}
