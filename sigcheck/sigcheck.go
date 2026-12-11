// Package sigcheck holds a Sigstore bundle to the GitHub Actions workflows that may have signed it:
// a keyless signature with an ECDSA P-384 certificate over exactly the bytes asked about, by one of
// the workflow files named, at exactly the ref named. A pattern would let another branch or another
// workflow pass for the one asked, so there is none.
package sigcheck

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha512"
	"errors"
	"fmt"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/spin-stack/go-tools/trustroot"
)

// Issuer is who issues a GitHub Actions workflow the certificate it signs with.
const Issuer = "https://token.actions.githubusercontent.com"

// Checker says whether a bundle signs the bytes whose SHA-384 is sum: the digest a P-384 signature
// is made over, and the one digest the subject of an attestation package sign makes has. Policy is
// the one that runs.
type Checker interface {
	Check(bundle []byte, sum [sha512.Size384]byte) error
}

// Identity is the certificate a workflow's keyless signature carries: that workflow file, at
// exactly ref.
func Identity(workflow, ref string) (verify.CertificateIdentity, error) {
	return verify.NewShortCertificateIdentity(Issuer, "", workflow+"@"+ref, "")
}

// Workflows is what a file one of workflows signed at ref is held to, under Sigstore's trust root
// as go-tools pins it (trustroot): read from nothing over the network.
func Workflows(ref string, workflows ...string) (Policy, error) {
	trust, err := trustroot.Load()
	if err != nil {
		return Policy{}, fmt.Errorf("sigcheck: %w", err)
	}
	return WorkflowsUnder(trust, ref, workflows...)
}

// WorkflowsUnder is Workflows under trust: a test's Sigstore, or a root the caller holds itself.
func WorkflowsUnder(trust root.TrustedMaterial, ref string, workflows ...string) (Policy, error) {
	p := Policy{Trust: trust}
	for _, w := range workflows {
		id, err := Identity(w, ref)
		if err != nil {
			return Policy{}, fmt.Errorf("sigcheck: %w", err)
		}
		p.Identities = append(p.Identities, id)
	}
	return p, nil
}

// Policy is a keyless signature by one of Identities with an ECDSA P-384 certificate, with one
// signed certificate timestamp, one transparency log entry and one observed timestamp, under Trust.
type Policy struct {
	Trust      root.TrustedMaterial
	Identities []verify.CertificateIdentity

	// noSCT is for a test's Sigstore, whose certificates carry no signed certificate timestamp.
	// Its zero value is the policy, and nothing outside this package can unset it.
	noSCT bool
}

// Check is the bundle read and held to the policy.
func (p Policy) Check(signed []byte, sum [sha512.Size384]byte) error {
	b := &bundle.Bundle{}
	if err := b.UnmarshalJSON(signed); err != nil {
		return fmt.Errorf("its signature is not a bundle: %w", err)
	}
	return p.check(b, sum[:])
}

func (p Policy) check(e verify.SignedEntity, sum []byte) error {
	if len(p.Identities) == 0 {
		return fmt.Errorf("no identity to check its signature against")
	}
	if err := P384(e); err != nil {
		return err
	}
	opt := []verify.VerifierOption{
		verify.WithTransparencyLog(1),
		// A Rekor v2 bundle has one, its timestamp authority's; a Rekor v1 bundle its log entry's too.
		verify.WithObserverTimestamps(1),
	}
	if !p.noSCT {
		opt = append(opt, verify.WithSignedCertificateTimestamps(1))
	}
	if p.Trust == nil {
		return errors.New("no trust root to check its signature under")
	}
	verifier, err := verify.NewVerifier(p.Trust, opt...)
	if err != nil {
		return err
	}
	opts := make([]verify.PolicyOption, 0, len(p.Identities))
	for _, id := range p.Identities {
		opts = append(opts, verify.WithCertificateIdentity(id))
	}
	if _, err := verifier.Verify(e, verify.NewPolicy(verify.WithArtifactDigest("sha384", sum), opts...)); err != nil {
		return fmt.Errorf("it is not what the workflow signed: %w", err)
	}
	return nil
}

// P384 refuses a signature whose certificate's key is not ECDSA P-384, before Sigstore's library
// verifies it. A workflow signs with package sign (or cosign sign-blob
// --signing-algorithm=ecdsa-sha2-384-nistp384, for a file alone), and spin-stack signs with no other
// key: a key the library verifies wrongly, as it did Ed25519's
// small-order points (GHSA-2j42-fv92-333f), is never verified at all. Policy calls it; a caller
// that verifies with Sigstore's library itself calls it first.
func P384(e verify.SignedEntity) error {
	content, err := e.VerificationContent()
	if err != nil {
		return fmt.Errorf("its signature has no certificate: %w", err)
	}
	cert := content.Certificate()
	if cert == nil {
		return errors.New("its signature has no certificate: it is signed with a key")
	}
	if k, ok := cert.PublicKey.(*ecdsa.PublicKey); ok && k.Curve == elliptic.P384() {
		return nil
	}
	return fmt.Errorf("its certificate's key is not ECDSA P-384: %s", cert.PublicKeyAlgorithm)
}
