package mutate

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spin-stack/go-tools/internal/gittest"
)

// A tree copies the module as git sees it - what it tracks and what it does not ignore - leaves
// out a directory or a file it ignores, and after each run puts back whatever the
// run left, changed or removed, naming each by its path in the source, which is never written.
func TestATreeIsTheModuleAsGitSeesItPutBackAfterEachRun(t *testing.T) {
	root := gitModule(t)
	tree := NewTree(t.TempDir())
	var at string
	ran := func(run func(at string)) {
		t.Helper()
		if err := tree.in(t.Context(), filepath.Join(root, "p"), func(at, _ string) { run(at) }); err != nil {
			t.Fatal(err)
		}
	}
	ran(func(dir string) {
		at = dir
		copiedAsGitSeesIt(t, dir)
		// What a run leaves: a file and a directory; a file rewritten at the same size, so only its
		// time says so, and one whose mode alone changed; two removed; a link pointed elsewhere.
		for _, err := range []error{
			os.WriteFile(filepath.Join(dir, "left.txt"), []byte("left"), 0o600),
			os.MkdirAll(filepath.Join(dir, "made/under"), 0o700),
			os.WriteFile(filepath.Join(dir, "tracked.go"), []byte("package q\n"), 0o600),
			os.Chmod(filepath.Join(dir, "mode.txt"), 0o400),
			os.Remove(filepath.Join(dir, "untracked.txt")),
			os.Remove(filepath.Join(dir, "testdata/x.txt")),
			os.Remove(filepath.Join(dir, "link")),
			os.Symlink("elsewhere", filepath.Join(dir, "link")),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	var want []string
	for _, name := range []string{"left.txt", "link", "made", "mode.txt", "testdata/x.txt", "tracked.go", "untracked.txt"} {
		want = append(want, filepath.Join(root, "p", name))
	}
	if got := tree.Wrote(); !slices.Equal(got, want) {
		t.Errorf("wrote %v, want %v", got, want)
	}
	putBack(t, root, at)

	// The next run finds it as it was made, and leaves nothing to name.
	ran(func(dir string) {
		if dir != at {
			t.Errorf("the second run is in %s, not the copy already made at %s", dir, at)
		}
	})
	if got := tree.Wrote(); !slices.Equal(got, want) {
		t.Errorf("a run that wrote nothing added to what was written: %v", got)
	}
}

// A run's temporary directory is empty, its own and gone once it returns, and short enough that
// a test with a long name binds a socket in its t.TempDir() there, however deep the tree is.
func TestARunsTemporaryDirectoryTakesASocketFromATestWithALongName(t *testing.T) {
	// The run's directory is made under TMPDIR, as short as a runner's here. Under mutate's own
	// run TMPDIR is already a run's directory, 17 bytes deeper, and this socket's path would be
	// over the 108 bytes one may have: a failure of where the test ran, not of what it holds.
	t.Setenv("TMPDIR", "/tmp")
	root := gitModule(t)
	tree := NewTree(filepath.Join(t.TempDir(), "trees", "12", "a-tree-as-deep-as-a-runner-makes-it"))
	var tmps []string
	for range 2 {
		err := tree.in(t.Context(), filepath.Join(root, "p"), func(_, tmp string) {
			tmps = append(tmps, tmp)
			if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
				t.Errorf("the run's temporary directory holds %v (%v), not nothing", entries, err)
			}
			// As t.TempDir() makes one: the test's name and a number, then a directory per call.
			dir := filepath.Join(tmp, "TestTheKeepCommandHoldsALeaseForAsLongAsItsCommandRuns1008086323", "001")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			l, err := net.Listen("unix", filepath.Join(dir, "identity.sock"))
			if err != nil {
				t.Fatalf("a socket in a long-named test's directory: %v", err)
			}
			_ = l.Close() // only that it bound is asked
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if tmps[0] == tmps[1] {
		t.Errorf("two runs shared the temporary directory %s", tmps[0])
	}
	for _, tmp := range tmps {
		if _, err := os.Stat(tmp); err == nil {
			t.Errorf("%s outlived its run", tmp)
		}
	}
}

// What a killed test leaves in its temporary directory is removed: a read-only directory of
// read-only files, as a test that restores its modes in t.Cleanup leaves it when it never got
// there. A link out of the directory is removed, never followed: what it points at keeps its
// files and its mode. A directory already gone is no error.
func TestATemporaryDirectoryAKilledTestLeftReadOnlyIsRemoved(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(t *testing.T, dir string)
	}{
		{"read-only directory of read-only files", func(t *testing.T, dir string) {
			t.Helper()
			ro := filepath.Join(dir, "TestAnArtifact1715224689", "002")
			readOnlyDir(t, ro)
		}},
		{"a link to a read-only directory outside it", func(t *testing.T, dir string) {
			t.Helper()
			outside := filepath.Join(t.TempDir(), "outside")
			readOnlyDir(t, outside)
			t.Cleanup(func() { _ = os.Chmod(outside, 0o700) }) //nolint:gosec // a directory, made writable so t.TempDir can remove it
			if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				info, err := os.Stat(outside)
				if err != nil {
					t.Fatalf("the link's target is gone: %v", err)
				}
				if perm := info.Mode().Perm(); perm != 0o500 {
					t.Errorf("the link's target is %v, want it untouched at 0500", perm)
				}
				if _, err := os.Stat(filepath.Join(outside, "mkfs.ext4")); err != nil {
					t.Errorf("the link's target lost its file: %v", err)
				}
			})
		}},
		{"already gone", func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "m")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.make(t, dir)
			if err := removeAll(dir); err != nil {
				t.Fatalf("removing %s: %v", dir, err)
			}
			if _, err := os.Lstat(dir); err == nil {
				t.Errorf("%s outlived its removal", dir)
			}
		})
	}
}

// readOnlyDir makes dir a 0500 directory holding two 0400 files.
func readOnlyDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mkfs.ext4", "spin-supervisor.qcow2"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // a directory, read-only as the test that left it made it
		t.Fatal(err)
	}
}

// Of what git ignores, the copy holds what Go compiles or embeds, under any build tag - the code
// a repository generates before a run instead of committing it - and nothing else. A repository
// nested in the module is linked whole: a file Go compiles in it is the checkout's own, seen
// through the link, and is never copied over it.
func TestTheCopyHoldsWhatGoBuildsFromThoughGitIgnoresIt(t *testing.T) {
	files := map[string]string{
		"go.mod":             "module example.com/built\n\ngo 1.24\n",
		".gitignore":         "zz_*\ntable.json\nnotes.txt\n_output/\n",
		"p/p.go":             "package p\n\nimport _ \"embed\"\n\n//go:embed table.json\nvar table string\n",
		"p/zz_types.go":      "package p\n",
		"p/zz_types_test.go": "package p\n",
		"p/zz_never.go":      "//go:build never\n\npackage p\n",
		"p/table.json":       "{}\n",
		"p/notes.txt":        "ignored, and nothing Go reads\n",
		"_output/out.go":     "package out\n",
		"tool/tool.go":       "package tool\n",
		"tools/zz_tools.go":  "package tools\n",
	}
	root := t.TempDir()
	writeFiles(t, root, files)
	gittest.Run(t, filepath.Join(root, "tool"), "init", "-q")
	for _, args := range [][]string{{"init", "-q"}, {"add", "go.mod", ".gitignore", "p/p.go"}} {
		gittest.Run(t, root, args...)
	}
	const copied, linked, absent = "copied", "linked", "absent"
	cases := []struct {
		name, path, want string
	}{
		{"tracked", "p/p.go", copied},
		{"ignored, and compiled", "p/zz_types.go", copied},
		{"ignored, and compiled into the package's tests", "p/zz_types_test.go", copied},
		{"ignored, and compiled under a tag no build sets", "p/zz_never.go", copied},
		{"ignored, and embedded", "p/table.json", copied},
		{"ignored, and nothing Go reads", "p/notes.txt", absent},
		{"ignored, in a directory Go never builds", "_output/out.go", absent},
		{"a nested repository", "tool", linked},
		{"compiled, in a nested repository", "tool/tool.go", copied},
		{"ignored, a package whose directory's name begins with a nested repository's", "tools/zz_tools.go", copied},
	}
	err := NewTree(t.TempDir()).in(t.Context(), root, func(at, _ string) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				info, err := os.Lstat(filepath.Join(at, tc.path))
				switch {
				case tc.want == absent:
					if err == nil {
						t.Errorf("%s, which git ignores and Go does not build from, is in the copy", tc.path)
					}
				case err != nil:
					t.Errorf("%s is not in the copy: %v", tc.path, err)
				case tc.want == linked:
					if target, err := os.Readlink(filepath.Join(at, tc.path)); err != nil || target != filepath.Join(root, tc.path) {
						t.Errorf("%s is %v, linked to %q (%v), want a link to the checkout's", tc.path, info.Mode(), target, err)
					}
				default:
					if got, err := os.ReadFile(filepath.Join(at, tc.path)); !info.Mode().IsRegular() || err != nil || string(got) != files[tc.path] {
						t.Errorf("%s is a %v holding %q (%v), want the checkout's %q", tc.path, info.Mode(), got, err, files[tc.path])
					}
				}
			})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// writeFiles writes each file, by its slash path from root, with its body.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// gitModule is a module in a git work tree: files tracked, one neither tracked nor ignored, an
// ignored file in its package p, and a directory it ignores.
func gitModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		"go.mod":     "module example.com/tree\n\ngo 1.24\n",
		".gitignore": "out/\n*.log\ngen/\np/table.json\n",
		// Generated and not committed: a package of its own, and a file p embeds. Copied, and still
		// ignored by the copy's git, as by the checkout's.
		"gen/gen.go":       "package gen\n",
		"p/embed.go":       "package p\n\nimport _ \"embed\"\n\n//go:embed table.json\nvar table string\n",
		"p/table.json":     "{}\n",
		"doc.txt":          "tracked, beside the package\n",
		"p/tracked.go":     "package p\n",
		"p/untracked.txt":  "not committed, and not ignored\n",
		"p/skipped.log":    "ignored\n",
		"out/built.txt":    "in an ignored directory\n",
		"p/testdata/x.txt": "a fixture\n",
		"p/mode.txt":       "its mode is changed\n",
	})
	if err := os.Symlink("tracked.go", filepath.Join(root, "p/link")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "go.mod", ".gitignore", "doc.txt", "p/tracked.go", "p/embed.go", "p/link", "p/testdata"}} {
		gittest.Run(t, root, args...)
	}
	return root
}

// copiedAsGitSeesIt checks the copy of gitModule's package p at dir.
func copiedAsGitSeesIt(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"tracked.go", "untracked.txt", "testdata/x.txt", "../doc.txt", "../go.mod"} {
		if info, err := os.Lstat(filepath.Join(dir, name)); err != nil || !info.Mode().IsRegular() {
			t.Errorf("%s is not copied: %v", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "../out")); err == nil {
		t.Error("an ignored directory is in the copy")
	}
	if _, err := os.Lstat(filepath.Join(dir, "skipped.log")); err == nil {
		t.Error("an ignored file was copied")
	}
	if target, err := os.Readlink(filepath.Join(dir, "link")); err != nil || target != "tracked.go" {
		t.Errorf("the link is %q (%v), want the source's own, to tracked.go", target, err)
	}
}

// putBack checks the copy at dir of root's package p is as it was made, and the source as it was.
func putBack(t *testing.T, root, dir string) {
	t.Helper()
	for _, gone := range []string{"left.txt", "made"} {
		if _, err := os.Lstat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s was left in the copy", gone)
		}
		if _, err := os.Lstat(filepath.Join(root, "p", gone)); err == nil {
			t.Errorf("%s was written into the source", gone)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "link")); err != nil || target != "tracked.go" {
		t.Errorf("the link is %q (%v) after the run, want it put back to tracked.go", target, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "mode.txt")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode.txt is %v (%v) after the run, want its source's 0600", info, err)
	}
	for name, body := range map[string]string{
		"tracked.go": "package p\n", "untracked.txt": "not committed, and not ignored\n", "testdata/x.txt": "a fixture\n",
	} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != body {
			t.Errorf("%s is %q (%v) in the copy after the run, want it put back", name, got, err)
		}
	}
}

// The copy is committed as of the checkout's last commit, so a build stamped from git log is
// stamped alike, and a test that asks for the commit is answered.
func TestTheCopyIsCommittedAsTheCheckoutsLastCommit(t *testing.T) {
	root := gitModule(t)
	// Years ago, so a copy dated when it was made cannot match it.
	gittest.Run(t, root, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "--date=2001-02-03T04:05:06Z", "-m", "base")
	want := gittest.Run(t, root, "log", "-1", "--format=%aI")
	tree := NewTree(t.TempDir())
	if err := tree.in(t.Context(), filepath.Join(root, "p"), func(at, _ string) {
		if got := gittest.Run(t, at, "log", "-1", "--format=%aI"); got != want {
			t.Errorf("the copy's commit is dated %s, want the checkout's %s", got, want)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// The copy's history is the checkout's: the checkout's last commit is the parent of the copy's, and
// its tags are the copy's, so a test that reads a release reachable from HEAD runs in the copy as in
// the checkout. In a copy of one commit with no tags it skipped, and every edit only it would refuse
// went through (go-tools#239). The objects are read where the checkout keeps them, and the copy
// writes nothing there; a shallow checkout's copy stops where the checkout does.
func TestTheCopysHistoryAndTagsAreTheCheckouts(t *testing.T) {
	root := gitModule(t)
	commit := func(dir, msg string) {
		gittest.Run(t, dir, "-c", "user.name=t", "-c", "user.email=t@localhost", "-c", "commit.gpgsign=false", "commit", "-q", "-m", msg)
	}
	commit(root, "base")
	gittest.Run(t, root, "tag", "v1")
	writeFiles(t, root, map[string]string{"doc.txt": "after the release\n"})
	gittest.Run(t, root, "add", "doc.txt")
	commit(root, "after")
	gittest.Run(t, root, "tag", "-a", "-m", "annotated", "v2")
	head := gittest.Run(t, root, "rev-parse", "HEAD")
	shallow := filepath.Join(t.TempDir(), "shallow")
	gittest.Run(t, root, "clone", "-q", "--depth=1", "file://"+root, shallow)
	for name, tc := range map[string]struct {
		checkout string
		count    string
		tags     string
	}{
		"a whole history":      {checkout: root, count: "3", tags: "v1\nv2"},
		"a shallow checkout's": {checkout: shallow, count: "2", tags: "v2"},
	} {
		t.Run(name, func(t *testing.T) {
			refs := gittest.Run(t, tc.checkout, "for-each-ref")
			objects := gittest.Run(t, tc.checkout, "count-objects", "-v")
			tree := NewTree(t.TempDir())
			if err := tree.in(t.Context(), filepath.Join(tc.checkout, "p"), func(at, _ string) {
				if got := gittest.Run(t, at, "rev-list", "--count", "HEAD"); got != tc.count {
					t.Errorf("the copy's history is %s commits, want %s: the checkout's and the copy's own", got, tc.count)
				}
				if got := gittest.Run(t, at, "rev-parse", "HEAD^"); got != head {
					t.Errorf("the copy's commit's parent is %s, want the checkout's last, %s", got, head)
				}
				if got := gittest.Run(t, at, "tag", "--merged", "HEAD"); got != tc.tags {
					t.Errorf("the tags reachable from the copy's HEAD are %q, want the checkout's %q", got, tc.tags)
				}
				if got := gittest.Run(t, at, "show", "v2:doc.txt"); got != "after the release" {
					t.Errorf("v2:doc.txt in the copy is %q, want the release's", got)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Run(t, tc.checkout, "for-each-ref"); got != refs {
				t.Errorf("the checkout's refs are\n%s\nafter the copy, not\n%s", got, refs)
			}
			if got := gittest.Run(t, tc.checkout, "count-objects", "-v"); got != objects {
				t.Errorf("the checkout's objects are\n%s\nafter the copy, not\n%s", got, objects)
			}
		})
	}
}

// A test that asks git what the module holds is answered in the copy as in the checkout: the copy
// is a repository of its own with every file it holds staged, which no run's reset takes away or
// names as written. Without one, a gate over the files git lists fails with nothing broken.
func TestATestThatAsksGitWhatTheModuleHoldsIsAnsweredInTheCopy(t *testing.T) {
	root := gitModule(t)
	tree := NewTree(t.TempDir())
	listing := []string{"ls-files", "--cached", "--others", "--exclude-standard"}
	// Sorted: the checkout lists what it tracks before what it does not, and the copy tracks all.
	sorted := func(listed string) string {
		lines := strings.Split(listed, "\n")
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	}
	want := sorted(gittest.Run(t, filepath.Join(root, "p"), listing...))
	for range 2 {
		if err := tree.in(t.Context(), filepath.Join(root, "p"), func(at, _ string) {
			if got := sorted(gittest.Run(t, at, listing...)); got != want {
				t.Errorf("git in the copy lists\n%s\nnot the checkout's\n%s", got, want)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := tree.Wrote(); len(got) != 0 {
		t.Errorf("the copy's own repository was named as written by a run: %v", got)
	}
}

// A tree whose first copy was stopped partway - a run's sibling refused the edit, and first()
// stopped the rest while this one's git add -A held the copy's index.lock - copies the module when
// it is next used, under a context that runs. Kept, the half-made copy's lock failed every later
// copy into the same directory: "Unable to create .../trees/10/0/.git/index.lock: File exists"
// (spin-stack/go-tools#222).
func TestATreeWhoseCopyWasStoppedCopiesTheModuleWhenNextUsed(t *testing.T) {
	root := gitModule(t)
	// Enough for git add -A to hold its lock while the test sees it.
	files := map[string]string{}
	for i := range 2000 {
		files[fmt.Sprintf("p/many/f%04d.txt", i)] = "a file git add -A stages\n"
	}
	writeFiles(t, root, files)
	tree := NewTree(t.TempDir())
	ctx, stop := context.WithCancel(t.Context())
	go func() {
		lock := filepath.Join(tree.dir, "0", ".git", "index.lock")
		for ctx.Err() == nil {
			if _, err := os.Stat(lock); err == nil {
				stop()
			}
			time.Sleep(20 * time.Microsecond)
		}
	}()
	err := tree.in(ctx, filepath.Join(root, "p"), func(string, string) { t.Error("a stopped copy ran its tests") })
	stop()
	if err == nil || !strings.Contains(err.Error(), "git add -A") {
		t.Fatalf("the copy was not stopped in git add -A, so this asks nothing: %v", err)
	}
	if err := tree.in(t.Context(), filepath.Join(root, "p"), func(at, _ string) { copiedAsGitSeesIt(t, at) }); err != nil {
		t.Fatal(err)
	}
}
