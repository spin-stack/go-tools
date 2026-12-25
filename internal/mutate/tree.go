package mutate

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tree is a private copy of the modules a run's tests are run in, with a temporary directory of its
// own, held by one test process at a time and put back as its source is after each. A test that writes into its directory - a
// Dockerfile it generates, a file it means to read back - writes into a copy no other run reads.
// Run where the package's sources are, edits asked side by side shared one directory: what one
// wrote, another's tests read, so an edit refused alone was let through beside another, and the
// files stayed in the checkout when the run was over.
//
// The copy is the module as git sees it: its tracked files and those it does not ignore, so a
// test reads testdata/ and ../../docs as it would in place. What git ignores is left out, as a
// clean checkout - CI's - has none of it. Shared, a developer's _output was one directory for
// tests run side by side in different copies, which collided there and refused edits CI let
// through (spin-stack/machine#418). The exception is what Go compiles or embeds: a repository
// that does not commit its generated code (spin-stack/spin#1921) makes it before a run, and a
// test that reads the module as it runs - go list over it, a file it opens - found none of it in
// the copy and failed with nothing broken. A repository nested in the module is linked, not
// copied. It is a git repository of its own, those files staged (copyModule says why).
// Outside a git work tree it is every file under the module's root. The tests
// are built where the sources are, and only run here.
type Tree struct {
	dir    string
	copies map[string]*treeCopy // by the root of the module each copies
	wrote  map[string]bool      // what runs left or changed, by its path in the source
}

// NewTree is a tree under dir, which it makes when it is first used.
func NewTree(dir string) *Tree {
	return &Tree{dir: dir, copies: map[string]*treeCopy{}, wrote: map[string]bool{}}
}

// Slots is a run's test processes, each in a tree of its own (Tree), made the first time one more
// is wanted and used again after: a tree is a copy of the module.
type Slots struct {
	room *room
	dir  string
	mu   sync.Mutex
	free []*Tree
	all  []*Tree
}

// NewSlots is n test processes at once, in trees under dir; n of 0 is as many as the machine has
// room for (room), from half its cores' worth, today's measure of a test process, to twice its
// cores': past that the run's one PostgreSQL holds the connections of more test processes than
// were ever measured beside each other, and a test refused for want of one reads as an edit
// refused.
func NewSlots(dir string, n int) *Slots {
	r := fixedRoom(n)
	if n <= 0 {
		r = machineRoom(runtime.NumCPU()/2, 2*runtime.NumCPU())
	}
	return &Slots{room: r, dir: dir}
}

// with runs f in a tree no other process runs in, once there is room for one more, and gives the
// tree back after; ctx's error where it ended first, and f did not run.
func (s *Slots) with(ctx context.Context, f func(*Tree)) error {
	return s.room.with(ctx, func() {
		tree := s.pop()
		defer s.push(tree)
		f(tree)
	})
}

// ask is what f answers in a tree of its own (with), or ctx's error where it ended first.
func (s *Slots) ask(ctx context.Context, f func(*Tree) (Answer, error)) (answer Answer, err error) {
	roomErr := s.with(ctx, func(tree *Tree) { answer, err = f(tree) })
	return answer, cmp.Or(roomErr, err)
}

// pop is a tree none holds, made where every one made is held.
func (s *Slots) pop() *Tree {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.free); n > 0 {
		t := s.free[n-1]
		s.free = s.free[:n-1]
		return t
	}
	t := NewTree(filepath.Join(s.dir, strconv.Itoa(len(s.all))))
	s.all = append(s.all, t)
	return t
}

func (s *Slots) push(t *Tree) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.free = append(s.free, t)
}

// Wrote is every file the tests left, changed or removed in any of the trees, by its path in the
// source, sorted. Called once every process is done.
func (s *Slots) Wrote() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	wrote := map[string]bool{}
	for _, t := range s.all {
		for _, path := range t.Wrote() {
			wrote[path] = true
		}
	}
	return slices.Sorted(maps.Keys(wrote))
}

// Wrote is every file the tests left, changed or removed in the tree, by its path in the source,
// sorted. None of them was written there.
func (t *Tree) Wrote() []string {
	return slices.Sorted(maps.Keys(t.wrote))
}

// in calls run with where dir, a package's directory, is in the tree, copying its module the
// first time, and with an empty temporary directory, the process's TMPDIR; once run returns, the
// copy is put back as the source is and the temporary directory removed. A test's temporary
// directory is shared as its working directory was: a cache folder under os.TempDir() named by
// the millisecond was one directory for two tests started at once, and each failed with nothing
// broken - asked about no edit, so the edits only they reached were let through.
func (t *Tree) in(ctx context.Context, dir string, run func(at, tmp string)) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	root, err := moduleRoot(abs)
	if err != nil {
		return err
	}
	c := t.copies[root]
	if c == nil {
		c, err = copyModule(ctx, root, filepath.Join(t.dir, strconv.Itoa(len(t.copies))))
		if err != nil {
			return fmt.Errorf("mutate: copying %s to run its tests in: %w", root, err)
		}
		t.copies[root] = c
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return err
	}
	// Not under the tree's own directory: a test's t.TempDir() is its name and two levels more
	// under this, and a socket there, from a test with a long name, was past the 108 bytes a unix
	// socket's path may have - so the test failed with nothing broken, and its lines went unasked.
	tmp, err := os.MkdirTemp("", "m")
	if err != nil {
		return err
	}
	run(filepath.Join(c.dst, rel), tmp)
	if err := removeAll(tmp); err != nil {
		return fmt.Errorf("mutate: removing the temporary directory of %s's tests: %w", root, err)
	}
	if err := c.reset(func(rel string) { t.wrote[filepath.Join(c.src, rel)] = true }); err != nil {
		return fmt.Errorf("mutate: putting the copy of %s back after its tests: %w", root, err)
	}
	return nil
}

// removeAll removes dir and everything under it, read-only or not. A test that makes a directory
// read-only puts it back in its t.Cleanup, which never runs when the test binary is killed at its
// timeout - as an edit that hangs it is - and os.RemoveAll cannot unlink a file from a directory
// its owner may not write. Each directory is made its owner's to write and search first, as the
// go command's own removeAll does for a read-only module cache. WalkDir does not follow a link,
// so nothing outside dir has its mode changed.
func removeAll(dir string) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(path, 0o700) //nolint:gosec // a directory, searched to remove what is in it
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(dir)
}

// bin is where a test binary the tree's holder builds goes, beside the copies: one at a time.
func (t *Tree) bin() (string, error) {
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return "", err
	}
	bin := filepath.Join(t.dir, "pkg.test")
	// A package with no tests builds none, and the last one's must not be run in its place.
	if err := os.Remove(bin); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return bin, nil
}

// treeCopy is one module copied: each file as it was made, and every directory that holds one.
type treeCopy struct {
	src, dst string
	files    map[string]treeFile
	dirs     map[string]bool
}

// treeFile is a file of the copy as it was made: a symlink's target, or a regular file's stat.
type treeFile struct {
	link    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

// copyModule copies the module under src to dst: whole, or not at all. A copy stopped partway -
// its run's sibling refused the edit while git add -A held the copy's index.lock - was kept, and
// every later copy into dst failed on the lock (spin-stack/go-tools#222).
func copyModule(ctx context.Context, src, dst string) (_ *treeCopy, err error) {
	files, inGit, err := moduleFiles(ctx, src)
	if err != nil {
		return nil, err
	}
	c := &treeCopy{src: src, dst: dst, files: map[string]treeFile{}, dirs: map[string]bool{}}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeAll(dst))
		}
	}()
	for _, rel := range files {
		if err := c.put(rel); err != nil {
			return nil, err
		}
	}
	if !inGit {
		return c, nil
	}
	// A repository of its own, every file the copy holds in its index: a test that asks git what
	// the module holds - a gate over the files git lists - is answered as in the checkout. Without
	// one it is told "not a git repository", fails with nothing broken, and refuses no edit. Never
	// the checkout's own .git: a test's git that lands there writes into what every worktree
	// commits from.
	// Its one commit is dated as the checkout's last, so a build stamped from git log is stamped
	// as in the checkout, and a test that asks for the commit is answered.
	if err := copyRepository(ctx, src, dst); err != nil {
		return nil, err
	}
	return c, nil
}

// copyRepository makes dst a repository of every file it holds, committed as of src's last commit
// when src has one, and on top of it: the copy's history is the checkout's, and so are its tags.
// Their objects are read where the checkout keeps them (objects/info/alternates), which no git in
// the copy writes to, and a shallow checkout's boundary comes with them. A test that asks for a
// release reachable from HEAD - spin's upgrade test reads the newest one's schema at its tag -
// skipped in a copy of one commit with no tags, and every edit only it would refuse went through
// (go-tools#239). The objects are shared before the files are staged, so a file the checkout has
// committed is not written again. What git said is in the error: an exit status alone names no
// cause.
func copyRepository(ctx context.Context, src, dst string) error {
	var env []string
	git := func(dir, stdin string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := output("listing", cmd)
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			return "", fmt.Errorf("git %s in %s: %w: %s", strings.Join(args, " "), dir, err, bytes.TrimSpace(exit.Stderr))
		}
		if err != nil {
			return "", fmt.Errorf("git %s in %s: %w", strings.Join(args, " "), dir, err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git(dst, "", "init", "-q"); err != nil {
		return err
	}
	if err := shareHistory(src, dst, git); err != nil {
		return err
	}
	if _, err := git(dst, "", "add", "-A"); err != nil {
		return err
	}
	if last, err := git(src, "", "log", "-1", "--format=%H%n%aI%n%cI"); err == nil {
		head, dates, _ := strings.Cut(last, "\n")
		author, committer, _ := strings.Cut(dates, "\n")
		if _, err := git(dst, "", "update-ref", "HEAD", head); err != nil {
			return err
		}
		env = []string{"GIT_AUTHOR_DATE=" + author, "GIT_COMMITTER_DATE=" + committer}
		_, err := git(dst, "", "-c", "user.name=mutate", "-c", "user.email=mutate@localhost", "-c", "commit.gpgsign=false",
			"commit", "-q", "--no-verify", "--allow-empty", "-m", "the module as mutate copied it")
		return err
	}
	// A checkout with no commit yet: the copy has none either.
	return nil
}

// shareHistory points dst's repository at src's objects, its shallow boundary and its tags.
func shareHistory(src, dst string, git func(dir, stdin string, args ...string) (string, error)) error {
	path := func(dir, name string) (string, error) {
		return git(dir, "", "rev-parse", "--path-format=absolute", "--git-path", name)
	}
	objects, err := path(src, "objects")
	if err != nil {
		return err
	}
	alternates, err := path(dst, "objects/info/alternates")
	if err != nil {
		return err
	}
	if err := os.WriteFile(alternates, []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	shallow, err := path(src, "shallow")
	if err != nil {
		return err
	}
	// A checkout that is not shallow has no such file, and the copy is not either.
	if boundary, err := os.ReadFile(shallow); err == nil {
		to, err := path(dst, "shallow")
		if err != nil {
			return err
		}
		if err := os.WriteFile(to, boundary, 0o600); err != nil {
			return err
		}
	}
	tags, err := git(src, "", "for-each-ref", "--format=create %(refname) %(objectname)", "refs/tags")
	if err != nil {
		return err
	}
	if tags == "" {
		return nil
	}
	_, err = git(dst, tags+"\n", "update-ref", "--stdin")
	return err
}

// moduleFiles is what of the module under root is copied, by its path from root: what git
// tracks or does not ignore, a nested repository as its directory; and whether root is in a git
// work tree, which is what said so.
func moduleFiles(ctx context.Context, root string) ([]string, bool, error) {
	inside := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree")
	inside.Dir = root
	if _, err := output("listing", inside); err != nil {
		// Stopped, git says nothing about root: copied as outside a work tree, the copy would be
		// every file under it, a checkout's .git and build outputs with them.
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		files, err := walkFiles(root)
		return files, false, err
	}
	list := exec.CommandContext(ctx, "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	list.Dir = root
	said, err := output("listing", list)
	if err != nil {
		return nil, false, fmt.Errorf("git ls-files: %w", err)
	}
	var out []string
	listed := map[string]bool{}
	for path := range strings.SplitSeq(string(said), "\x00") {
		if path != "" {
			rel := filepath.FromSlash(strings.TrimSuffix(path, "/"))
			out = append(out, rel)
			listed[rel] = true
		}
	}
	built, err := buildInputs(ctx, root)
	if err != nil {
		return nil, false, err
	}
	for _, rel := range built {
		if !listed[rel] && !inListedDir(rel, listed) {
			out = append(out, rel)
		}
	}
	return out, true, nil
}

// buildInputsTemplate prints every file of a package Go compiles or embeds, under any build tag,
// one absolute path a line. A file only a tag excludes embeds nothing it is told about.
const buildInputsTemplate = `{{$d := .Dir}}` +
	`{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .CgoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}` +
	`{{range .IgnoredGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}` +
	`{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}` +
	`{{range .EmbedFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .TestEmbedFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}` +
	`{{range .XTestEmbedFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}`

// buildInputs is what Go compiles or embeds of the module under root, by its path from root,
// whether git ignores it or not. A package that does not load - generated code not made yet - is
// listed with what it has (-e), so a checkout that never generated is copied as it is.
func buildInputs(ctx context.Context, root string) ([]string, error) {
	list := exec.CommandContext(ctx, "go", "list", "-e", "-f", buildInputsTemplate, "./...")
	list.Dir = root
	said, err := output("listing", list)
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	var out []string
	for path := range strings.SplitSeq(string(said), "\n") {
		if path == "" {
			continue
		}
		rel, err := filepath.Rel(root, path)
		// mutate-exempt: go list ./..., run in root, names only files under root, in root's own spelling even through a link; this keeps a file named elsewhere from being written outside the copy
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

// inListedDir is whether rel is under a directory git listed - a nested repository, which put
// links whole.
func inListedDir(rel string, listed map[string]bool) bool {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if listed[dir] {
			return true
		}
	}
	return false
}

// walkFiles is every file under root but git's own.
func walkFiles(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		out = append(out, rel)
		return err
	})
	return out, err
}

// put makes rel in the copy as it is in the source: a regular file copied, a symlink with the
// same target, and a directory - a nested repository - linked to the source's.
func (c *treeCopy) put(rel string) error {
	src, dst := filepath.Join(c.src, rel), filepath.Join(c.dst, rel)
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	info, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		// Tracked and since deleted, or gone while the run went on: the copy has it no more.
		delete(c.files, rel)
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	var f treeFile
	switch {
	case info.IsDir():
		f.link = src
	case info.Mode()&fs.ModeSymlink != 0:
		if f.link, err = os.Readlink(src); err != nil {
			return err
		}
	case info.Mode().IsRegular():
		if f, err = copyFile(src, dst, info); err != nil {
			return err
		}
	default:
		return nil // a socket or a device: nothing a test reads as a file
	}
	if f.link != "" {
		if err := os.Symlink(f.link, dst); err != nil {
			return err
		}
	}
	c.files[rel] = f
	for d := filepath.Dir(rel); d != "."; d = filepath.Dir(d) {
		c.dirs[d] = true
	}
	return nil
}

// copyFile copies src to dst with its mode and its modification time, which is in the past, so
// any write after is seen by the time alone; the stat it answers is the copy's.
func copyFile(src, dst string, info fs.FileInfo) (treeFile, error) {
	body, err := os.ReadFile(src) //nolint:gosec // a file of the module being copied
	if err != nil {
		return treeFile{}, err
	}
	if err := os.WriteFile(dst, body, info.Mode().Perm()); err != nil {
		return treeFile{}, err
	}
	// WriteFile's mode is under the umask; the copy's is the source's.
	if err := os.Chmod(dst, info.Mode().Perm()); err != nil {
		return treeFile{}, err
	}
	if err := os.Chtimes(dst, info.ModTime(), info.ModTime()); err != nil {
		return treeFile{}, err
	}
	made, err := os.Lstat(dst)
	if err != nil {
		return treeFile{}, err
	}
	return treeFile{size: made.Size(), mode: made.Mode(), modTime: made.ModTime()}, nil
}

// reset puts the copy back as it was made, from the source, and says each file a run left,
// changed or removed.
func (c *treeCopy) reset(wrote func(rel string)) error {
	// What is removed is removed within the copy, whatever a run put in it: a link it made is
	// removed, never followed.
	root, err := os.OpenRoot(c.dst)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	seen := map[string]bool{}
	err = filepath.WalkDir(c.dst, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(c.dst, path)
		if err != nil || rel == "." {
			return err
		}
		if rel == ".git" {
			// The copy's own repository, which no source file is: what a test does to it is
			// not put back - one that needs a repository to change makes its own.
			return fs.SkipDir
		}
		if d.IsDir() {
			if c.dirs[rel] {
				return nil
			}
			wrote(rel)
			if err := root.RemoveAll(rel); err != nil {
				return err
			}
			return fs.SkipDir
		}
		f, ok := c.files[rel]
		seen[rel] = true
		if ok && c.unchanged(path, f) {
			return nil
		}
		wrote(rel)
		if !ok {
			return root.Remove(rel)
		}
		return c.put(rel)
	})
	if err != nil {
		return err
	}
	for rel := range c.files {
		if !seen[rel] {
			wrote(rel)
			if err := c.put(rel); err != nil {
				return err
			}
		}
	}
	return nil
}

// unchanged is whether the file at path is still as f says it was made.
func (c *treeCopy) unchanged(path string, f treeFile) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if f.link != "" {
		target, err := os.Readlink(path)
		return err == nil && target == f.link
	}
	return info.Mode() == f.mode && info.Size() == f.size && info.ModTime().Equal(f.modTime)
}
