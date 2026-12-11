package sign_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/spin-stack/go-tools/internal/sigstoretest"
	"github.com/spin-stack/go-tools/sign"
	"github.com/spin-stack/go-tools/trustroot"
)

const release = "https://github.com/spin-stack/ami/.github/workflows/release.yml@refs/heads/main"

func sigstore(t *testing.T) *sigstoretest.Sigstore {
	t.Helper()
	s, err := sigstoretest.New()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func file(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// verified is the bundle at path verified as a check of release over the bytes whose SHA-384 is
// sum - one log entry, one timestamp, the workflow at its ref - with the key it was signed with.
func verified(t *testing.T, trust root.TrustedMaterial, path string, sum [sha512.Size384]byte) (*bundle.Bundle, *ecdsa.PublicKey) {
	t.Helper()
	b, err := bundle.LoadJSONFromPath(path)
	if err != nil {
		t.Fatal(err)
	}
	v, err := verify.NewVerifier(trust, verify.WithTransparencyLog(1), verify.WithSignedTimestamps(1))
	if err != nil {
		t.Fatal(err)
	}
	id, err := verify.NewShortCertificateIdentity(sigstoretest.Issuer, "", release, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha384", sum[:]), verify.WithCertificateIdentity(id))); err != nil {
		t.Fatal(err)
	}
	content, err := b.VerificationContent()
	if err != nil {
		t.Fatal(err)
	}
	key, ok := content.Certificate().PublicKey.(*ecdsa.PublicKey)
	if !ok {
		t.Fatalf("key = %T", content.Certificate().PublicKey)
	}
	return b, key
}

// A file is signed into <file>.sigstore.json beside it: a bundle that verifies as the workflow over
// the file's SHA-384, logged in Rekor v2, with an ECDSA P-384 key and the digest it signed in it.
func TestAFileIsSignedBesideItWithAP384Key(t *testing.T) {
	s := sigstore(t)
	path := file(t, "spin_linux_amd64.tar.gz", "the release")
	out, err := s.Signer(release).File(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if out != path+".sigstore.json" {
		t.Fatalf("written to %s", out)
	}
	b, key := verified(t, s.Trust(), out, sha512.Sum384([]byte("the release")))
	if key.Curve != elliptic.P384() {
		t.Fatalf("key = %s", key.Curve.Params().Name)
	}
	if got := b.GetMessageSignature().GetMessageDigest().GetAlgorithm().String(); got != "SHA2_384" {
		t.Fatalf("digest = %s", got)
	}
	if kv := b.GetVerificationMaterial().GetTlogEntries()[0].GetKindVersion(); kv.GetKind() != "hashedrekord" || kv.GetVersion() != "0.0.2" {
		t.Fatalf("log entry = %v", kv)
	}
}

// statement is the in-toto statement a bundle's envelope signed.
type statement struct {
	Type    string `json:"_type"`
	Subject []struct {
		Name   string            `json:"name"`
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
	PredicateType string          `json:"predicateType"`
	Predicate     json.RawMessage `json:"predicate"`
}

// An attestation is an in-toto statement whose one subject is the file by its name and its SHA-384
// alone, with the predicate's type and the predicate as given, signed in a DSSE envelope with an
// ECDSA P-384 key into <file>.<kind>.sigstore.json: provenance and cdx, the names attestgate asks for.
func TestAFileIsAttestedBesideItWithAP384Key(t *testing.T) {
	predicate := `{"buildDefinition": {"buildType": "<go-tools>"}}`
	for _, tc := range []struct {
		name, kind, uri string
	}{
		{name: "slsaprovenance1", kind: "provenance", uri: "https://slsa.dev/provenance/v1"},
		{name: "cyclonedx", kind: "cdx", uri: "https://cyclonedx.org/bom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sigstore(t)
			p, err := sign.PredicateNamed(tc.name)
			if err != nil {
				t.Fatal(err)
			}
			path := file(t, "disk.raw", "the disk")
			out, err := s.Signer(release).AttestFile(t.Context(), path, p, []byte(predicate))
			if err != nil {
				t.Fatal(err)
			}
			if out != path+"."+tc.kind+".sigstore.json" {
				t.Fatalf("written to %s", out)
			}
			sum := sha512.Sum384([]byte("the disk"))
			b, key := verified(t, s.Trust(), out, sum)
			if key.Curve != elliptic.P384() {
				t.Fatalf("key = %s", key.Curve.Params().Name)
			}
			envelope := b.GetDsseEnvelope()
			if envelope.GetPayloadType() != "application/vnd.in-toto+json" {
				t.Fatalf("payload type = %s", envelope.GetPayloadType())
			}
			var st statement
			if err := json.Unmarshal(envelope.GetPayload(), &st); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"sha384": hex.EncodeToString(sum[:])}
			if st.Type != "https://in-toto.io/Statement/v1" || len(st.Subject) != 1 || st.Subject[0].Name != "disk.raw" ||
				len(st.Subject[0].Digest) != 1 || st.Subject[0].Digest["sha384"] != want["sha384"] {
				t.Fatalf("statement = %s", envelope.GetPayload())
			}
			if st.PredicateType != tc.uri || string(st.Predicate) != `{"buildDefinition":{"buildType":"<go-tools>"}}` {
				t.Fatalf("predicate = %s %s", st.PredicateType, st.Predicate)
			}
		})
	}
}

// A signature over other bytes, or by another workflow, is not what was signed: the bundles are
// held to both.
func TestABundleIsOfTheseBytesByThisWorkflow(t *testing.T) {
	s := sigstore(t)
	path := file(t, "f", "these bytes")
	out, err := s.Signer(release).File(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := bundle.LoadJSONFromPath(out)
	if err != nil {
		t.Fatal(err)
	}
	v, err := verify.NewVerifier(s.Trust(), verify.WithTransparencyLog(1), verify.WithSignedTimestamps(1))
	if err != nil {
		t.Fatal(err)
	}
	other := sha512.Sum384([]byte("other bytes"))
	if _, err := v.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha384", other[:]), verify.WithoutIdentitiesUnsafe())); err == nil {
		t.Fatal("other bytes verified")
	}
	ci, err := verify.NewShortCertificateIdentity(sigstoretest.Issuer, "", strings.Replace(release, "release.yml", "ci.yml", 1), "")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384([]byte("these bytes"))
	if _, err := v.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha384", sum[:]), verify.WithCertificateIdentity(ci))); err == nil {
		t.Fatal("another workflow verified")
	}
}

// A predicate that is not a JSON object, or no attestation at all, is refused, and nothing is
// written.
func TestWhatIsNotAnAttestationIsRefused(t *testing.T) {
	s := sigstore(t)
	path := file(t, "f", "bytes")
	for _, tc := range []struct {
		name      string
		p         sign.Predicate
		predicate string
	}{
		{name: "an array", p: sign.Provenance, predicate: `[]`},
		{name: "null", p: sign.Provenance, predicate: `null`},
		{name: "not JSON", p: sign.SBOM, predicate: `bom`},
		{name: "no attestation", predicate: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Signer(release).AttestFile(t.Context(), path, tc.p, []byte(tc.predicate)); err == nil {
				t.Fatal("attested")
			}
			if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
				t.Fatalf("written: %v %v", entries, err)
			}
		})
	}
}

// An attestation is named as cosign's --type names it, and there are two.
func TestAnAttestationIsNamedAsCosignNamesIt(t *testing.T) {
	for name, want := range map[string]sign.Predicate{"slsaprovenance1": sign.Provenance, "cyclonedx": sign.SBOM} {
		if p, err := sign.PredicateNamed(name); err != nil || p != want {
			t.Errorf("%s = %v, %v", name, p, err)
		}
	}
	for _, name := range []string{"slsaprovenance", "custom", ""} {
		if _, err := sign.PredicateNamed(name); err == nil {
			t.Errorf("%q named an attestation", name)
		}
	}
}

// A log that is down for an attempt or two is signed past, each attempt a new signature; three
// failures are the answer.
func TestASignatureIsMadeAgainUpToThreeTimes(t *testing.T) {
	for _, tc := range []struct {
		failures int32
		signs    bool
	}{{failures: 2, signs: true}, {failures: 3}} {
		s := sigstore(t)
		s.Fail.Store(tc.failures)
		_, err := s.Signer(release).File(t.Context(), file(t, "f", "bytes"))
		if tc.signs && err != nil {
			t.Fatalf("%d failures: %v", tc.failures, err)
		}
		if !tc.signs && (err == nil || !strings.Contains(err.Error(), "3 attempts") || !strings.Contains(err.Error(), "503")) {
			t.Fatalf("%d failures: %v", tc.failures, err)
		}
	}
}

// A signature nothing verified is never handed back: no root is a refusal, and so is no token.
func TestNoRootOrNoTokenIsARefusal(t *testing.T) {
	s := sigstore(t)
	noRoot := s.Signer(release)
	noRoot.Trust = nil
	if _, err := noRoot.Blob(t.Context(), []byte("bytes")); err == nil || !strings.Contains(err.Error(), "no trust root") {
		t.Fatalf("err = %v", err)
	}
	noToken := s.Signer(release)
	noToken.Token = func(context.Context) (string, error) { return "", errors.New("no id-token: write") }
	if _, err := noToken.Blob(t.Context(), []byte("bytes")); err == nil || !strings.Contains(err.Error(), "no id-token: write") {
		t.Fatalf("err = %v", err)
	}
}

// A file that is not there is not signed.
func TestAFileThatIsNotThereIsNotSigned(t *testing.T) {
	s := sigstore(t).Signer(release)
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := s.File(t.Context(), missing); err == nil {
		t.Fatal("signed")
	}
	if _, err := s.AttestFile(t.Context(), missing, sign.Provenance, []byte(`{}`)); err == nil {
		t.Fatal("attested")
	}
}

// The token is the job's, asked of the runner with its bearer token, for Sigstore's audience,
// keeping what the runner's URL already asks.
func TestTheTokenIsTheJobsForSigstore(t *testing.T) {
	runner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer the-runner's":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case r.URL.Query().Get("audience") != "sigstore" || r.URL.Query().Get("api-version") != "2.0":
			http.Error(w, "audience "+r.URL.RawQuery, http.StatusBadRequest)
		default:
			_, _ = w.Write([]byte(`{"count": 1, "value": "the job's"}`))
		}
	}))
	defer runner.Close()
	env := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": runner.URL + "/token?api-version=2.0", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "the-runner's"}
	token, err := sign.GitHub(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if got, err := token(t.Context()); err != nil || got != "the job's" {
		t.Fatalf("token = %q, %v", got, err)
	}
	env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"] = "another"
	token, err = sign.GitHub(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if got, err := token(t.Context()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("with another bearer token = %q, %v", got, err)
	}
}

// A runner that answers no token is a failure, not an empty identity.
func TestARunnerThatAnswersNoTokenFails(t *testing.T) {
	for _, body := range []string{`{"value": ""}`, `not JSON`} {
		runner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		env := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": runner.URL + "?api-version=2.0", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "t"}
		token, err := sign.GitHub(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if got, err := token(t.Context()); err == nil {
			t.Errorf("%s: token = %q", body, got)
		}
		runner.Close()
		if got, err := token(t.Context()); err == nil {
			t.Errorf("a runner gone: token = %q", got)
		}
	}
}

// A job without id-token: write - neither variable, or one of them - is refused before anything.
func TestAJobWithoutIDTokenWriteIsRefused(t *testing.T) {
	for _, env := range []map[string]string{
		{},
		{"ACTIONS_ID_TOKEN_REQUEST_URL": "https://runner.test/token"}, //nolint:gosec // a variable's name, and no credential
		{"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "t"},
		{"ACTIONS_ID_TOKEN_REQUEST_URL": "://", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "t"},
	} {
		if _, err := sign.GitHub(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%v: no refusal", env)
		}
	}
}

// Every service of Sigstore's public instance it signs with is in the root go-tools pins, so a
// renewal of the root that drops one fails here rather than in a release.
func TestThePublicInstanceIsInThePinnedRoot(t *testing.T) {
	s, err := sign.PublicGood(nil)
	if err != nil || s.Trust == nil || s.Fulcio == nil || s.Rekor == nil || s.TSA == nil {
		t.Fatalf("PublicGood = %+v, %v", s, err)
	}
	trust, err := trustroot.Load()
	if err != nil {
		t.Fatal(err)
	}
	var cas, logs, tsas []string
	for _, a := range trust.FulcioCertificateAuthorities() {
		if f, ok := a.(*root.FulcioCertificateAuthority); ok {
			cas = append(cas, f.URI)
		}
	}
	for _, l := range trust.RekorLogs() {
		// Rekor v2's log signs its checkpoints with Ed25519; v1's with ECDSA.
		if _, ok := l.PublicKey.(ed25519.PublicKey); ok {
			logs = append(logs, l.BaseURL)
		}
	}
	for _, a := range trust.TimestampingAuthorities() {
		if s, ok := a.(*root.SigstoreTimestampingAuthority); ok {
			tsas = append(tsas, s.URI)
		}
	}
	for _, tc := range []struct {
		url  string
		root []string
	}{{sign.FulcioURL, cas}, {sign.RekorURL, logs}, {sign.TSAURL, tsas}} {
		if !slices.Contains(tc.root, tc.url) {
			t.Errorf("%s is not in the pinned root's %v", tc.url, tc.root)
		}
	}
}
