// Command notices writes an archive's THIRD_PARTY_NOTICES: the license, and the NOTICE an Apache
// module ships beside it, of everything compiled into the commands in it. The MIT, BSD and Apache
// licenses ask that these go with every copy, a binary one too.
//
//	go-licenses report --template internal/release/notices.tmpl ./cmd/... |
//	    go run ./internal/release/cmd/notices -go "$(go env GOVERSION)" -goroot "$(go env GOROOT)" \
//	    -named internal/release/licenses.txt -modcache "$(go env GOMODCACHE)"
//
// The modules are go-licenses' lines; the Go standard library and runtime, which go-licenses
// leaves out and every binary carries, are GOROOT's LICENSE and PATENTS. A module whose license
// go-licenses cannot name is carried only if -named names it: its own file, from the module cache
// at the version built, under the license the list says.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	modpath "golang.org/x/mod/module"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil { // mutate-exempt: the process's own arguments; run is what the tests drive
		fmt.Fprintln(os.Stderr, "notices:", err) //nolint:errcheck // the exit status says it
		os.Exit(1)                               // mutate-exempt: any status but 0 fails the step; run is what the tests drive
	}
}

const header = `The license and copyright notices of the third-party software compiled into the commands in
this archive, as each ships them. The commands themselves are under the Apache License 2.0
(https://github.com/spin-stack/go-tools/blob/main/LICENSE).
`

// module is one go-licenses library: the classifier may name more than one license in its file,
// and go-licenses gives it a line for each.
type module struct {
	name, version, file string
	licenses            []string
}

func run(args []string, r io.Reader, w io.Writer) error {
	fs := flag.NewFlagSet("notices", flag.ContinueOnError)
	goVersion := fs.String("go", "", "the Go the commands were built with (go env GOVERSION)")
	goroot := fs.String("goroot", "", "its GOROOT (go env GOROOT)")
	namedFile := fs.String("named", "", "the modules whose license go-licenses cannot name, each with the one it is under")
	modcache := fs.String("modcache", "", "where their files are (go env GOMODCACHE)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *goVersion == "" || *goroot == "" || fs.NArg() != 0 || (*namedFile == "") != (*modcache == "") {
		return errors.New("notices -go <version> -goroot <dir> [-named <file> -modcache <dir>] < go-licenses report")
	}
	list, err := readNamed(*namedFile)
	if err != nil {
		return err
	}
	mods, err := parse(r, list, *modcache)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(header)
	goLicense, err := read(filepath.Join(*goroot, "LICENSE"), filepath.Join(*goroot, "PATENTS"))
	if err != nil {
		return err
	}
	entry(&b, "Go standard library and runtime "+*goVersion+" (BSD-3-Clause)", goLicense)
	for _, m := range mods {
		texts, err := read(append([]string{m.file}, notices(filepath.Dir(m.file))...)...)
		if err != nil {
			return fmt.Errorf("%s: %w", m.name, err)
		}
		entry(&b, fmt.Sprintf("%s %s (%s)", m.name, m.version, strings.Join(m.licenses, ", ")), texts)
	}
	_, err = io.WriteString(w, b.String())
	return err
}

// parse is go-licenses' lines as modules, sorted by name. A module whose license go-licenses could
// not find or name, and list does not name, is an error: it is one this archive could not carry the
// notice of.
func parse(r io.Reader, list map[string]named, modcache string) ([]module, error) {
	byName := map[string]*module{}
	s := bufio.NewScanner(r)
	for s.Scan() {
		if s.Text() == "" {
			continue
		}
		f := strings.Split(s.Text(), "\t")
		if len(f) != 4 {
			return nil, fmt.Errorf("not name, version, license and file: %q", s.Text())
		}
		if f[2] == "Unknown" || f[3] == "Unknown" || f[3] == "" {
			mod, n, ok := owner(f[0], list)
			if !ok {
				return nil, fmt.Errorf("%s: go-licenses found no license it can name", f[0])
			}
			dir, err := moduleDir(modcache, mod, f[1])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f[0], err)
			}
			f = []string{mod, f[1], n.license, filepath.Join(dir, n.file)}
		}
		m := byName[f[0]]
		if m == nil {
			m = &module{name: f[0], version: f[1], file: f[3]}
			byName[f[0]] = m
		}
		if !slices.Contains(m.licenses, f[2]) {
			m.licenses = append(m.licenses, f[2])
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	mods := make([]module, 0, len(byName))
	for _, m := range byName {
		mods = append(mods, *m)
	}
	slices.SortFunc(mods, func(a, b module) int { return strings.Compare(a.name, b.name) })
	return mods, nil
}

// named is a module go-licenses finds no license it can name in, as -named lists it: the license
// its file is, and that file's path in the module. Apache-2.0's short notice is such a file: the
// classifier knows the license's text, not the notice that points to it.
type named struct{ license, file string }

// readNamed is the -named list, path: `<module> <SPDX id> <file in the module>  # why` a line.
func readNamed(path string) (map[string]named, error) {
	list := map[string]named{}
	if path == "" {
		return list, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // the release's own list, which the Taskfile names
	if err != nil {
		return nil, err
	}
	for i, line := range strings.Split(string(data), "\n") {
		text, _, _ := strings.Cut(line, "#")
		f := strings.Fields(text)
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			return nil, fmt.Errorf("%s:%d: not a module, its license and its file: %q", path, i+1, line)
		}
		list[f[0]] = named{license: f[1], file: f[2]}
	}
	return list, nil
}

// owner is the module in list that pkg is, or is a package of: the innermost, if modules nest.
func owner(pkg string, list map[string]named) (string, named, bool) {
	for p := pkg; p != "."; p = path.Dir(p) {
		if n, ok := list[p]; ok {
			return p, n, true
		}
	}
	return "", named{}, false
}

// moduleDir is where the module cache holds mod at version.
func moduleDir(modcache, mod, version string) (string, error) {
	p, err := modpath.EscapePath(mod)
	if err != nil {
		return "", err
	}
	v, err := modpath.EscapeVersion(version)
	if err != nil {
		return "", err
	}
	return filepath.Join(modcache, p+"@"+v), nil
}

// notices is the NOTICE files in dir, the directory a module's license is in: what Apache-2.0's
// section 4(d) asks a redistribution to carry along with the license.
func notices(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil // the license read beside it says what is wrong with dir
	}
	var out []string
	for _, e := range entries {
		switch strings.ToLower(e.Name()) {
		case "notice", "notice.txt", "notice.md":
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func read(files ...string) (string, error) {
	var b strings.Builder
	for i, f := range files {
		data, err := os.ReadFile(f) //nolint:gosec // a license file go-licenses named, or GOROOT's
		if err != nil {
			return "", err
		}
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(strings.TrimRight(string(data), "\n") + "\n")
	}
	return b.String(), nil
}

func entry(b *strings.Builder, title, text string) {
	rule := strings.Repeat("=", 80)
	fmt.Fprintf(b, "\n%s\n%s\n%s\n\n%s", rule, title, rule, text)
}
