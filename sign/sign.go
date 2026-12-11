// Package sign makes the keyless Sigstore signatures spin-stack publishes, and makes them only the
// way sigcheck takes them: an ECDSA P-384 key made for the one signature, certified by Fulcio for the
// GitHub Actions workflow that runs it, the signature logged in Rekor v2 and timestamped by a
// timestamp authority, and the bundle verified under go-tools' pinned trusted root before anyone
// gets it. A file is signed as a message (File), as cosign sign-blob signs one, or attested as the
// subject of an in-toto statement in a DSSE envelope (AttestFile), as cosign attest-blob attests one;
// cosign verify-blob and verify-blob-attestation verify both.
//
// cosign itself makes a P-384 key only for a message (sign-blob --signing-algorithm): its
// attest-blob, attest and sign, and actions/attest-build-provenance, always make a P-256 one. Nor
// would Rekor v1 log a P-384 attestation: it checks a DSSE envelope's signature over SHA-256 whatever
// the key is (rekor's pkg/types/dsse/v0.0.1), so it refuses one made over SHA-384. Rekor v2 logs
// every signature as a hashedrekord over the digest the key signed, which a P-384 attestation is.
package sign

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	sigsign "github.com/sigstore/sigstore-go/pkg/sign"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/spin-stack/go-tools/attestgate"
	"github.com/spin-stack/go-tools/trustroot"
)

// Key is the key every signature is made with.
const Key = protocommon.PublicKeyDetails_PKIX_ECDSA_P384_SHA_384

// Sigstore's public instance, each of them in the root trustroot pins: a signature made with a
// service the root does not have would be one no check made with sigcheck takes.
const (
	FulcioURL = "https://fulcio.sigstore.dev"
	RekorURL  = "https://log2025-1.rekor.sigstore.dev"
	TSAURL    = "https://timestamp.sigstore.dev/api/v1/timestamp"
)

// attempts is how many signatures are made before a failure is the answer, each from nothing: a new
// identity token, key and certificate. Rekor v2 refuses to log a signature it has already logged, so
// an attempt is never the same signature sent again.
const attempts = 3

// Sigstore is where a signature is made and the root it has to verify under before it is answered.
type Sigstore struct {
	// Token is the identity Fulcio certifies the key for: the workflow's, in a GitHub Actions job.
	Token  func(context.Context) (string, error)
	Fulcio sigsign.CertificateProvider
	Rekor  sigsign.Transparency
	TSA    *sigsign.TimestampAuthority
	Trust  root.TrustedMaterial
}

// PublicGood is Sigstore's public instance, under the root trustroot pins, certifying the key for
// the identity token answers.
func PublicGood(token func(context.Context) (string, error)) (Sigstore, error) {
	trust, err := trustroot.Load()
	if err != nil {
		return Sigstore{}, fmt.Errorf("sign: %w", err)
	}
	return Sigstore{
		Token:  token,
		Fulcio: sigsign.NewFulcio(&sigsign.FulcioOptions{BaseURL: FulcioURL}),
		Rekor:  sigsign.NewRekor(&sigsign.RekorOptions{BaseURL: RekorURL, Version: 2}), // mutate-exempt: Sigstore's public instance, which only sign.yml's run reaches
		TSA:    sigsign.NewTimestampAuthority(&sigsign.TimestampAuthorityOptions{URL: TSAURL}),
		Trust:  trust,
	}, nil
}

// GitHub is the identity token of the GitHub Actions job env describes, asked for Sigstore: Fulcio
// writes the job's workflow at its ref into the certificate. A job without id-token: write has no
// way to ask, and is refused before anything is signed.
func GitHub(env func(string) string) (func(context.Context) (string, error), error) {
	ask, bearer := env("ACTIONS_ID_TOKEN_REQUEST_URL"), env("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if ask == "" || bearer == "" {
		return nil, errors.New("sign: no identity token to sign with: not a GitHub Actions job with id-token: write")
	}
	u, err := url.Parse(ask)
	if err != nil {
		return nil, fmt.Errorf("sign: ACTIONS_ID_TOKEN_REQUEST_URL: %w", err)
	}
	q := u.Query()
	q.Set("audience", "sigstore")
	u.RawQuery = q.Encode()
	client := &http.Client{Timeout: 30 * time.Second}
	return func(ctx context.Context) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := client.Do(req) //nolint:gosec // the URL is the runner's own, from its environment
		if err != nil {
			return "", fmt.Errorf("asking GitHub for an identity token: %w", err)
		}
		defer func() { _ = resp.Body.Close() }() // a response read to its end or abandoned
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", fmt.Errorf("asking GitHub for an identity token: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("GitHub answered %s for an identity token: %s", resp.Status, bytes.TrimSpace(body))
		}
		var token struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(body, &token); err != nil || token.Value == "" {
			return "", fmt.Errorf("GitHub answered no identity token: %s", bytes.TrimSpace(body))
		}
		return token.Value, nil
	}, nil
}

// Predicate is an attestation spin-stack makes: its name, which is cosign's --type for it, so that
// cosign verify-blob-attestation --type checks it; the type its statement says; and the kind its
// bundle is named by beside the file, <file>.<kind>.sigstore.json, which attestgate.Files asks for.
type Predicate struct{ name, uri, kind string }

// The attestations spin-stack makes, and the only ones AttestFile takes.
var (
	Provenance = Predicate{name: "slsaprovenance1", uri: "https://slsa.dev/provenance/v1", kind: "provenance"}
	SBOM       = Predicate{name: "cyclonedx", uri: "https://cyclonedx.org/bom", kind: "cdx"}
)

// PredicateNamed is the attestation called name.
func PredicateNamed(name string) (Predicate, error) {
	for _, p := range []Predicate{Provenance, SBOM} {
		if p.name == name {
			return p, nil
		}
	}
	return Predicate{}, fmt.Errorf("sign: no attestation is called %q: %s or %s", name, Provenance.name, SBOM.name)
}

// File signs the file at path into path.sigstore.json beside it, and answers that name.
func (s Sigstore) File(ctx context.Context, path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the file asked to be signed
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	b, err := s.Blob(ctx, data)
	if err != nil {
		return "", fmt.Errorf("sign: %s: %w", path, err)
	}
	return write(path+attestgate.BundleSuffix, b)
}

// AttestFile attests predicate, an attestation of p's, over the file at path into
// path.<kind>.sigstore.json beside it, and answers that name. The file is read once, for its
// SHA-384, and never held whole.
func (s Sigstore) AttestFile(ctx context.Context, path string, p Predicate, predicate []byte) (string, error) {
	f, err := os.Open(path) //nolint:gosec // the file asked to be attested
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	h := sha512.New384()
	_, err = io.Copy(h, f)
	_ = f.Close() // read only
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	b, err := s.Attest(ctx, filepath.Base(path), [sha512.Size384]byte(h.Sum(nil)), p, predicate)
	if err != nil {
		return "", fmt.Errorf("sign: %s: %w", path, err)
	}
	return write(path+"."+p.kind+attestgate.BundleSuffix, b)
}

func write(path string, bundle []byte) (string, error) {
	if err := os.WriteFile(path, bundle, 0o644); err != nil { //nolint:gosec // a bundle, published beside its file
		return "", fmt.Errorf("sign: %w", err)
	}
	return path, nil
}

// Blob is the bundle of a signature over data. Its key signs data's SHA-384, which the bundle
// carries as its message digest: the sum sigcheck is given.
func (s Sigstore) Blob(ctx context.Context, data []byte) ([]byte, error) {
	return s.sign(ctx, &sigsign.PlainData{Data: data})
}

// Attest is the bundle of an in-toto statement of p's predicate about the file named name whose
// SHA-384 is sum - the one digest its subject has, the sum sigcheck is given - signed in a DSSE
// envelope.
func (s Sigstore) Attest(ctx context.Context, name string, sum [sha512.Size384]byte, p Predicate, predicate []byte) ([]byte, error) {
	if p.uri == "" {
		return nil, errors.New("no attestation named")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(predicate, &object); err != nil || object == nil {
		return nil, fmt.Errorf("the %s predicate is not a JSON object", p.name)
	}
	var statement bytes.Buffer
	enc := json.NewEncoder(&statement)
	enc.SetEscapeHTML(false)
	err := enc.Encode(inToto{
		Type:          "https://in-toto.io/Statement/v1",
		Subject:       []subject{{Name: name, Digest: map[string]string{"sha384": hex.EncodeToString(sum[:])}}},
		PredicateType: p.uri,
		Predicate:     predicate,
	})
	if err != nil {
		return nil, err
	}
	return s.sign(ctx, &sigsign.DSSEData{Data: bytes.TrimSuffix(statement.Bytes(), []byte("\n")), PayloadType: "application/vnd.in-toto+json"})
}

type inToto struct {
	Type          string          `json:"_type"`
	Subject       []subject       `json:"subject"`
	PredicateType string          `json:"predicateType"`
	Predicate     json.RawMessage `json:"predicate"`
}

type subject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

// sign is content's bundle, from the first of attempts that is made and verifies.
func (s Sigstore) sign(ctx context.Context, content sigsign.Content) ([]byte, error) {
	var failed []error
	for range attempts {
		b, err := s.once(ctx, content)
		if err == nil {
			return b, nil
		}
		failed = append(failed, err)
	}
	return nil, fmt.Errorf("%d attempts: %w", attempts, errors.Join(failed...))
}

func (s Sigstore) once(ctx context.Context, content sigsign.Content) ([]byte, error) {
	// Sigstore's library verifies the bundle only when it is given a root, and says nothing when not.
	if s.Trust == nil {
		return nil, errors.New("no trust root to verify the signature under")
	}
	token, err := s.Token(ctx)
	if err != nil {
		return nil, err
	}
	key, err := sigsign.NewEphemeralKeypair(&sigsign.EphemeralKeypairOptions{Algorithm: Key})
	if err != nil {
		return nil, err
	}
	b, err := sigsign.Bundle(content, key, sigsign.BundleOptions{
		Context:                    ctx,
		CertificateProvider:        s.Fulcio,
		CertificateProviderOptions: &sigsign.CertificateProviderOptions{IDToken: token},
		TimestampAuthorities:       []*sigsign.TimestampAuthority{s.TSA},
		TransparencyLogs:           []sigsign.Transparency{s.Rekor},
		TrustedRoot:                s.Trust,
	})
	if err != nil {
		return nil, err
	}
	return protojson.Marshal(b)
}
