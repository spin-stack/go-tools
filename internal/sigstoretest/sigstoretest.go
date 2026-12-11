// Package sigstoretest is a Sigstore of a test's own, made with sigstore-go's testing/ca: a Fulcio that
// certifies whatever key it is asked to for the identity a token names, a Rekor v2 log, a timestamp
// authority, each answering in the process, and the trusted root that holds them. A test signs with
// package sign as a workflow does on Sigstore's public instance, and verifies as sigcheck does.
// testing/ca's own VirtualSigstore makes each signature with a key of its own, so it cannot certify
// the one package sign makes; its certificate authorities are what this is built from.
package sigstoretest

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/digitorus/timestamp"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	rekortilespb "github.com/sigstore/rekor-tiles/v2/pkg/generated/protobuf"
	rekornote "github.com/sigstore/rekor-tiles/v2/pkg/note"
	"github.com/sigstore/rekor-tiles/v2/pkg/types/hashedrekord"
	"github.com/sigstore/sigstore-go/pkg/root"
	sigsign "github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore/pkg/signature"
	f_log "github.com/transparency-dev/formats/log"
	"github.com/transparency-dev/merkle/rfc6962"
	"golang.org/x/mod/sumdb/note"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/spin-stack/go-tools/sign"
)

// Issuer is what the certificates say issued the identity: GitHub Actions, as sigcheck asks.
const Issuer = "https://token.actions.githubusercontent.com"

// logURL is the log's address in the root: its host is the origin its checkpoints are signed for.
const logURL = "https://rekor.sigstore.test"

// Sigstore is the test's Sigstore. Its zero value is nothing: New makes one.
type Sigstore struct {
	trust     *root.TrustedRoot
	fulcio    *x509.Certificate
	fulcioKey *ecdsa.PrivateKey
	tsa       *x509.Certificate
	tsaKey    *ecdsa.PrivateKey
	logKey    ed25519.PrivateKey
	logID     []byte

	// Fail is how many of the log's next entries it refuses, as a log that is down does.
	Fail atomic.Int32
}

// New is a Sigstore whose authorities are valid for the next five minutes: what a test takes.
func New() (*Sigstore, error) {
	caRoot, caKey, err := ca.GenerateRootCa()
	if err != nil {
		return nil, err
	}
	fulcio, fulcioKey, err := ca.GenerateFulcioIntermediate(caRoot, caKey)
	if err != nil {
		return nil, err
	}
	tsaIntermediate, tsaIntermediateKey, err := ca.GenerateTSAIntermediate(caRoot, caKey)
	if err != nil {
		return nil, err
	}
	tsaKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tsa, err := ca.GenerateTSALeafCert(now.Add(-time.Minute), tsaKey, tsaIntermediate, tsaIntermediateKey)
	if err != nil {
		return nil, err
	}
	// An Ed25519 log key, as Sigstore's public Rekor v2 log has.
	logPublic, logKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(logPublic)
	if err != nil {
		return nil, err
	}
	logID := sha256.Sum256(der)
	trust, err := root.NewTrustedRoot(root.TrustedRootMediaType01,
		[]root.CertificateAuthority{&root.FulcioCertificateAuthority{
			Root: caRoot, Intermediates: []*x509.Certificate{fulcio}, ValidityPeriodStart: now.Add(-time.Hour), URI: "https://fulcio.sigstore.test",
		}},
		map[string]*root.TransparencyLog{},
		[]root.TimestampingAuthority{&root.SigstoreTimestampingAuthority{
			Root: caRoot, Intermediates: []*x509.Certificate{tsaIntermediate}, Leaf: tsa, ValidityPeriodStart: now.Add(-time.Hour), URI: "https://tsa.sigstore.test",
		}},
		map[string]*root.TransparencyLog{hex.EncodeToString(logID[:]): {
			BaseURL: logURL, ID: logID[:], ValidityPeriodStart: now.Add(-time.Hour),
			HashFunc: crypto.SHA256, PublicKey: logPublic, SignatureHashFunc: crypto.SHA256,
		}},
	)
	if err != nil {
		return nil, err
	}
	return &Sigstore{trust: trust, fulcio: fulcio, fulcioKey: fulcioKey, tsa: tsa, tsaKey: tsaKey, logKey: logKey, logID: logID[:]}, nil
}

// Signer is package sign on this Sigstore, signing as the workflow identity names (its URL at its
// ref): the identity token, which Fulcio here certifies as it is, without a JWT around it.
func (s *Sigstore) Signer(identity string) sign.Sigstore {
	return sign.Sigstore{
		Token:  func(context.Context) (string, error) { return identity, nil },
		Fulcio: fulcio{s},
		Rekor:  sigsign.NewRekor(&sigsign.RekorOptions{Version: 2, ClientV2: rekor{s}}),
		TSA:    sigsign.NewTimestampAuthority(&sigsign.TimestampAuthorityOptions{URL: "https://tsa.sigstore.test", Transport: tsa{s}}),
		Trust:  s.trust,
	}
}

// Trust is the root that holds this Sigstore's authorities, and no other.
func (s *Sigstore) Trust() root.TrustedMaterial { return s.trust }

type fulcio struct{ *Sigstore }

// GetCertificate is Fulcio's answer: a certificate for the key that names the token's identity as
// the workflow it was issued to.
func (f fulcio) GetCertificate(_ context.Context, key sigsign.Keypair, opts *sigsign.CertificateProviderOptions) ([]byte, error) {
	san, err := url.Parse(opts.IDToken)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		URIs:         []*url.URL{san},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(10 * time.Minute),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		// Fulcio's OIDC issuer extension, as testing/ca writes it.
		ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1}, Value: []byte(Issuer)}},
	}
	return x509.CreateCertificate(rand.Reader, template, f.fulcio, key.GetPublicKey(), f.fulcioKey)
}

type rekor struct{ *Sigstore }

// Add is Rekor v2's answer to an entry: the entry as the log writes it, which checks the signature
// first, and its inclusion in a log of one entry, under a checkpoint signed with the log's key.
func (r rekor) Add(ctx context.Context, req any) (*protorekor.TransparencyLogEntry, error) {
	if r.Fail.Load() > 0 {
		r.Fail.Add(-1)
		return nil, errors.New("rekor: 503 Service Unavailable")
	}
	hr, ok := req.(*rekortilespb.HashedRekordRequestV002)
	if !ok {
		return nil, fmt.Errorf("rekor: an entry that is not a hashedrekord: %T", req)
	}
	accepted, err := signature.NewAlgorithmRegistryConfig([]protocommon.PublicKeyDetails{sign.Key})
	if err != nil {
		return nil, err
	}
	entry, err := hashedrekord.ToLogEntry(hr, accepted)
	if err != nil {
		return nil, err
	}
	serialized, err := protojson.Marshal(entry)
	if err != nil {
		return nil, err
	}
	body, err := jsoncanonicalizer.Transform(serialized)
	if err != nil {
		return nil, err
	}
	leaf := rfc6962.DefaultHasher.HashLeaf(body)
	u, err := url.Parse(logURL)
	if err != nil {
		return nil, err
	}
	sv, err := signature.LoadED25519SignerVerifier(r.logKey)
	if err != nil {
		return nil, err
	}
	signer, err := rekornote.NewNoteSigner(ctx, u.Hostname(), sv)
	if err != nil {
		return nil, err
	}
	checkpoint, err := note.Sign(&note.Note{Text: string(f_log.Checkpoint{Origin: u.Hostname(), Size: 1, Hash: leaf}.Marshal())}, signer)
	if err != nil {
		return nil, err
	}
	return &protorekor.TransparencyLogEntry{
		LogId:       &protocommon.LogId{KeyId: r.logID},
		KindVersion: &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.2"},
		InclusionProof: &protorekor.InclusionProof{
			RootHash: leaf, Hashes: [][]byte{},
			Checkpoint: &protorekor.Checkpoint{Envelope: string(checkpoint)},
		},
		CanonicalizedBody: body,
	}, nil
}

type tsa struct{ *Sigstore }

// RoundTrip is the timestamp authority's answer to a timestamp request: the time now, signed.
func (t tsa) RoundTrip(r *http.Request) (*http.Response, error) {
	query, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	req, err := timestamp.ParseRequest(query)
	if err != nil {
		return nil, err
	}
	reply, err := (&timestamp.Timestamp{
		HashAlgorithm: req.HashAlgorithm,
		HashedMessage: req.HashedMessage,
		Nonce:         req.Nonce,
		Time:          time.Now(),
		Policy:        asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 2}, // mutate-exempt: Sigstore's TSA policy, which no verifier reads
	}).CreateResponseWithOpts(t.tsa, t.tsaKey, crypto.SHA384)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/timestamp-reply"}},
		Body:       io.NopCloser(bytes.NewReader(reply)),
		Request:    r,
	}, nil
}
