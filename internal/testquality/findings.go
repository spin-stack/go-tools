package testquality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis/unitchecker"
)

// Finding is one test the Analyzer flagged, in a package of a module.
type Finding struct {
	Package string // import path without the external test package's _test suffix
	Test    string
	Pos     token.Position
	Message string
}

// Key is what an allowlist line names. It omits the line number, which would break on every
// edit above a test, and the package is the one a person writes.
func (f Finding) Key() string { return f.Package + ":" + f.Test }

// tests names the build tags used for tests in other lanes.
const tests = "integration,e2e"

const vetWorker = "GO_TOOLS_TESTQUALITY_VET_WORKER"

// VetWorker handles invocations from the Go driver. A normal invocation continues to the CLI.
func VetWorker() {
	if os.Getenv(vetWorker) == "1" {
		unitchecker.Main(Analyzer)
	}
}

// Findings runs the Analyzer over the named packages and their tests. The Go driver runs each
// analysis in a separate process and caches its JSON output, including diagnostics, in GOCACHE.
func Findings(ctx context.Context, patterns ...string) ([]Finding, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Bound concurrent type checkers even on large CI runners. The cached positions include
	// source paths, so keep the source directory in Go's build key.
	jobs := strconv.Itoa(vetJobs())
	args := []string{"vet", "-p=" + jobs, "-vettool=" + exe, "-json", "-trimpath=false", "-tags=" + tests}
	cmd := exec.CommandContext(ctx, "go", append(args, patterns...)...)
	cmd.Env = append(cmd.Environ(), vetWorker+"=1")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("go vet: %w\n%s", err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("go vet: %w", err)
	}
	return readFindings(bytes.NewReader(out))
}

func vetJobs() int { return min(4, runtime.GOMAXPROCS(0)) }

type diagnostic struct {
	Position string `json:"posn"`
	Message  string `json:"message"`
}

func readFindings(r io.Reader) ([]Finding, error) {
	dec := json.NewDecoder(r)
	var findings []Finding
	for {
		var tree map[string]map[string]json.RawMessage
		if err := dec.Decode(&tree); err != nil {
			if errors.Is(err, io.EOF) {
				return findings, nil
			}
			return nil, fmt.Errorf("reading go vet output: %w", err)
		}
		for pkg, analyzers := range tree {
			raw, ok := analyzers[Analyzer.Name]
			if !ok {
				continue
			}
			var ds []diagnostic
			if err := json.Unmarshal(raw, &ds); err != nil {
				return nil, fmt.Errorf("%s: testquality: %s", pkg, raw)
			}
			for _, d := range ds {
				pos, err := parsePosition(d.Position)
				if err != nil {
					return nil, err
				}
				test, _, _ := strings.Cut(d.Message, " ")
				findings = append(findings, Finding{
					Package: strings.TrimSuffix(pkg, "_test"),
					Test:    test,
					Pos:     pos,
					Message: d.Message,
				})
			}
		}
	}
}

func parsePosition(s string) (token.Position, error) {
	file, last, ok := cutLastColon(s)
	if !ok {
		return token.Position{}, fmt.Errorf("invalid go vet position %q", s)
	}
	pos := token.Position{Filename: file, Line: last}
	if file, line, ok := cutLastColon(file); ok {
		pos = token.Position{Filename: file, Line: line, Column: last}
	}
	return pos, nil
}

func cutLastColon(s string) (string, int, bool) {
	i := strings.LastIndexByte(s, ':')
	if i == -1 {
		return s, i, false
	}
	n, err := strconv.Atoi(s[i+1:])
	return s[:i], n, err == nil
}
