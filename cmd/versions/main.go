// Command versions reads and moves what versions.yaml pins: it hands the Dockerfiles their
// build arguments, tells the Taskfiles a version or an image's reference, says what is behind,
// fetches a download as the bytes it pins, and rewrites one entry for a bump.
//
// A repository runs it as a Go tool (`tool github.com/spin-stack/go-tools/cmd/versions` in its
// go.mod, `go tool versions ...`): at build time, from a checkout, at the version its go.mod
// pins, and not linked into anything it ships.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spin-stack/go-tools/internal/interrupt"
	"github.com/spin-stack/go-tools/versions"
	"github.com/spin-stack/go-tools/versions/upstream"
)

func main() {
	ctx := interrupt.Context()
	err := run(ctx, os.Args[1:])              // mutate-exempt: the process's own arguments; run is what the tests drive
	if msg, code := failure(err); code != 0 { // mutate-exempt: the process's exit; failure is what the tests drive
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(code)
	}
}

// failure is what a command that failed says and the status it exits with: nothing and 0 for one
// that did not, and for a help that was asked for.
func failure(err error) (string, int) {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return "", 0
	}
	// The package names itself in its errors already; this names the rest.
	msg := err.Error()
	if !strings.HasPrefix(msg, "versions: ") {
		msg = "versions: " + msg
	}
	return msg, status(err)
}

// unread is check's failure when it could not read a row: another exit status than a row behind,
// so that what a script reads as "nothing to bump" is never a file it was not shown.
type unread struct{ error }

// status is the exit status of a failure: 2 for rows check could not read, 1 for any other, a
// row behind among them - as diff answers 1 for a difference and 2 for a file it could not read.
func status(err error) int {
	if errors.As(err, &unread{}) {
		return 2
	}
	return 1
}

const usage = `versions - what versions.yaml pins

Usage:
  versions args    <name>...          the --build-arg flags a Dockerfile takes the entries as
  versions env     <name>...          the same as KEY=value lines, for a shell to read
  versions version <name>             one entry's version
  versions ref     <name>             an image's reference, by its digest
  versions url     <name>             a download's URL, at its version
  versions fetch   <name> <dir>       a download in dir, only as the bytes it pins, and its path
  versions newer   <name> <version>   <version> when it is newer than the pin, nothing when not
  versions check                      what is behind its upstream; exits 1 when anything is,
                                      and 2 when an entry could not be read, which may be
                                      behind (-task: its last line names the task that
                                      moves one, for a run through the common tasks)
  versions check   -org <org> [owner/name]...
                                      the same for every repository of a GitHub organization,
                                      and for the ones named, each read at its default branch
                                      (GITHUB_TOKEN, GH_TOKEN or gh's login): also which
                                      entries' newest is older than the pin, the open pull
                                      requests that move a pin already, and a go.mod whose
                                      go-tools is behind
  versions bump    <name> [version]   pin an entry at a version, the newest by default, and
                                      every entry tracked with it at the same; never at an
                                      older version or commit than the pin's, unless -back,
                                      and not an entry whose bump: names another command,
                                      unless -by says this is that command running it
  versions refresh <name>...          bump each to its newest, a commit each, and say what moved
                                      and what is a new major, left for a person;
                                      -propose pushes them as refresh/<label>-<sum> and opens
                                      the pull request (GH_TOKEN or GITHUB_TOKEN), once per set,
                                      closing the open one it supersedes (-label, -base);
                                      -by as for bump

Every command takes -file, versions.yaml by default. Nothing is built by a bump: each entry's
note says what it is checked with afterwards.
`

func run(ctx context.Context, argv []string) error {
	if len(argv) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command given")
	}
	cmd, argv := argv[0], argv[1:]
	if cmd == "-h" || cmd == "--help" || cmd == "help" {
		fmt.Print(usage)
		return nil
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("file", versions.File, "the versions.yaml to read")
	propose := fs.Bool("propose", false, "refresh: open a pull request of what moved")
	label := fs.String("label", "versions", "refresh: the name of the branches it proposes")
	base := fs.String("base", "main", "refresh: the branch the pull request is into")
	byTask := fs.Bool("task", false, "check: name the common task that moves an entry, as a repository runs it")
	org := fs.String("org", "", "check: every repository of this GitHub organization, and not -file")
	back := fs.Bool("back", false, "bump: move the pin to an older version or commit too")
	by := fs.String("by", "", "bump, refresh: the `command` that runs this one, as the entries it moves name it in bump:")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(usage)
		}
		return fmt.Errorf("%s: %w", cmd, err)
	}
	names := fs.Args()
	if cmd == "check" && *org != "" {
		return checkOrg(ctx, os.Stdout, *org, names, *byTask)
	}
	v, err := versions.Load(*file)
	if err != nil {
		return err
	}

	switch cmd {
	case "args", "env":
		return args(os.Stdout, v, cmd, names)
	case "version", "ref", "url":
		return one(os.Stdout, v, cmd, names)
	case "fetch":
		return fetch(ctx, os.Stdout, v, names)
	case "newer":
		return newer(os.Stdout, v, names)
	case "check":
		if len(names) != 0 {
			return errors.New("check: takes no names; it checks every entry")
		}
		return check(os.Stdout, upstream.Check(ctx, v), *byTask)
	case "bump":
		return bump(ctx, v, *file, names, *back, *by)
	case "refresh":
		r := refresher{file: *file, by: *by, git: runGit, label: *label, base: *base, out: os.Stdout, now: time.Now()}
		return refresh(ctx, r, *propose, names)
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// args hands entries over: the flags of a docker build, or for env a line each.
func args(w io.Writer, v *versions.Versions, cmd string, names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("%s: name at least one entry", cmd)
	}
	prefix, sep := "--build-arg ", " "
	if cmd == "env" {
		prefix, sep = "", "\n"
	}
	pins, err := pins(v, names, prefix)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, strings.Join(pins, sep))
	return err
}

// one says one entry's version, an image's reference, or a download's URL.
func one(w io.Writer, v *versions.Versions, cmd string, names []string) error {
	if len(names) != 1 {
		return fmt.Errorf("%s: name one entry", cmd)
	}
	e, err := v.Get(names[0])
	if err != nil {
		return err
	}
	var out string
	switch {
	case cmd == "version":
		out = e.Version
	case cmd == "url" && e.Kind == versions.Download:
		out = e.URL()
	case cmd == "ref" && e.Kind == versions.Image:
		out = e.Ref()
	default:
		return fmt.Errorf("%s: %s is a %s", cmd, e.Name, e.Kind)
	}
	_, err = fmt.Fprintln(w, out)
	return err
}

// fetch puts an entry's download in a directory, only as the bytes it pins, and prints its path.
func fetch(ctx context.Context, w io.Writer, v *versions.Versions, names []string) error {
	if len(names) != 2 {
		return errors.New("fetch: <name> <dir>")
	}
	e, err := v.Get(names[0])
	if err != nil {
		return err
	}
	file, err := upstream.PinnedFile(ctx, e, names[1])
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, file)
	return err
}

// newer prints the version given when it is newer than the entry's, and nothing when it is not:
// what a workflow told of a release asks before proposing a bump, so one told twice, or of an
// old release, proposes nothing (spin's machine.yml). A version not of the entry's form is an
// error, not an old version.
func newer(w io.Writer, v *versions.Versions, names []string) error {
	if len(names) != 2 {
		return errors.New("newer: <name> <version>")
	}
	e, err := v.Get(names[0])
	if err != nil {
		return err
	}
	is, err := e.Newer(names[1])
	if err != nil || !is {
		return err
	}
	_, err = fmt.Fprintln(w, names[1])
	return err
}

// bump pins an entry at a version, the newest by default, and writes the file. back is a person
// saying the version is older than the pin and meant: without it that is refused. by is the
// command that runs this one, when one does (anothers).
func bump(ctx context.Context, v *versions.Versions, file string, names []string, back bool, by string) error {
	if len(names) < 1 || len(names) > 2 {
		return errors.New("bump: <name> [version]")
	}
	version := ""
	if len(names) == 2 {
		version = names[1]
	}
	was, err := v.Get(names[0])
	if err != nil {
		return err
	}
	if err := anothers(was, by); err != nil {
		return err
	}
	to := upstream.Bump
	if back {
		to = upstream.BumpBackwards
	}
	_, out, err := to(ctx, v, was.Name, version)
	if err != nil {
		return err
	}
	if err := os.WriteFile(file, out, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", file, err)
	}
	// The entry named and every entry with it: what a commit of the bump moves.
	bumped, err := versions.Parse(out)
	if err != nil { // mutate-exempt: out is what Bump read back whole
		return err
	}
	for i, e := range bumped.Entries {
		if old := v.Entries[i]; e.Name == was.Name || e.Version != old.Version || e.Pin != old.Pin {
			fmt.Printf("%s: %s %s -> %s %s\n", e.Name, old.Version, old.Pin, e.Version, e.Pin)
		}
	}
	return nil
}

// anothers refuses an entry whose file says another command moves it, and names the command:
// what that command checks, waits for or writes besides the pin is not something this one does.
//
// by is who runs this command, as -by says it. The command an entry names is often built on this
// one - spin-machine's `spin-machine-dev bump` runs `go tool versions bump`, and its scheduled
// refresh `versions refresh` - and would be refused by the field that names it. So it says who it
// is, in the words the entry uses, and an entry that names those words is moved. A person or the
// common task says nothing and is refused; one that types another command's name has read the
// refusal and overruled it, which the field is not there to stop.
func anothers(e versions.Entry, by string) error {
	if e.Bump == "" || e.Bump == by {
		return nil
	}
	as := ""
	if by != "" {
		as = fmt.Sprintf(", which -by says is `%s`", by)
	}
	return fmt.Errorf("versions: %s is moved by `%s`, as its entry says (bump:), and not by this command%s: "+
		"that one knows what a bump of %s needs", e.Name, e.Bump, as, e.Name)
}

// pins is each KEY=value the entries named are handed over as, after prefix, sorted: the same
// entries are the same command line, which is what a comparison of two of them relies on.
func pins(v *versions.Versions, names []string, prefix string) ([]string, error) {
	var out []string
	for _, n := range names {
		e, err := v.Get(n)
		if err != nil {
			return nil, err
		}
		for k, val := range e.Args() {
			out = append(out, prefix+k+"="+val)
		}
	}
	slices.Sort(out)
	return out, nil
}

// check prints where each entry stands and fails when one is behind, or could not be read.
func check(w io.Writer, rows []upstream.Status, byTask bool) error {
	if err := table(w, rows); err != nil {
		return err
	}
	return count(rows).verdict(byTask)
}

// table prints a row for each entry.
func table(w io.Writer, rows []upstream.Status) error {
	// mutate-exempt: of the three zeros, a minimum width of one is under every cell's, a tab's width is unused where the padding is spaces, and the flag that edit sets reads HTML entities, which no row has
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "NAME\tPINNED\tNEWEST\t")
	for _, st := range rows {
		mark := ""
		switch {
		case st.Unread:
			mark = "not read:"
		case st.Behind:
			mark = "behind"
		}
		note := st.Note
		if st.Entry.Bump != "" {
			note = strings.TrimSpace("moved by `" + st.Entry.Bump + "` " + note)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s %s\n", st.Entry.Name, st.Entry.Version, st.Newest, mark, note)
	}
	return tw.Flush()
}

// tally is how many rows check could not read and how many it could, how many of those are behind,
// and how many of the ones behind name a command of their own.
type tally struct{ unread, read, behind, named int }

func count(rows []upstream.Status) (n tally) {
	for _, st := range rows {
		if st.Unread {
			n.unread++
			continue
		}
		n.read++
		if st.Behind {
			n.behind++
			if st.Entry.Bump != "" {
				n.named++
			}
		}
	}
	return n
}

// verdict is check's failure, nil when every row was read and none is behind. What is behind and
// what was not read are counted apart and fail apart: a row not read - a private upstream asked
// without a token answers 404 - may be behind, so a count of what is behind says "of those read"
// beside it. It names the command that moves an entry as the person who ran this would type it: the
// task every repository has when byTask says that is what ran it, and this command otherwise - and
// neither when every row behind names a command of its own, which is the only one that moves it.
func (n tally) verdict(byTask bool) error {
	switch {
	case n.unread > 0:
		return unread{fmt.Errorf("%d not read, and %d behind of the %d that were: a row not read may be behind, and says why "+
			"(GITHUB_TOKEN or GH_TOKEN reads a private repository, and more than sixty requests an hour)", n.unread, n.behind, n.read)}
	case n.behind > 0:
		bump := "versions bump <name>"
		if byTask {
			bump = "task bump NAME=<name>"
		}
		switch n.named {
		case 0:
			return fmt.Errorf("%d behind; %s moves one", n.behind, bump)
		case n.behind:
			return fmt.Errorf("%d behind; the command its row names moves each, and %s moves none of them", n.behind, bump)
		}
		return fmt.Errorf("%d behind; %s moves one, and the command a row names moves that one", n.behind, bump)
	}
	return nil
}
