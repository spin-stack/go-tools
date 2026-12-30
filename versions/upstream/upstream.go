// Package upstream is where each entry of a versions.yaml stands against what it pins: the newest
// its track finds, the pin of a version, a bump, and a download taken only as the bytes it pins. It is the half of versions that reaches the
// network and runs git, so that a program which embeds its versions.yaml links only
// the half that reads it.
package upstream

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"

	"github.com/spin-stack/go-tools/internal/fetch"
	"github.com/spin-stack/go-tools/versions"
)

// errFollows is an entry whose newest version is another's to say: a person reads it there.
var errFollows = errors.New("versions: follows another")

// errSeriesOver is a kernel whose series kernel.org no longer lists: check says so, and a bump
// leaves the pin where it is, so a refresh goes on with its other entries.
var errSeriesOver = errors.New("the series is over: the pin stays until a person names another")

// newest is the version check says e could be at: the same for an image tracked by its digest,
// or a branch, whose pin is what moves; for an entry tracked with another, what that one is at in v.
func newest(ctx context.Context, v *versions.Versions, e versions.Entry) (string, error) {
	kind, arg, _ := strings.Cut(e.Track, " ")
	switch kind {
	case "github-release":
		repo, prefix := releaseRepo(e, arg)
		tag, err := githubRelease(ctx, repo)
		if err != nil {
			return "", err
		}
		return releaseVersion(tag, prefix, e)
	case "go":
		return newestGo(ctx, e.Version)
	case "kernel":
		releases, err := kernelReleases(ctx)
		if err != nil {
			return "", err
		}
		return kernelSeries(e.Version, releases)
	case "digest", "branch":
		return e.Version, nil
	case "tags":
		tags, err := releaseTags(ctx, arg, strings.HasPrefix(e.Version, "v"))
		if err != nil {
			return "", err
		}
		if e.Kind != versions.Download {
			return tags[0], nil
		}
		return newestPublished(ctx, e, tags)
	case "commit":
		repo, branch, _ := strings.Cut(arg, " ")
		return branchHead(ctx, repo, branch)
	case "pypi":
		var p struct {
			Info struct {
				Version string `json:"version"`
			} `json:"info"`
		}
		if err := getJSON(ctx, "https://pypi.org/pypi/"+e.Source+"/json", &p); err != nil {
			return "", err
		}
		return p.Info.Version, nil
	case "page":
		return newestOnPage(ctx, arg, e.Source)
	case "launchpad":
		return launchpadSource(ctx, arg)
	case "today":
		return Settled(time.Now()), nil
	case "follows":
		return "", fmt.Errorf("%w: %s", errFollows, arg)
	case "with":
		return newestWith(ctx, v, e)
	}
	return "", fmt.Errorf("versions: %s tracks %q, which check does not know", e.Name, e.Track)
}

// Settled is the newest day whose files are pinned at now: two midnights back. snapshot.debian.org
// takes in what it was given for a day during the next one, so an index of midnight that was pinned
// that same day had another SHA-256 by the evening, and a release of spin could not be installed.
func Settled(now time.Time) string {
	return now.UTC().AddDate(0, 0, -2).Format("20060102") + "T000000Z"
}

// resolve is the pin of e at version: an image's digest, a tag's or a branch's commit, a
// download's sha256.
func resolve(ctx context.Context, e versions.Entry, version string) (string, error) {
	e.Version = version
	switch e.Kind {
	case versions.Image:
		// Asked of the registry, not of docker: the buildx a CI builder installs printed its whole
		// listing for `imagetools inspect --format`, and that was written as the pin.
		pin, err := crane.Digest(e.Source+":"+version, crane.WithContext(ctx), crane.WithAuthFromKeychain(authn.DefaultKeychain))
		if err != nil {
			return "", fmt.Errorf("versions: %s:%s: %w", e.Source, version, err)
		}
		return pin, nil
	case versions.Git:
		out, err := run(ctx, "git", "ls-remote", e.Source,
			"refs/tags/"+version, "refs/tags/"+version+"^{}", "refs/heads/"+version)
		if err != nil {
			return "", err
		}
		// An annotated tag is its own object: the commit is the line for the tag peeled (^{}).
		pin := ""
		sc := bufio.NewScanner(strings.NewReader(out))
		for sc.Scan() {
			sha, ref, _ := strings.Cut(sc.Text(), "\t")
			if pin == "" || strings.HasSuffix(ref, "^{}") {
				pin = sha
			}
		}
		if pin == "" {
			return "", fmt.Errorf("versions: %s has no tag or branch %s", e.Source, version)
		}
		return pin, nil
	case versions.Download:
		return sha256Of(ctx, e.URL())
	case versions.Date, versions.PyPI, versions.Module:
		return "", nil
	}
	return "", fmt.Errorf("versions: %s is a %s, which nothing resolves", e.Name, e.Kind)
}

// ErrBackwards is a bump refused because it would move a pin to what is older than it.
var ErrBackwards = errors.New("a bump does not move a pin backwards")

// Bump is v's file with name pinned at version - the newest its track finds when version is "",
// which leaves a download at that version as it is - and the entry as that file has it. Every
// entry tracked with name moves in the same file, to
// what name is then at: one moved without the other is a file the gate refuses, so they are one
// bump. Nothing is written: that is the caller's.
//
// It never moves a pin backwards, and refuses with ErrBackwards what would: a version whose
// numbers are lower than the pin's, and for a git entry of a GitHub repository whose version
// says neither way - a branch, or a branch's commit moved to a tag - a commit the pinned one
// already holds. `versions bump spin v20261024.01` moved website's pin three weeks back and
// exited 0, and an upstream whose "latest" is older than the pin did the same with no version
// named. An entry tracked with another is not asked: it goes where that one is. BumpBackwards is
// the bump of a person who means it.
func Bump(ctx context.Context, v *versions.Versions, name, version string) (versions.Entry, []byte, error) {
	return bump(ctx, v, name, version, false)
}

// BumpBackwards is Bump, to an older version or commit too.
func BumpBackwards(ctx context.Context, v *versions.Versions, name, version string) (versions.Entry, []byte, error) {
	return bump(ctx, v, name, version, true)
}

func bump(ctx context.Context, v *versions.Versions, name, version string, backwards bool) (versions.Entry, []byte, error) {
	e, err := v.Get(name)
	if err != nil {
		return versions.Entry{}, nil, err
	}
	followers := v.Followers(name)
	// A new commit with the old archive's sum is a build that fails on the checksum, at best.
	for _, a := range append([]versions.Entry{e}, followers...) {
		if a.Archive != "" {
			return versions.Entry{}, nil, fmt.Errorf("versions: %s's archive is what a build's git writes of the commit, so it is bumped by hand: see its note", a.Name)
		}
	}
	if a, ok, _ := e.With(); ok && version != "" {
		want, err := newest(ctx, v, e)
		if err != nil {
			return versions.Entry{}, nil, err
		}
		switch {
		case version == want:
		case a.Repo != "":
			return versions.Entry{}, nil, fmt.Errorf("versions: %s is with %s's %s, at %q: it moves when that one does", name, a.Repo, a.Name, want)
		default:
			return versions.Entry{}, nil, fmt.Errorf("versions: %s is with %s, at %q: bump %s", name, a.Name, want, a.Name)
		}
	}
	if version == "" {
		var there bool
		if version, there, err = toNewest(ctx, v, e); err != nil {
			return versions.Entry{}, nil, err
		}
		if there {
			out, err := v.Set(e.Name, e.Version, e.Pin)
			return e, out, err
		}
	}
	// An entry with another goes where that one is, and a person who said backwards meant it.
	pin := pinLater
	if _, follows, _ := e.With(); backwards || follows {
		pin = pinAt
	}
	moved, out, err := pin(ctx, v, e, version)
	if err != nil {
		return versions.Entry{}, nil, err
	}
	for _, f := range followers {
		next, err := versions.Parse(out)
		if err != nil { // mutate-exempt: out is what Set or SetPins read back whole
			return versions.Entry{}, nil, err
		}
		want, err := next.Expected(f)
		if err != nil { // mutate-exempt: Parse refuses a file whose with names no entry
			return versions.Entry{}, nil, err
		}
		if _, out, err = pinAt(ctx, next, f, want); err != nil {
			return versions.Entry{}, nil, fmt.Errorf("versions: %s, with %s: %w", f.Name, name, err)
		}
	}
	return moved, out, nil
}

// toNewest is the version a bump with none named moves e to - the pin's own for a kernel whose
// series is over - and whether e is there already: a download is, at its version, since its pin
// is what that version was published as, as check says. Fetched again it is the same pin, or
// bytes that are not the release (spin-stack/machine#958).
func toNewest(ctx context.Context, v *versions.Versions, e versions.Entry) (version string, there bool, err error) {
	version, err = newest(ctx, v, e)
	switch {
	case errors.Is(err, errSeriesOver):
		version = e.Version
	case err != nil:
		return "", false, fmt.Errorf("%w; name the version", err)
	}
	return version, e.Kind == versions.Download && version == e.Version, nil
}

// pinAt is v's file with e pinned at version, resolved as its kind is, and e as that file has it.
func pinAt(ctx context.Context, v *versions.Versions, e versions.Entry, version string) (versions.Entry, []byte, error) {
	if len(e.Pins) > 0 {
		return bumpPins(ctx, v, e, version)
	}
	pin, err := resolve(ctx, e, version)
	if err != nil {
		return versions.Entry{}, nil, err
	}
	out, err := v.Set(e.Name, version, pin)
	if err != nil {
		return versions.Entry{}, nil, err
	}
	e.Version, e.Pin = version, pin
	return e, out, nil
}

// bumpPins is Bump for a download pinned per platform: each platform's file at version, hashed.
// One the release does not have refuses the bump whole, since a pin left at the old version beside
// new ones would be a file of another release.
func bumpPins(ctx context.Context, v *versions.Versions, e versions.Entry, version string) (versions.Entry, []byte, error) {
	e.Version = version
	pins := map[string]string{}
	for p := range e.Pins {
		goos, goarch, _ := strings.Cut(p, "/")
		one, err := e.For(goos, goarch)
		if err != nil { // mutate-exempt: p is one of e's own platforms, which For always has
			return versions.Entry{}, nil, err
		}
		if pins[p], err = sha256Of(ctx, one.URL()); err != nil {
			return versions.Entry{}, nil, fmt.Errorf("versions: %s for %s: %w", e.Name, p, err)
		}
	}
	out, err := v.SetPins(e.Name, version, pins)
	if err != nil {
		return versions.Entry{}, nil, err
	}
	e.Pins = pins
	return e, out, nil
}

// Pinned is e's download, refused past limit bytes, and unless its SHA-256 is e's pin: the check
// beside the resolve that wrote the pin. A download pinned per platform is this platform's file.
func Pinned(ctx context.Context, e versions.Entry, limit int64) ([]byte, error) {
	e, err := e.For(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, err
	}
	raw, err := fetch.Bytes(ctx, e.URL(), limit)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != e.Pin {
		return nil, fmt.Errorf("%s is not what versions.yaml pins: its SHA-256 is %s", e.Name, got)
	}
	return raw, nil
}

// PinnedFile is e's download as a file in dir, named as its URL names it, and its path: the file
// already there when its SHA-256 is e's pin, and otherwise downloaded again and kept only when it
// is. A file there is checked every time, not only after a download, since a cached file is the
// one that can have been replaced since - and one that is not the pin is replaced, not trusted
// or left for a person to remove. What is downloaded goes to a file of its own beside it and is
// renamed into place once it is the pin, so a download cut short is never the file.
func PinnedFile(ctx context.Context, e versions.Entry, dir string) (string, error) {
	if e.Kind != versions.Download {
		return "", fmt.Errorf("versions: %s is a %s, not a download", e.Name, e.Kind)
	}
	e, err := e.For(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	file := filepath.Join(dir, path.Base(e.URL()))
	if got, err := fetch.FileSum(file); err == nil && got == e.Pin {
		return file, nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("versions: %w", err)
	}
	part, err := os.CreateTemp(dir, path.Base(file)+".*.part")
	if err != nil {
		return "", fmt.Errorf("versions: %w", err)
	}
	defer func() { _ = os.Remove(part.Name()) }() // gone once renamed; otherwise what was cut short
	err = fetch.File(ctx, e.URL(), part)
	if cerr := part.Close(); err == nil { // mutate-exempt: closing a file just written fails only on a disk that failed the write
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("versions: %s: %w", e.Name, err)
	}
	got, err := fetch.FileSum(part.Name())
	if err != nil { // mutate-exempt: the file this function just wrote and closed
		return "", fmt.Errorf("versions: %w", err)
	}
	if got != e.Pin {
		return "", fmt.Errorf("versions: %s is not what versions.yaml pins: %s's SHA-256 is %s", e.Name, e.URL(), got)
	}
	if err := os.Rename(part.Name(), file); err != nil {
		return "", fmt.Errorf("versions: %w", err)
	}
	return file, nil
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("versions: %s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// newestWith is what an entry tracked with another is at: that one's, in v or in its repository's
// file as it is now.
func newestWith(ctx context.Context, v *versions.Versions, e versions.Entry) (string, error) {
	// A with track of no form has no Repo, and Expected says what is wrong with it.
	a, _, _ := e.With()
	if a.Repo == "" {
		return v.Expected(e)
	}
	other, err := repositoryFile(ctx, a.Repo, a.Released)
	if err != nil {
		return "", err
	}
	return versions.ExpectedIn(e, other)
}

// repositoryFile is the versions.yaml of a GitHub repository, owner/repo, read through the API so
// that GITHUB_TOKEN or GH_TOKEN reaches a private one: at its default branch, what that repository
// pins now, which a release of it made later will carry; or, released, at its latest release's
// tag, what a build of that release has.
func repositoryFile(ctx context.Context, repo string, released bool) (*versions.Versions, error) {
	at := ""
	if released {
		var rel struct {
			Tag string `json:"tag_name"`
		}
		if err := getJSON(ctx, "https://api.github.com/repos/"+repo+"/releases/latest", &rel); err != nil {
			return nil, fmt.Errorf("%s's latest release: %w (a private repository is read with GITHUB_TOKEN or GH_TOKEN)", repo, err)
		}
		if rel.Tag == "" {
			return nil, fmt.Errorf("versions: %s's latest release has no tag", repo)
		}
		at = "?ref=" + url.QueryEscape(rel.Tag)
	}
	var file struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := getJSON(ctx, "https://api.github.com/repos/"+repo+"/contents/"+versions.File+at, &file); err != nil {
		return nil, fmt.Errorf("%w (a private repository is read with GITHUB_TOKEN or GH_TOKEN)", err)
	}
	if file.Encoding != "base64" {
		return nil, fmt.Errorf("versions: %s's %s came as %q, not base64", repo, versions.File, file.Encoding)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("versions: %s's %s: %w", repo, versions.File, err)
	}
	v, err := versions.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s's %w", repo, err)
	}
	return v, nil
}

func getJSON(ctx context.Context, url string, into any) error {
	// Decoded whole once it has all arrived, so an attempt cut short leaves nothing in into.
	var raw json.RawMessage
	if err := fetch.Read(ctx, url, func(body io.Reader) error { return json.NewDecoder(body).Decode(&raw) }); err != nil {
		return fmt.Errorf("versions: %w", err)
	}
	return json.Unmarshal(raw, into)
}

func sha256Of(ctx context.Context, url string) (string, error) {
	var sum string
	err := fetch.Read(ctx, url, func(body io.Reader) error {
		h := sha256.New()
		n, err := io.Copy(h, body)
		if err != nil {
			return err
		}
		// A 200 with nothing in it is a download that did not arrive, and its hash is that of
		// nothing: fetch refuses a body shorter than its Content-Length, and a file generated
		// when asked for, as git.kernel.org's tarballs are, declares none.
		if n == 0 {
			return fmt.Errorf("%s answered with nothing: no file to pin", url)
		}
		sum = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("versions: %w", err)
	}
	return sum, nil
}

// releaseVersion is a release's tag as e spells a version: prefix taken off, for a repository
// whose releases are named prefix<version> (cli-1.4.2 beside a library's tags), and the v its tags
// have only when e's version has one, since a download's URL may add it. An image keeps what its
// tag says after the version - v2.15.0-alpine is a variant of the release v2.15.0, and the newest
// is the same variant of the next, not the image without it. A tag that does not start with prefix
// is no release of the kind the entry pins.
func releaseVersion(tag, prefix string, e versions.Entry) (string, error) {
	version, ok := strings.CutPrefix(tag, prefix)
	if !ok {
		return "", fmt.Errorf("versions: the newest release, %s, is not %s<version>", tag, prefix)
	}
	if !strings.HasPrefix(e.Version, "v") {
		version = strings.TrimPrefix(version, "v")
	}
	if m := variant.FindStringSubmatch(e.Version); m != nil && e.Kind == versions.Image {
		version += m[1]
	}
	return version, nil
}

// variant is what an image's tag says after its version: -alpine of v2.15.0-alpine, nothing of
// v2.15.0.
var variant = regexp.MustCompile(`^v?[0-9]+(?:\.[0-9]+)*(.*)$`)

// releaseRepo is the repository a github-release track's arg names, source's when it names none,
// and the prefix its releases' tags have.
func releaseRepo(e versions.Entry, arg string) (repo, prefix string) {
	repo, prefix, _ = strings.Cut(arg, " ")
	if repo == "" {
		repo = e.Source
	}
	return repo, prefix
}

func githubRelease(ctx context.Context, repo string) (string, error) {
	path, ok := strings.CutPrefix(repo, "https://github.com/")
	if !ok {
		return "", fmt.Errorf("versions: %s is not a GitHub repository", repo)
	}
	var release struct {
		Tag string `json:"tag_name"`
	}
	if err := getJSON(ctx, "https://api.github.com/repos/"+path+"/releases/latest", &release); err != nil {
		return "", err
	}
	return release.Tag, nil
}

// release is a tag that names a release and nothing else: v11.1.1, 1.47.4, v27. A -rc, a
// -pre or a WIP tag is not one, and neither is anything with a word in it.
var release = regexp.MustCompile(`^v?(\d+(?:\.\d+)*)$`)

// releaseTags is repo's release tags, highest first, spelled with a v only when the pin is:
// QEMU's tags are v11.1.1 and its tarball is qemu-11.1.1.
func releaseTags(ctx context.Context, repo string, withV bool) ([]string, error) {
	if repo == "" {
		return nil, errors.New("versions: a tags track names no repository")
	}
	out, err := run(ctx, "git", "ls-remote", "--tags", "--refs", repo)
	if err != nil {
		return nil, err
	}
	var found [][]int
	for line := range strings.Lines(out) {
		_, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
		m := release.FindStringSubmatch(strings.TrimPrefix(ref, "refs/tags/"))
		if m == nil {
			continue
		}
		n, err := numbers(m[1])
		if err != nil {
			return nil, fmt.Errorf("versions: %s's tag %s: %w", repo, ref, err)
		}
		found = append(found, n)
	}
	if found == nil {
		return nil, fmt.Errorf("versions: %s has no release tag", repo)
	}
	slices.SortFunc(found, func(a, b []int) int { return slices.Compare(b, a) })
	tags := make([]string, len(found))
	for i, n := range found {
		parts := make([]string, len(n))
		for j, x := range n {
			parts[j] = strconv.Itoa(x)
		}
		tags[i] = strings.Join(parts, ".")
		if withV {
			tags[i] = "v" + tags[i]
		}
	}
	return tags, nil
}

// newestPublished is the highest of tags, given highest first, whose download is there - and e's
// own version when none newer is.
//
// A tag is not a release. QEMU tagged v11.1.2 before download.qemu.org had its tarball
// (2026-09-28), so check called qemu behind and a bump to the newest failed on a 404. What a
// download entry builds from is the download, so that is what is asked.
//
// A pin can be what a release tag never is: spin-machine built QEMU 11.2.0-rc0. It is ordered by
// its numbers, and the release of those numbers is newer than it, since a tag with anything after
// its numbers is no release (releaseTags). A pin that starts with no number is not ordered at all,
// and is said to be so rather than called current.
func newestPublished(ctx context.Context, e versions.Entry, tags []string) (string, error) {
	current, before, ok := numbered(e.Version)
	if !ok {
		return "", fmt.Errorf("versions: %s's version %q is not numbers between dots, alone or with a -suffix after them: "+
			"the tags track cannot order it against a release", e.Name, e.Version)
	}
	for _, tag := range tags {
		n, err := numbers(strings.TrimPrefix(tag, "v"))
		if err != nil {
			return "", fmt.Errorf("versions: %s's tag %q: %w", e.Name, tag, err)
		}
		if c := slices.Compare(n, current); c < 0 || (c == 0 && !before) {
			break
		}
		c := e
		c.Version = tag
		ok, err := fetch.Exists(ctx, c.URL())
		if err != nil {
			return "", fmt.Errorf("versions: %w", err)
		}
		if ok {
			return tag, nil
		}
	}
	return e.Version, nil
}

// branchHead is the commit branch of repo is at: the newest of a download whose version is a
// commit, from a project whose releases do not carry the file (moby's check-config.sh).
func branchHead(ctx context.Context, repo, branch string) (string, error) {
	if repo == "" || branch == "" {
		return "", errors.New("versions: a commit track is `commit <repo> <branch>`")
	}
	out, err := run(ctx, "git", "ls-remote", repo, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	sha, _, _ := strings.Cut(out, "\t")
	if sha == "" {
		return "", fmt.Errorf("versions: %s has no branch %s", repo, branch)
	}
	return sha, nil
}

// pinLater is pinAt, refused with ErrBackwards for a version or a commit older than e's. The
// commits are asked only where the versions say neither way: higher numbers are a later release
// wherever its commit is, since a release branch does not hold main's.
func pinLater(ctx context.Context, v *versions.Versions, e versions.Entry, version string) (versions.Entry, []byte, error) {
	later, err := laterVersion(e, version)
	if err != nil {
		return versions.Entry{}, nil, err
	}
	moved, out, err := pinAt(ctx, v, e, version)
	if err != nil || later {
		return moved, out, err
	}
	if err := laterCommit(ctx, e, moved); err != nil {
		return versions.Entry{}, nil, err
	}
	return moved, out, nil
}

// laterVersion is whether version's numbers are higher than e's, and ErrBackwards when they are
// lower. Neither is said of two versions that are not both numbers, or whose numbers are the same.
func laterVersion(e versions.Entry, version string) (bool, error) {
	c, ordered := compare(version, e.Version)
	if ordered && c < 0 {
		return false, fmt.Errorf("versions: %s is at %s, and %s is older: %w (versions bump -back, or BACK=1 to the task, moves it there all the same)",
			e.Name, e.Version, version, ErrBackwards)
	}
	return ordered && c > 0, nil
}

// laterCommit is ErrBackwards when moved, a git entry of e's repository, is at a commit e's pin
// already holds, and an error when GitHub could not be asked: a bump that may be backwards is
// refused, not guessed.
func laterCommit(ctx context.Context, e, moved versions.Entry) error {
	if e.Kind != versions.Git || moved.Pin == e.Pin {
		return nil
	}
	held, err := holds(ctx, e.Source, e.Pin, moved.Pin)
	if err != nil {
		return fmt.Errorf("versions: %s: whether %s %s is behind the pin, %s, could not be asked: %w "+
			"(GITHUB_TOKEN or GH_TOKEN reads a private repository; versions bump -back, or BACK=1 to the task, moves it without asking)",
			e.Name, moved.Version, moved.Pin, e.Pin, err)
	}
	if held {
		return fmt.Errorf("versions: %s is at %s, which already holds %s %s: %w (versions bump -back, or BACK=1 to the task, moves it there all the same)",
			e.Name, e.Pin, moved.Version, moved.Pin, ErrBackwards)
	}
	return nil
}

// compare orders two versions by their numbers: below zero when a's are lower than b's. ordered
// is false when either starts with no number - a branch, a commit, a date - and the two are then
// not said to be in any order.
func compare(a, b string) (c int, ordered bool) {
	x, _, okA := numbered(a)
	y, _, okB := numbered(b)
	return slices.Compare(x, y), okA && okB
}

// holds is whether the commit from already holds the commit to - to is an ancestor of it - in the
// GitHub repository source, as GitHub's compare says: a bump has neither commit on this machine,
// and the API knows the history. Two commits on branches that parted hold neither the other, and
// are not called backwards. A repository that is not GitHub's is not asked, and holds nothing.
func holds(ctx context.Context, source, from, to string) (bool, error) {
	repo, ok := strings.CutPrefix(source, "https://github.com/")
	if !ok {
		return false, nil
	}
	var cmp struct {
		Status string `json:"status"`
	}
	if err := getJSON(ctx, "https://api.github.com/repos/"+strings.TrimSuffix(repo, ".git")+"/compare/"+from+"..."+to, &cmp); err != nil {
		return false, err
	}
	return cmp.Status == "behind", nil
}

// numbered is a version as the numbers it starts with, a leading v apart, and whether a -suffix
// follows them: 11.2.0-rc0 is 11.2.0 and more, as 1.27.4-bookworm is 1.27.4 and more. ok is false
// for what starts with no number or goes on in any other way: a branch, a commit, a date and time.
func numbered(version string) (n []int, suffixed, ok bool) {
	m := variant.FindStringSubmatch(version)
	if m == nil || (m[1] != "" && !strings.HasPrefix(m[1], "-")) {
		return nil, false, false
	}
	n, err := numbers(strings.TrimSuffix(strings.TrimPrefix(version, "v"), m[1]))
	return n, m[1] != "", err == nil
}

// numbers is a dotted version as numbers, so 11.10 comes after 11.9.
func numbers(version string) ([]int, error) {
	var out []int
	for f := range strings.SplitSeq(version, ".") {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// newestOnPage is the version of the first download page links to whose file's name is source's,
// {version} standing for the version: for a publisher that says what is newest nowhere but there.
func newestOnPage(ctx context.Context, page, source string) (string, error) {
	before, after, ok := strings.Cut(path.Base(source), "{version}")
	if !ok {
		return "", fmt.Errorf("versions: %s has no {version} in its file's name", source)
	}
	raw, err := fetch.Bytes(ctx, page, 16<<20)
	if err != nil {
		return "", fmt.Errorf("versions: %w", err)
	}
	link := regexp.MustCompile(regexp.QuoteMeta(before) + `([A-Za-z0-9._-]+)` + regexp.QuoteMeta(after))
	m := link.FindSubmatch(raw)
	if m == nil {
		return "", fmt.Errorf("versions: %s links to no %s", page, path.Base(source))
	}
	return string(m[1]), nil
}

// launchpadSource is the newest version of an Ubuntu source package, `<source> <series>
// <pockets>`, that any of the comma-separated pockets of that series publishes, without its epoch,
// which the archive's file names never carry. A stock image's apt reads Release, Updates and
// Security, so a fix is fetchable from whichever of them has it first; Proposed is read only when
// named. Launchpad's page of a source lists every pocket, -proposed first: a page track proposed
// systemd 262.2 from tenacious-proposed, and a build that reads the release pocket could not fetch
// it (spin-stack/machine#815).
func launchpadSource(ctx context.Context, arg string) (string, error) {
	f := strings.Fields(arg)
	if len(f) != 3 {
		return "", fmt.Errorf("versions: a launchpad track is `launchpad <source> <series> <pocket>[,<pocket>...]`, not %q", arg)
	}
	source, series, pockets := f[0], f[1], f[2]
	newest := ""
	for pocket := range strings.SplitSeq(pockets, ",") {
		q := url.Values{
			"ws.op":         {"getPublishedSources"},
			"source_name":   {source},
			"exact_match":   {"true"},
			"distro_series": {"https://api.launchpad.net/1.0/ubuntu/" + series},
			"pocket":        {pocket},
			"status":        {"Published"},
		}
		var published struct {
			Entries []struct {
				Version string `json:"source_package_version"`
			} `json:"entries"`
		}
		if err := getJSON(ctx, "https://api.launchpad.net/1.0/ubuntu/+archive/primary?"+q.Encode(), &published); err != nil {
			return "", err
		}
		for _, e := range published.Entries {
			if newest == "" || debianCompare(e.Version, newest) > 0 {
				newest = e.Version
			}
		}
	}
	if newest == "" {
		return "", fmt.Errorf("versions: Ubuntu %s publishes no %s in %s", series, source, pockets)
	}
	if _, noEpoch, ok := strings.Cut(newest, ":"); ok {
		newest = noEpoch
	}
	return newest, nil
}

// debianCompare orders two Debian versions as dpkg does, below zero when a is older: by epoch,
// then upstream version, then revision. As strings, 3.10 would sort before 3.8.
func debianCompare(a, b string) int {
	ea, ua, ra := debianParts(a)
	eb, ub, rb := debianParts(b)
	if c := cmp.Compare(ea, eb); c != 0 {
		return c
	}
	if c := debianPartCompare(ua, ub); c != 0 {
		return c
	}
	return debianPartCompare(ra, rb)
}

// debianParts splits [epoch:]upstream[-revision]; the revision is after the last hyphen, since
// an upstream version may hold hyphens of its own.
func debianParts(v string) (epoch int, upstream, revision string) {
	if e, rest, ok := strings.Cut(v, ":"); ok {
		epoch, _ = strconv.Atoi(e)
		v = rest
	}
	if i := strings.LastIndex(v, "-"); i >= 0 { // mutate-exempt: an upstream version starts with a digit, never a hyphen
		return epoch, v[:i], v[i+1:] // mutate-exempt: a revision is compared only after equal upstreams, so a prefix of theirs changes no order
	}
	return epoch, v, ""
}

// debianPartCompare is dpkg's verrevcmp: runs of non-digits compared by debianOrder, then runs of
// digits compared as numbers, in turn, to the end of both.
func debianPartCompare(a, b string) int {
	for a != "" || b != "" {
		for (a != "" && !isDigit(a[0])) || (b != "" && !isDigit(b[0])) {
			if c := cmp.Compare(debianOrder(a), debianOrder(b)); c != 0 {
				return c
			}
			a, b = a[1:], b[1:]
		}
		da, db := digitRun(a), digitRun(b)
		na, nb := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
		if c := cmp.Compare(len(na), len(nb)); c != 0 {
			return c
		}
		if c := strings.Compare(na, nb); c != 0 {
			return c
		}
		a, b = a[da:], b[db:]
	}
	return 0
}

// debianOrder is the weight of s's first character: ~ before the end of the string, so 1.0~rc1
// is older than 1.0, and letters before every other symbol, so 1.0a is older than 1.0+b.
func debianOrder(s string) int {
	switch {
	case s == "" || isDigit(s[0]):
		return 0 // mutate-exempt: only its place between ~ and the letters orders anything
	case s[0] == '~':
		return -1 // mutate-exempt: only its place below the end orders anything
	case 'a' <= s[0] && s[0] <= 'z' || 'A' <= s[0] && s[0] <= 'Z':
		return int(s[0])
	}
	return int(s[0]) + 256 // mutate-exempt: any offset past the letters orders the same
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

// digitRun is the length of the digits s starts with.
func digitRun(s string) int {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return i
}

var goTag = regexp.MustCompile(`^(\d+\.\d+(?:\.\d+)?)(.*)$`)

// newestGo is the newest stable Go, spelled as tag is: 1.27.1-trixie stays -trixie.
func newestGo(ctx context.Context, tag string) (string, error) {
	m := goTag.FindStringSubmatch(tag)
	if m == nil {
		return "", fmt.Errorf("versions: %q is not a Go image tag", tag)
	}
	var releases []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
	}
	if err := getJSON(ctx, "https://go.dev/dl/?mode=json", &releases); err != nil {
		return "", err
	}
	for _, r := range releases {
		if r.Stable {
			return strings.TrimPrefix(r.Version, "go") + m[2], nil
		}
	}
	return "", errors.New("versions: go.dev lists no stable Go")
}

// kernelRelease is one row of kernel.org's releases.json.
type kernelRelease struct {
	Version string `json:"version"`
	Moniker string `json:"moniker"`
}

func kernelReleases(ctx context.Context) ([]kernelRelease, error) {
	var doc struct {
		Releases []kernelRelease `json:"releases"`
	}
	if err := getJSON(ctx, "https://www.kernel.org/releases.json", &doc); err != nil {
		return nil, err
	}
	return doc.Releases, nil
}

// kernelSeries is the newest release of version's series: 7.3.1 for 7.3, and the series itself
// while its first tarball is all there is. A pin on a release candidate, 7.4-rc4, follows its
// series' candidates until the release, and the release's stable updates after it; a stable pin
// never moves to a candidate.
func kernelSeries(version string, releases []kernelRelease) (string, error) {
	major, rest, _ := strings.Cut(version, ".")
	minor, _, _ := strings.Cut(rest, ".")
	minor, _, rc := strings.Cut(minor, "-rc")
	if minor == "" {
		return "", fmt.Errorf("versions: %q is not a kernel release", version)
	}
	series := major + "." + minor
	for _, r := range releases {
		if r.Version == series || strings.HasPrefix(r.Version, series+".") {
			return r.Version, nil
		}
	}
	if rc {
		for _, r := range releases {
			if strings.HasPrefix(r.Version, series+"-rc") {
				return r.Version, nil
			}
		}
	}
	return "", fmt.Errorf("versions: kernel.org lists no %s.x: %w", series, errSeriesOver)
}

// Status is one entry as check finds it.
type Status struct {
	Entry  versions.Entry
	Newest string
	// Behind is a newer version, or the same one at another pin.
	Behind bool
	// Unread is an entry check could not place: its upstream did not answer - a private repository
	// asked without a token is a 404 - or answered with what cannot be ordered against the pin.
	// Note says which, and Behind says nothing: the entry may be behind.
	Unread bool
	Note   string
}

// Check is where each entry stands against its upstream. An image tracked by its digest, or a
// commit tracked by its branch, is behind when the name now points at something else; a download
// only when its version moves, since its pin is what that version was published as. An entry
// whose upstream could not be read is Unread, never "not behind": a caller that counts only
// Behind would call a file with no token up to date.
func Check(ctx context.Context, v *versions.Versions) []Status {
	var out []Status
	for _, e := range v.Entries {
		st := Status{Entry: e}
		_, with, _ := e.With()
		latest, err := newest(ctx, v, e)
		switch {
		case errors.Is(err, errFollows):
			st.Note = "follows " + strings.TrimPrefix(e.Track, "follows ") + ": " + e.Note
		case errors.Is(err, errSeriesOver):
			// kernel.org answered, and what it said is that the pin stays.
			st.Note = err.Error()
		case err != nil:
			st.Unread, st.Note = true, err.Error()
		default:
			st.Newest = latest
			// An entry with another is behind it either way: a bump moves it back.
			if c, ordered := compare(latest, e.Version); ordered && c < 0 && !with {
				st.Note = ahead(ctx, e, latest)
				break
			}
			st.Behind = latest != e.Version
			// A file pinned to a commit of a busy branch: the branch moves several times a day and
			// the file almost never. Behind is the file changing, not the commit.
			if st.Behind && e.Kind == versions.Download && strings.HasPrefix(e.Track, "commit ") {
				pin, err := resolve(ctx, e, latest)
				switch {
				case err != nil:
					st.Behind, st.Unread, st.Note = false, true, err.Error()
				case pin == e.Pin:
					st.Behind, st.Note = false, "the branch moved; the file did not"
				}
			}
			if !st.Behind && (e.Kind == versions.Image || e.Kind == versions.Git) {
				pin, err := resolve(ctx, e, latest)
				if err != nil {
					st.Unread, st.Note = true, err.Error()
				} else if pin != e.Pin {
					st.Behind, st.Note = true, e.Version+" is now "+pin
				}
			}
		}
		out = append(out, st)
	}
	return out
}

// ahead is the note of an entry pinned newer than its track's newest, which a bump does not move
// backwards. GitHub's latest is never a prerelease, and a release taken before it was withdrawn -
// made a prerelease - is what the consumer pinning it is told: leaving it is a person's downgrade.
func ahead(ctx context.Context, e versions.Entry, latest string) string {
	note := "pins " + e.Version + ", newer than the track's newest, " + latest
	kind, arg, _ := strings.Cut(e.Track, " ")
	if kind != "github-release" {
		return note + ": a prerelease, a draft or withdrawn"
	}
	repo, prefix := releaseRepo(e, arg)
	version := e.Version
	if m := variant.FindStringSubmatch(version); m != nil && e.Kind == versions.Image {
		version = strings.TrimSuffix(version, m[1])
	}
	// The tag has a v the pin may not: releaseVersion takes it off for a pin without one.
	tags := []string{prefix + version}
	if !strings.HasPrefix(version, "v") {
		tags = append(tags, prefix+"v"+version)
	}
	var err error
	for _, tag := range tags {
		var release struct {
			Prerelease bool `json:"prerelease"`
		}
		if err = getJSON(ctx, "https://api.github.com/repos/"+strings.TrimPrefix(repo, "https://github.com/")+"/releases/tags/"+url.PathEscape(tag), &release); err != nil {
			continue
		}
		if release.Prerelease {
			return note + ": " + tag + " is a prerelease, as a withdrawn release is; versions bump -back moves off it"
		}
		return note + ": " + tag + " is a release GitHub does not call its latest"
	}
	return note + ": " + tags[0] + " is a draft or no release: " + err.Error()
}
