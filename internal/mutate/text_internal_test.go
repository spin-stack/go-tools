package mutate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each edit of SQL is said as the line it leaves: what a reader of the report would see the
// tests asked about. Only what decides something is edited, and nothing that is data, a comment,
// an assignment or the schema's shape.
func TestTheEditsOfSQLChangeWhatItDecides(t *testing.T) {
	for _, c := range []struct {
		name, source string
		want         []string
	}{
		{
			"spin's fill of a resume's start since (spin#4291)",
			"fill column public.workspace_resumes.started_past workspace_resumes.ran_past OR (SELECT w.desired_state = 3 AND w.generation > workspace_resumes.generation FROM workspaces w WHERE w.id = workspace_resumes.workspace_id)",
			[]string{
				"1: OR becomes AND: workspace_resumes.ran_past AND (SELECT w.desired_state = 3",
				"1: = becomes <>: (SELECT w.desired_state <> 3 AND",
				"1: 3 becomes 4: (SELECT w.desired_state = 4 AND",
				"1: AND becomes OR: w.desired_state = 3 OR w.generation",
				"1: > becomes >=: w.generation >= workspace_resumes.generation",
				"1: = becomes <>: WHERE w.id <> workspace_resumes.workspace_id",
			},
		},
		{
			"a searched CASE's condition, and not a CASE of an operand's",
			"CASE WHEN holds THEN config_root ELSE '' END, case kind when 1 then a end",
			[]string{
				"1: its condition is negated: CASE WHEN NOT holds THEN",
				"1: 1 becomes 2: case kind when 2 then",
			},
		},
		{
			"a WHEN after an IF inside a CASE statement, whose END IF ends no CASE",
			"CASE WHEN a THEN IF b THEN x := 1; END IF; WHEN c THEN x := 2; END CASE; y := CASE WHEN d THEN 3 END",
			[]string{
				"1: its condition is negated: CASE WHEN NOT a THEN",
				"1: 1 becomes 2: x := 2; END IF",
				"1: its condition is negated: END IF; WHEN NOT c THEN",
				"1: 2 becomes 3: x := 3; END CASE",
				"1: its condition is negated: y := CASE WHEN NOT d THEN",
				"1: 3 becomes 4: THEN 4 END",
			},
		},
		{
			"a SET's =, which assigns, and the comparisons in what it assigns and after it",
			"UPDATE t SET a = 1, b = (SELECT c FROM u WHERE u.d = t.d), e = 2 WHERE t.f = 3; UPDATE v SET g = 4",
			[]string{
				"1: 1 becomes 2: SET a = 2, b",
				"1: = becomes <>: WHERE u.d <> t.d)",
				"1: 2 becomes 3: e = 3 WHERE",
				"1: = becomes <>: WHERE t.f <> 3;",
				"1: 3 becomes 4: t.f = 4;",
				"1: 4 becomes 5: SET g = 5",
			},
		},
		{
			"a comparison inside what a SET assigns, and IS DISTINCT FROM, which ends no SET",
			"UPDATE t SET a = b < 2, c = d IS DISTINCT FROM e, f = 3 FROM u JOIN v ON u.id = v.id WHERE t.g = u.g;\n" +
				"UPDATE w SET h = i IS NOT DISTINCT FROM j, k = 4",
			[]string{
				"1: < becomes <=: b <= 2,",
				"1: 2 becomes 3: b < 3,",
				"1: 3 becomes 4: f = 4 FROM",
				"1: = becomes <>: u.id <> v.id",
				"1: = becomes <>: t.g <> u.g;",
				"2: the NOT is dropped: i IS DISTINCT FROM",
				"2: 4 becomes 5: k = 5",
			},
		},
		{
			"a SET inside parentheses, whose assignments end with them",
			"WITH x AS (UPDATE t SET a = 1) SELECT * FROM x WHERE b IN (SELECT c FROM d WHERE e = 2)",
			[]string{
				"1: 1 becomes 2: SET a = 2)",
				"1: = becomes <>: e <> 2)",
				"1: 2 becomes 3: e = 3)",
			},
		},
		{
			"a BETWEEN's AND, which bounds and decides nothing",
			"x BETWEEN 1 AND 5 AND (y BETWEEN 2 AND 6) OR z",
			[]string{
				"1: 1 becomes 2: BETWEEN 2 AND 5",
				"1: 5 becomes 6: AND 6 AND (y",
				"1: AND becomes OR: 5 OR (y",
				"1: 2 becomes 3: BETWEEN 3 AND 6)",
				"1: 6 becomes 7: AND 7) OR",
				"1: OR becomes AND: 6) AND z",
			},
		},
		{
			"NOT, TRUE and FALSE, in the case they are written in",
			"a IS NOT TRUE or b = false and not c",
			[]string{
				"1: the NOT is dropped: a IS TRUE or",
				"1: TRUE becomes FALSE: IS NOT FALSE or",
				"1: OR becomes AND: TRUE and b",
				"1: = becomes <>: b <> false",
				"1: FALSE becomes TRUE: b = true and",
				"1: AND becomes OR: false or not",
				"1: the NOT is dropped: and c",
			},
		},
		{
			"every comparison, and no other operator",
			"a->>'k' = $1 AND b::int < 3 AND c != d AND e <> f AND g <= h AND i >= j AND k #> '{l}' || m",
			[]string{
				"1: = becomes <>: a->>'k' <> $1",
				"1: AND becomes OR: $1 OR b::int",
				"1: < becomes <=: b::int <= 3",
				"1: 3 becomes 4: < 4 AND",
				"1: AND becomes OR: 3 OR c",
				"1: != becomes =: c = d",
				"1: AND becomes OR: d OR e",
				"1: <> becomes =: e = f",
				"1: AND becomes OR: f OR g",
				"1: <= becomes <: g < h",
				"1: AND becomes OR: h OR i",
				"1: >= becomes >: i > j",
				"1: AND becomes OR: j OR k",
			},
		},
		{
			"what is quoted, which is data or SQL another statement runs",
			`a = 'x = 1' AND "b = c" = E'it\'s = 2' OR $q$d = 3$q$ = $$e = 4$$`,
			[]string{
				"1: = becomes <>: a <> 'x = 1'",
				`1: AND becomes OR: 'x = 1' OR "b = c"`,
				`1: = becomes <>: "b = c" <> E'it`,
				`1: OR becomes AND: = 2' AND $q$`,
				"1: = becomes <>: 3$q$ <> $$e",
			},
		},
		{
			"a quote written twice, which is one inside the string",
			"a = 'it''s = 1' AND b",
			[]string{
				"1: = becomes <>: a <> 'it''s",
				"1: AND becomes OR: = 1' OR b",
			},
		},
		{
			"the body of a DO, which is code",
			"DO $$ BEGIN UPDATE t SET a = 1 WHERE b = 2; END $$;",
			[]string{
				"1: 1 becomes 2: SET a = 2 WHERE",
				"1: = becomes <>: WHERE b <> 2;",
				"1: 2 becomes 3: b = 3;",
			},
		},
		{
			"comments, of each kind the files are written with",
			"# a = 1\n// b = 2\n-- c = 3\nd = 4 -- e = 5\n  # f = 6\n/* g = 7\n h = 8 */ i = 9 /* j */ AND k",
			[]string{
				"4: = becomes <>: d <> 4",
				"4: 4 becomes 5: d = 5 --",
				"7: = becomes <>: */ i <> 9",
				"7: 9 becomes 10: i = 10 /*",
				"7: AND becomes OR: */ OR k",
			},
		},
		{
			"a # that is not a line's first, which is an operator",
			"x = 1 # y",
			[]string{
				"1: = becomes <>: x <> 1 #",
				"1: 1 becomes 2: x = 2 # y",
			},
		},
		{
			"the 1 an EXISTS selects, which nothing reads, and the one a SELECT returns",
			"WHERE EXISTS (SELECT 1 FROM t WHERE t.a = 1) AND (SELECT 1) = x AND y IN (SELECT 1)",
			[]string{
				"1: = becomes <>: t.a <> 1)",
				"1: 1 becomes 2: t.a = 2)",
				"1: AND becomes OR: 1) OR (SELECT",
				"1: 1 becomes 2: (SELECT 2) = x",
				"1: = becomes <>: (SELECT 1) <> x",
				"1: AND becomes OR: x OR y",
				"1: 1 becomes 2: IN (SELECT 2)",
			},
		},
		{
			"an EXISTS that the source starts with",
			"EXISTS (SELECT 1) OR x",
			[]string{"1: OR becomes AND: (SELECT 1) AND x"},
		},
		{
			"a WHEN no CASE is open for, as an exception handler's",
			"DO $$ BEGIN x := 1; EXCEPTION WHEN others THEN x := 2; END $$",
			[]string{
				"1: 1 becomes 2: x := 2; EXCEPTION",
				"1: 2 becomes 3: x := 3; END",
			},
		},
		{
			"a WHEN after the CASEs it was in ended, an END LOOP ending none of them",
			"DO $$ BEGIN CASE WHEN a THEN LOOP EXIT; END LOOP; WHEN b THEN x := CASE WHEN c THEN 1 END; END CASE; EXCEPTION WHEN others THEN x := 2; END $$",
			[]string{
				"1: its condition is negated: CASE WHEN NOT a THEN",
				"1: its condition is negated: END LOOP; WHEN NOT b THEN",
				"1: its condition is negated: x := CASE WHEN NOT c THEN",
				"1: 1 becomes 2: THEN 2 END;",
				"1: 2 becomes 3: x := 3; END $$",
			},
		},
		{
			"a WHEN after a simple CASE inside a searched one ended, and one after both ended",
			"DO $$ BEGIN x := CASE WHEN a THEN CASE k WHEN 1 THEN 2 END WHEN b THEN 3 END; EXCEPTION WHEN others THEN x := 4; END $$",
			[]string{
				"1: its condition is negated: x := CASE WHEN NOT a THEN",
				"1: 1 becomes 2: CASE k WHEN 2 THEN",
				"1: 2 becomes 3: THEN 3 END WHEN",
				"1: its condition is negated: END WHEN NOT b THEN",
				"1: 3 becomes 4: THEN 4 END;",
				"1: 4 becomes 5: x := 5; END $$",
			},
		},
		{
			"what a CREATE or an ALTER says, up to its end",
			"CREATE TABLE IF NOT EXISTS t (a INT NOT NULL DEFAULT 0 CHECK (a >= 0)); alter table t add b bool default true; DELETE FROM t WHERE a > 7",
			[]string{
				"1: > becomes >=: WHERE a >= 7",
				"1: 7 becomes 8: a > 8",
			},
		},
		{
			"the lines each edit is on, across a string and a comment of more than one",
			"a = 1\nAND 'x\ny'\n/* z\n*/ = 2",
			[]string{
				"1: = becomes <>: a <> 1",
				"1: 1 becomes 2: a = 2",
				"2: AND becomes OR: OR 'x",
				"5: = becomes <>: */ <> 2",
				"5: 2 becomes 3: = 3",
			},
		},
		{
			"numbers that are no integer, and names with digits or beyond ASCII",
			"a = 1.5 AND b2 = 10 AND café = 9223372036854775807",
			[]string{
				"1: = becomes <>: a <> 1.5",
				"1: AND becomes OR: 1.5 OR b2",
				"1: = becomes <>: b2 <> 10",
				"1: 10 becomes 11: b2 = 11 AND",
				"1: AND becomes OR: 10 OR café",
				"1: = becomes <>: café <> 9223372036854775807",
				"1: 9223372036854775807 becomes 9223372036854775808: café = 9223372036854775808",
			},
		},
		{
			"a parameter, a $ that opens nothing, and what never ends",
			"a = $12 AND b = $ AND c = 'never",
			[]string{
				"1: = becomes <>: a <> $12",
				"1: AND becomes OR: $12 OR b",
				"1: = becomes <>: b <> $",
				"1: AND becomes OR: $ OR c",
				"1: = becomes <>: c <> 'never",
			},
		},
		{
			"a block comment and a dollar quote that never end",
			"a = 1 /* b = 2",
			[]string{"1: = becomes <>: a <> 1", "1: 1 becomes 2: a = 2 /*"},
		},
		{
			"a comparison with a number below zero, and an operator up to a comment",
			"x>-1 AND y<-2 AND z =-3 AND w =-- a = 4\n= 5",
			[]string{
				"1: > becomes >=: x>=-1",
				"1: 1 becomes 2: x>-2 AND",
				"1: AND becomes OR: -1 OR y",
				"1: < becomes <=: y<=-2",
				"1: 2 becomes 3: y<-3 AND",
				"1: AND becomes OR: -2 OR z",
				"1: = becomes <>: z <>-3",
				"1: 3 becomes 4: z =-4",
				"1: AND becomes OR: -3 OR w",
				"1: = becomes <>: w <>-- a",
				"2: = becomes <>: <> 5",
				"2: 5 becomes 6: = 6",
			},
		},
		{
			"an operator up to a block comment, and a dollar-quoted string that is empty",
			"a =/* b */ 1 AND c = $$$$ AND d",
			[]string{
				"1: = becomes <>: a <>/* b */",
				"1: 1 becomes 2: */ 2 AND",
				"1: AND becomes OR: 1 OR c",
				"1: = becomes <>: c <> $$$$",
				"1: AND becomes OR: $$$$ OR d",
			},
		},
		{
			"comments up against what they end at",
			"/**/ a = 1 AND/*x*/b/*y*/= 2",
			[]string{
				"1: = becomes <>: a <> 1",
				"1: 1 becomes 2: a = 2 AND",
				"1: AND becomes OR: 1 OR/*x*/b",
				"1: = becomes <>: /*y*/<> 2",
				"1: 2 becomes 3: = 3",
			},
		},
		{
			"a # after the start of its line, which is an operator",
			"x # 1 = 2",
			[]string{
				"1: 1 becomes 2: x # 2 =",
				"1: = becomes <>: 1 <> 2",
				"1: 2 becomes 3: = 3",
			},
		},
		{
			"a backslash, which escapes only in an E string right before its quote",
			`'a'=b AND c = 'd:\' = e AND f = e 'g\' = 1' = 2 AND E"h\" = i`,
			[]string{
				"1: = becomes <>: 'a'<>b",
				"1: AND becomes OR: b OR c",
				`1: = becomes <>: c <> 'd:\'`,
				`1: = becomes <>: 'd:\' <> e`,
				"1: AND becomes OR: e OR f",
				"1: = becomes <>: f <> e",
				`1: = becomes <>: 'g\' <> 1'`,
				`1: 1 becomes 2: = 2' = 2 AND`,
			},
		},
		{
			"two DO blocks, each body code up to its own tag",
			"DO $$ BEGIN x := 1; END $$;\nDO $b$ BEGIN y := 2; END $b$;\nSELECT $$z = 3$$ = 4",
			[]string{
				"1: 1 becomes 2: x := 2;",
				"2: 2 becomes 3: y := 3;",
				"3: = becomes <>: $$ <> 4",
				"3: 4 becomes 5: = 5",
			},
		},
		{
			"a dollar-quoted string that never ends",
			"a = $q$ b = 2",
			[]string{"1: = becomes <>: a <> $q$"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			edits := sqlEdits(c.source)
			whats := make([]string, len(edits))
			for i, e := range edits {
				whats[i] = fmt.Sprintf("%d: %s", e.line, e.what)
			}
			// Each want is "<line>: <what>: <the edited source around the edit>".
			want, shown := make([]string, len(c.want)), make([]string, len(c.want))
			for i, w := range c.want {
				parts := strings.SplitN(w, ": ", 3)
				want[i], shown[i] = parts[0]+": "+parts[1], parts[2]
			}
			require.Equal(t, want, whats, "the edits made are not the ones that change what the SQL decides")
			for i, e := range edits {
				assert.True(t, shows(c.source, e, shown[i]), "edit %d leaves %q, not %q", i, c.source[:e.start]+e.with+c.source[e.end:], shown[i])
			}
		})
	}
}

// shows is whether the source with e in it holds shown, the edit inside it.
func shows(source string, e textEdit, shown string) bool {
	edited := source[:e.start] + e.with + source[e.end:]
	for from := max(0, e.start+len(e.with)-len(shown)); from <= e.start && from+len(shown) <= len(edited); from++ {
		if edited[from:from+len(shown)] == shown {
			return true
		}
	}
	return false
}

// A mutate-exempt reason in SQL covers its own lines and the line under them, as one in Go does:
// a block of whole lines of comment one of which is the reason, or the comment ending a line.
func TestAReasonInSQLLeavesItsLinesAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.txt")
	require.NoError(t, os.WriteFile(path, []byte(
		"# what the next release fills\n"+ // 1
			"# mutate-exempt: the bound is the release's, which no test of this tree holds\n"+ // 2
			"# and more of it\n"+ // 3
			"fill column a x = 1\n"+ // 4: covered by the block of 1-3
			"fill column b y = 2\n"+ // 5
			"fill column c z = 3 -- mutate-exempt: z is never read\n"+ // 6
			"fill column d w = 4\n"+ // 7: under 6's reason
			"fill column e v = 5\n"+ // 8
			"# a note, and no reason\n"+ // 9
			"fill column f u = 6\n"+ // 10
			"# mutate-exempt: the last\n"+ // 11
			"fill column g s = 7\n"), 0o600)) // 12

	planned, err := PlanText(path, "pkg", nil)
	require.NoError(t, err)
	var lines []int
	for _, m := range planned {
		lines = append(lines, m.Line)
		assert.Equal(t, "pkg", m.Pkg)
		assert.Equal(t, "pkg", m.Package(), "an edit of SQL is not built into the package that embeds it")
		assert.Zero(t, m.Reason)
	}
	assert.Equal(t, []int{5, 5, 8, 8, 10, 10}, lines, "an edit a reason covers was planned, or one it does not was left out")
	assert.Equal(t, "fill column b", planned[0].Func, "an edit of SQL is not named by its line's first words")

	exempted, err := ExemptedText(path, "pkg")
	require.NoError(t, err)
	reasons := map[int]int{}
	for _, m := range exempted {
		reasons[m.Line] = m.Reason
	}
	assert.Equal(t, map[int]int{4: 1, 6: 6, 7: 6, 12: 11}, reasons, "an edit a reason covers is not counted to the line its reason starts on")

	planned, err = PlanText(path, "pkg", map[int]bool{5: true})
	require.NoError(t, err)
	assert.Len(t, planned, 2, "an edit on a line the change did not touch was planned")
}

// A reason over SQL that covers no edit explains nothing, as one over Go does not.
func TestAReasonInSQLOverNothingIsStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pending.txt")
	require.NoError(t, os.WriteFile(path, []byte(
		"# mutate-exempt: over a drop, which nothing here edits\n"+ // 1
			"drop column public.t.c\n"+ // 2
			"# mutate-exempt: over a fill\n"+ // 3
			"# that goes on\n"+ // 4
			"fill column public.t.d d = 1\n"+ // 5
			"drop table public.u -- mutate-exempt: over nothing either\n"+ // 6
			"\n"+ // 7
			"x = 1 -- mutate-exempt: over its own line\n"+ // 8
			"# mutate-exempt: at the end, over nothing\n"), 0o600)) // 9
	stale, err := StaleTextExempts(path)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 6, 9}, stale)

	_, err = StaleTextExempts(filepath.Join(t.TempDir(), "gone.txt"))
	require.Error(t, err)
	_, err = PlanText(filepath.Join(t.TempDir(), "gone.txt"), "pkg", nil)
	require.Error(t, err)
}

// What the packages embed is listed by package, from the module's root: their code's files, and
// not their tests', which are no code under test.
func TestEmbeddedFilesAreNamedFromTheModulesRoot(t *testing.T) {
	got, err := embeddedFrom("/m", "/m/schema\x00allow/pending.txt\x00base.sql\n/m/web\n/m\x00root.txt\n")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"schema/allow/pending.txt": "schema", "schema/base.sql": "schema", "root.txt": "."}, got)

	_, err = embeddedFrom("/m", "elsewhere\x00x.txt\n")
	require.Error(t, err, "a package whose directory is not under the module's root was named")
}

// Only a file a pattern names is SQL, and never Go.
func TestOnlyTheFilesAPatternNamesAreSQL(t *testing.T) {
	patterns := []string{"schema/allow/*.txt", "schema/carry/*.sql"}
	assert.True(t, isText("schema/allow/pending.txt", patterns))
	assert.True(t, isText("schema/carry/pending.sql", patterns))
	assert.False(t, isText("schema/allow/deeper/pending.txt", patterns), "a pattern's * matched a /")
	assert.False(t, isText("schema/base.sql", patterns))
	assert.False(t, isText("schema/allow/x.go", []string{"schema/allow/*"}), "Go was taken as SQL")
	assert.False(t, isText("a.txt", []string{"[", "a.txt["}), "a pattern that is no pattern matched")
	assert.False(t, isText("a.txt", nil))
}

// An edit of a file a package embeds is asked of the importers that can read it: those that
// name the exported variable it is embedded in, where the package reads it nowhere itself. Any
// other way of reading it - the package's own code, a variable only it can name, a file nobody
// can parse - keeps every importer, since nothing tells who reads it then.
func TestTheReadersOfAnEmbeddedFileAreTheImportersThatNameItsVariable(t *testing.T) {
	root := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	write("go.mod", "module example.com/m\n\ngo 1.24\n")
	write("store/schema.go", "package schema\n\nimport \"embed\"\n\n"+
		"//go:embed allow\nvar Allow embed.FS\n\n"+
		"var (\n\t//go:embed \"carry/a.sql\" all:carry/more\n\tCarry embed.FS\n\n\t//go:embed parts/*.sql\n\tparts embed.FS\n)\n\n"+
		"//go:embed read.sql\nvar Read string\n\nvar Joined = Read + \"\"\n\n"+
		"// A doc that embeds nothing.\nvar Other = 1\n")
	write("store/schema_test.go", "package schema\n\nimport \"testing\"\n\nfunc TestNothing(t *testing.T) { _ = Allow }\n")
	for _, f := range []string{"allow/pending.txt", "carry/a.sql", "carry/b.sql", "carry/more/c.sql", "parts/p.sql", "read.sql"} {
		write("store/"+f, "x = 1\n")
	}
	write("migrate/migrate.go", "package migrate\n\nimport \"example.com/m/store\"\n\nvar _ = schema.Allow\n")
	write("carrier/carrier_test.go", "package carrier_test\n\nimport s \"example.com/m/store\"\n\nvar _ = s.Carry\n")
	write("dotted/dotted.go", "package dotted\n\nimport . \"example.com/m/store\"\n\nvar _ = Other\n")
	// Allow and Carry here are other things' names: a parameter, a field of a var, one of a value.
	write("other/other.go", "package other\n\nimport \"example.com/m/store\"\n\nvar _ = schema.Other\n\nfunc f(Allow int) int { return Allow }\n\n"+
		"var v struct{ Allow int }\n\nvar _ = v.Allow + struct{ Carry int }{}.Carry\n")
	write("broken/broken.go", "package broken\n\nfunc {\n")
	importers := []string{"./broken", "./carrier", "./dotted", "./migrate", "./other"}
	t.Chdir(root)
	for _, c := range []struct {
		file string
		want []string
	}{
		{"store/allow/pending.txt", []string{"./broken", "./dotted", "./migrate"}},
		{"store/carry/a.sql", []string{"./broken", "./carrier", "./dotted"}},
		{"store/carry/more/c.sql", []string{"./broken", "./carrier", "./dotted"}},
		// Carry embeds a.sql and more/, not b.sql: no variable embeds it, so who reads it is not known.
		{"store/carry/b.sql", importers},
		// parts is the package's own, and Read is read by its code: whoever calls that reads it.
		{"store/parts/p.sql", importers},
		{"store/read.sql", importers},
	} {
		assert.Equal(t, c.want, Readers("store", c.file, importers), "the readers of %s", c.file)
	}
	assert.Equal(t, importers, Readers("gone", "gone/x.sql", importers), "a package that cannot be read narrowed its importers")
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "p.go"), []byte("package p\n\nimport _ \"embed\"\n\n//go:embed x.sql\nvar X string\n"), 0o600))
	assert.Equal(t, importers, Readers(outside, filepath.Join(outside, "x.sql"), importers), "a package outside any module narrowed its importers")

	write("store/bad.go", "package schema\n\nvar = \n")
	assert.Equal(t, importers, Readers("store", "store/allow/pending.txt", importers), "a package whose code cannot be read narrowed its importers")
}
