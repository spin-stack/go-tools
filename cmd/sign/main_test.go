package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spin-stack/go-tools/internal/sigstoretest"
	"github.com/spin-stack/go-tools/sign"
)

const release = "https://github.com/spin-stack/spin/.github/workflows/release.yml@refs/heads/main"

// dist is a release's files, and a Sigstore to sign them on.
func dist(t *testing.T) (string, *sigstoretest.Sigstore, func() (sign.Sigstore, error)) {
	t.Helper()
	dir := t.TempDir()
	for _, f := range []string{"a.tar.gz", "b.tar.gz", "provenance.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(`{"of":"`+f+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := sigstoretest.New()
	if err != nil {
		t.Fatal(err)
	}
	return dir, s, func() (sign.Sigstore, error) { return s.Signer(release), nil }
}

// Each file is signed, or attested, into the bundle beside it the release publishes, whose name is a
// line of the answer.
func TestEachFileGetsItsBundleBesideIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		suffix string
	}{
		{name: "blob", args: []string{"blob"}, suffix: ".sigstore.json"},
		{name: "provenance", args: []string{"attest", "-type", "slsaprovenance1", "-predicate", "provenance.json"}, suffix: ".provenance.sigstore.json"},
		{name: "sbom", args: []string{"attest", "-type=cyclonedx", "-predicate=provenance.json"}, suffix: ".cdx.sigstore.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, sigstore := dist(t)
			args := append([]string{}, tc.args...)
			for i, a := range args {
				args[i] = strings.ReplaceAll(a, "provenance.json", filepath.Join(dir, "provenance.json"))
			}
			a, b := filepath.Join(dir, "a.tar.gz"), filepath.Join(dir, "b.tar.gz")
			var stdout, stderr bytes.Buffer
			if code := run(t.Context(), append(args, a, b), sigstore, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			if want := a + tc.suffix + "\n" + b + tc.suffix + "\n"; stdout.String() != want {
				t.Fatalf("stdout = %q, want %q", stdout.String(), want)
			}
			for _, f := range []string{a, b} {
				if _, err := os.Stat(f + tc.suffix); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// What is not a request to sign is refused before anything is signed or Sigstore asked.
func TestWhatIsNotARequestIsRefusedAndNothingWritten(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		says string
	}{
		{name: "nothing", says: "usage"},
		{name: "a mode there is not", args: []string{"verify", "a.tar.gz"}, says: "usage"},
		{name: "no file", args: []string{"blob"}, says: "usage"},
		{name: "a flag there is not", args: []string{"blob", "-bundle", "x", "a.tar.gz"}, says: "-bundle"},
		{name: "a blob with a predicate", args: []string{"blob", "-predicate", "provenance.json", "a.tar.gz"}, says: "blob takes no"},
		{name: "a blob with a type", args: []string{"blob", "-type", "cyclonedx", "a.tar.gz"}, says: "blob takes no"},
		{name: "an attestation of no type", args: []string{"attest", "-predicate", "provenance.json", "a.tar.gz"}, says: "no attestation"},
		{name: "an attestation of another type", args: []string{"attest", "-type", "custom", "-predicate", "provenance.json", "a.tar.gz"}, says: "custom"},
		{name: "an attestation with no predicate", args: []string{"attest", "-type", "slsaprovenance1", "a.tar.gz"}, says: "the predicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, _ := dist(t)
			t.Chdir(dir)
			asked := false
			sigstore := func() (sign.Sigstore, error) { asked = true; return sign.Sigstore{}, errors.New("asked") }
			var stdout, stderr bytes.Buffer
			if code := run(t.Context(), tc.args, sigstore, &stdout, &stderr); code != 2 {
				t.Fatalf("exit %d", code)
			}
			if asked || !strings.Contains(stderr.String(), tc.says) {
				t.Fatalf("asked %v, stderr = %s", asked, stderr.String())
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
				t.Fatalf("written: %v %v", entries, err)
			}
		})
	}
}

// A file that cannot be signed fails the run there: the files after it are not signed.
func TestAFailureStopsTheRun(t *testing.T) {
	dir, s, sigstore := dist(t)
	s.Fail.Store(3)
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"blob", filepath.Join(dir, "a.tar.gz"), filepath.Join(dir, "b.tar.gz")}, sigstore, &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "a.tar.gz") {
		t.Fatalf("exit %d, stdout %q, stderr %s", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "b.tar.gz.sigstore.json")); err == nil {
		t.Fatal("the next file was signed")
	}
}

// Outside a job with id-token: write there is no Sigstore to sign on, and the run says why.
func TestOutsideAJobWithAnIDTokenItRefuses(t *testing.T) {
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	dir, _, _ := dist(t)
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"blob", filepath.Join(dir, "a.tar.gz")}, publicGood, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(stderr.String(), "id-token: write") {
		t.Fatalf("stderr = %s", stderr.String())
	}
}

// In one, the Sigstore is the public instance, under the pinned root.
func TestInAJobItSignsOnThePublicInstance(t *testing.T) {
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://runner.test/token?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "t")
	s, err := publicGood()
	if err != nil || s.Token == nil || s.Trust == nil {
		t.Fatalf("publicGood = %+v, %v", s, err)
	}
}
