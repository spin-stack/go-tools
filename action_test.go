package gotools_test

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The root action downloads the release again when gh fails, waiting 4, 8, 16 and 32 seconds as
// fetch.Client does, and gives up after the fifth attempt; what it installed is the release's.
// fails is how many times gh fails before it downloads; sleep is a stub that only logs.
func TestTheActionDownloadsTheReleaseAgainWhenGHFails(t *testing.T) {
	var action struct {
		Runs struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	read, err := os.ReadFile("action.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(read, &action); err != nil {
		t.Fatal(err)
	}
	script := action.Runs.Steps[0].Run

	for name, c := range map[string]struct {
		fails  int
		sleeps []string
		says   string
	}{
		"gh answers":             {fails: 0},
		"gh fails twice":         {fails: 2, sleeps: []string{"sleep 4", "sleep 8"}},
		"gh fails every attempt": {fails: 9, sleeps: []string{"sleep 4", "sleep 8", "sleep 16", "sleep 32"}, says: "no release download after 5 attempts"},
	} {
		t.Run(name, func(t *testing.T) {
			release, bin, temp := t.TempDir(), t.TempDir(), t.TempDir()
			log, out := filepath.Join(t.TempDir(), "log"), t.TempDir()
			archive := "go-tools_linux_amd64.tar.gz"
			sum := writeArchive(t, filepath.Join(release, archive))
			if err := os.WriteFile(filepath.Join(release, "checksums.txt"), []byte(sum+"  "+archive+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, body := range map[string]string{
				"gh": `[ "$(grep -c '^gh' '` + log + `')" -gt ` + strconv.Itoa(c.fails) + ` ] || { echo "HTTP 502" >&2; exit 1; }` + "\n" +
					`cp '` + release + `'/* .`,
				"sleep": ``,
			} {
				stub := "#!/bin/sh\necho \"" + name + " $*\" >> '" + log + "'\n" + body + "\n"
				if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o700); err != nil { //nolint:gosec // a program the test runs
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = []string{
				"PATH=" + bin + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin",
				"RUNNER_OS=Linux", "RUNNER_ARCH=X64", "RUNNER_TEMP=" + temp,
				"GITHUB_PATH=" + filepath.Join(out, "path"), "GITHUB_ENV=" + filepath.Join(out, "env"),
			}
			said, err := cmd.CombinedOutput()
			logged, _ := os.ReadFile(log) //nolint:errcheck // every case runs gh, which the comparison says
			lines := strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
			var sleeps []string
			for _, l := range lines {
				if strings.HasPrefix(l, "sleep") {
					sleeps = append(sleeps, l)
				}
			}
			if !slices.Equal(sleeps, c.sleeps) {
				t.Errorf("waited %q, want %q", sleeps, c.sleeps)
			}
			if passed := err == nil; passed != (c.says == "") || !strings.Contains(string(said), c.says) {
				t.Fatalf("passed=%t, want a refusal saying %q (none: a pass):\n%s", passed, c.says, said)
			}
			if c.says != "" {
				if asked := len(lines) - len(sleeps); asked != 5 {
					t.Errorf("gh asked %d times, want 5", asked)
				}
				return
			}
			env, err := os.ReadFile(filepath.Join(out, "env"))
			if err != nil {
				t.Fatal(err)
			}
			installed := strings.TrimPrefix(strings.TrimSpace(string(env)), "GO_TOOLS_TASK=")
			if got, err := os.ReadFile(installed); err != nil || string(got) != "the release's task" {
				t.Errorf("GO_TOOLS_TASK names %s, holding %q (%v)", installed, got, err)
			}
		})
	}
}

// writeArchive writes a release archive with ./shim/task in it, and answers its sha256.
func writeArchive(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Create(path) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(f, h))
	tw := tar.NewWriter(gz)
	body := "the release's task"
	for _, hdr := range []*tar.Header{
		{Name: "./shim/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./shim/task", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(body))},
	} {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tw.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []interface{ Close() error }{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
