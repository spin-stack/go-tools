package mutate_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/spin-stack/go-tools/internal/gittest"
	"github.com/spin-stack/go-tools/internal/mutate"
)

// The SQL a change touches is the lines of the files -text names that it changed, and all of
// one not yet committed; never a file no pattern names, and none at all with no pattern.
func TestTheSQLAChangeTouchesIsInTheFilesItIsToldAreSQL(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	gittest.Run(t, dir, "init", "-q", "-b", "main")
	write := func(name, body string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o750))
		require.NoError(t, os.WriteFile(name, []byte(body), 0o600))
	}
	write("schema/allow/pending.txt", "drop column public.t.a\nfill column public.t.b b = 1\n")
	write("notes.txt", "a\nb\n")
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-qm", "first")

	write("schema/allow/pending.txt", "drop column public.t.a\nfill column public.t.b b = 2\n")
	write("notes.txt", "a\nc\n")
	write("schema/allow/next.txt", "fill column public.t.c c > 1\n")
	write("schema/allow/deeper/other.txt", "fill column public.t.d d > 1\n")

	changed, err := mutate.Changed(t.Context(), "HEAD", "schema/allow/*.txt")
	require.NoError(t, err)
	assert.Equal(t, map[string]map[int]bool{
		"schema/allow/pending.txt": {2: true},
		// Not committed: all of it, its newlines and the line after the last.
		"schema/allow/next.txt": {1: true, 2: true},
	}, changed, "the SQL a change touched is not what the patterns name of it")

	changed, err = mutate.Changed(t.Context(), "HEAD")
	require.NoError(t, err)
	assert.Empty(t, changed, "a file of text was broken with no pattern naming it")
}

// What the packages embed is read off go list, from the module's root wherever this runs: the
// files their code embeds, and not those of their tests.
func TestEmbeddedIsWhatThePackagesCodeEmbeds(t *testing.T) {
	root := embeddingModule(t)
	t.Chdir(filepath.Join(root, "migrate"))
	got, err := mutate.Embedded(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"schema/allow/pending.txt": "schema"}, got)
}

// An edit of SQL a package embeds from a directory of its own is built into that package and
// asked of the packages that import it: here the schema has no tests, and its importer's are what
// hold what the file says. An importer whose tests never read it lets the edit through.
func TestAnEditOfEmbeddedSQLIsAskedOfItsPackagesImporters(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the tests of a module of its own")
	}
	root := embeddingModule(t)
	t.Chdir(root)
	file := filepath.Join("schema", "allow", "pending.txt")
	planned, err := mutate.PlanText(file, "schema", nil)
	require.NoError(t, err)
	require.Len(t, planned, 2, "%v", whats(planned))
	for i := range planned {
		planned[i].ID = i + 1
	}

	tally, err := mutate.RunAll(t.Context(), planned, map[string][]string{"schema": {"./migrate"}}, "2m", 1, nil, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 2, tally.Killed, "an importer that reads what the schema embeds did not refuse an edit of it: survived %v", tally.Survived)
	before, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "fill column public.t.b b > 1\n", string(before), "the file itself was written")

	tally, err = mutate.RunAll(t.Context(), planned, map[string][]string{"schema": {"./reader"}}, "2m", 1, nil, io.Discard)
	require.NoError(t, err)
	assert.Len(t, tally.Survived, 2, "an importer whose tests never read the file refused an edit of it")

	tally, err = mutate.RunAll(t.Context(), planned, nil, "2m", 1, nil, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 2, tally.Untested)
	assert.Equal(t, map[string]bool{"schema": true}, tally.UntestedPackages, "the package with no tests is not the one that embeds the file")
}

// embeddingModule is a module whose schema package embeds allow/pending.txt and has no tests;
// migrate imports it and its test holds what the file says, and reader imports it and tests
// nothing of it. Reader's test embeds a file of its own, which is no code.
func embeddingModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":                   "module example.com/m\n\ngo 1.24\n",
		"schema/schema.go":         "package schema\n\nimport \"embed\"\n\n//go:embed allow\nvar Allow embed.FS\n",
		"schema/allow/pending.txt": "fill column public.t.b b > 1\n",
		"migrate/migrate.go": "package migrate\n\nimport (\n\t\"io/fs\"\n\n\t\"example.com/m/schema\"\n)\n\n" +
			"func Rule() string {\n\tb, _ := fs.ReadFile(schema.Allow, \"allow/pending.txt\")\n\treturn string(b)\n}\n",
		"migrate/migrate_test.go": "package migrate\n\nimport \"testing\"\n\nfunc TestTheRule(t *testing.T) {\n" +
			"\tif Rule() != \"fill column public.t.b b > 1\\n\" {\n\t\tt.Fatalf(\"the rule is %q\", Rule())\n\t}\n}\n",
		"reader/reader.go":      "package reader\n\nimport \"example.com/m/schema\"\n\nvar _ = schema.Allow\n\nfunc One() int { return 1 }\n",
		"reader/reader_test.go": "package reader\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {\n\tif One() != 1 {\n\t\tt.Fatal(\"not one\")\n\t}\n}\n",
		"reader/golden_test.go": "package reader\n\nimport _ \"embed\"\n\n//go:embed golden.txt\nvar golden string\n",
		"reader/golden.txt":     "golden\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	return root
}
