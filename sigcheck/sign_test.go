package sigcheck

import (
	"crypto/sha512"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spin-stack/go-tools/internal/sigstoretest"
	"github.com/spin-stack/go-tools/sign"
)

// What go-tools' sign makes - a file signed and the same file attested, by the workflow - passes the
// policy over the file's SHA-384, and over nothing else: a P-384 key, one Rekor v2 entry, and the
// timestamp authority's time, the one observed timestamp such a bundle has.
func TestWhatSignMakesPassesThePolicy(t *testing.T) {
	sigstore, err := sigstoretest.New()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("spin_linux_amd64.tar.gz")
	path := filepath.Join(t.TempDir(), "spin_linux_amd64.tar.gz")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	s := sigstore.Signer(ciAtMain)
	signed, err := s.File(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	attested, err := s.AttestFile(t.Context(), path, sign.Provenance, []byte(`{"buildDefinition":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := WorkflowsUnder(sigstore.Trust(), "refs/heads/main", strings.TrimSuffix(ciAtMain, "@refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	p.noSCT = true
	for _, bundle := range []string{signed, attested} {
		raw, err := os.ReadFile(bundle) //nolint:gosec // the test's own temporary file
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Check(raw, sha512.Sum384(body)); err != nil {
			t.Fatalf("%s: %v", filepath.Base(bundle), err)
		}
		if err := p.Check(raw, sha512.Sum384([]byte("other bytes"))); err == nil {
			t.Fatalf("%s: taken over other bytes", filepath.Base(bundle))
		}
	}
}
