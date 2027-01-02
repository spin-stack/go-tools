package mutate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// Hints keeps, for each edit a run saw refused, the test that refused it, so the next run asks
// that test first: alone, with the edit in, and then without it. A package whose every edit is
// refused that way is never measured (Cover), and an importer none is left to ask never runs
// unbroken: on a change of spin's workspace server those two were half a run's processes, the
// same on every push of a branch.
//
// A hint can only cost time. It names a test to try and how long to let it run, and nothing in
// the store is read as an answer: an edit is refused on a hint only where this run watched the
// test fail with the edit in and pass without it, in binaries this run built. A hint that is
// wrong, stale, unreadable or written by someone else is a test that passes, is gone or runs
// out of time, and the edit goes on to be asked as if there were no hint.
//
// That is why a hint's key is looser than a refusal's (Cache): where the edit is and what it
// is, not the bytes of everything its answer was read from. A second push of a branch changes
// those bytes and leaves most edits where they were. The key is the package and the file, from
// the module's root; the function the edit is in, or of SQL what its line starts with (lead);
// what the edit does; the text it is made in - the expression or the statement, or of SQL its
// line - and which of the edits alike in all that it is, in the order of the file. No line
// number, so code moved within its file keeps its hints. Plan makes no edit outside a function.
type Hints struct {
	dir string

	mu    sync.Mutex
	roots map[string]string
	stats HintStats
}

// HintStats is what a run's hints did.
type HintStats struct {
	// Refused are the edits a hinted test refused; Missed those whose hint did not, and were
	// asked as if they had none.
	Refused, Missed int
	// Took is how long the hinted tests ran in all, with the edit and without.
	Took time.Duration
	// Kept are the hints written for the next run.
	Kept int
	// Unreadable are the hints looked up that were no hint of this version for that edit, and
	// Unwritten those that could not be kept: each is a hint the next run does not have.
	Unreadable, Unwritten int
}

// OpenHints is the hints under dir, a cache's directory (OpenCache), beside its refusals.
func OpenHints(dir string) *Hints {
	return &Hints{dir: filepath.Join(dir, "hints"), roots: map[string]string{}}
}

// Stats is what the hints did so far; none where h is nil.
func (h *Hints) Stats() HintStats {
	if h == nil {
		return HintStats{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stats
}

// hintVersion is the form a hint is written in. One of another version is not read.
const hintVersion = 1

// hintKey is what a hint is kept under.
type hintKey struct {
	Package string `json:"package"`
	File    string `json:"file"`
	Func    string `json:"func"`
	Edit    string `json:"edit"`
	Text    string `json:"text"`
	Nth     int    `json:"nth"`
}

// hint is one file of the store: the test that refused the edit of Key, of the package
// ByPackage names as Importers does (./ and its directory from the module's root), and how long
// that test took alone with nothing broken, as last measured; 0 is not known. A field a later
// version adds is not read by this one.
type hint struct {
	Version   int           `json:"version"`
	Key       hintKey       `json:"key"`
	ByPackage string        `json:"by_package"`
	ByTest    string        `json:"by_test"`
	Alone     time.Duration `json:"alone_ns"`
}

// hintedTest is a top-level test's name and nothing more: it goes into a -test.run pattern.
var hintedTest = regexp.MustCompile(`^(?:Test|Fuzz|Example)[\pL\pN_]*$`)

// allowance is how long the hinted test may run: the multiple of its time alone every run of
// tests is allowed (Unbroken.allowance), and ceiling where that time is not known.
func (h hint) allowance(ceiling time.Duration) Allowance {
	a := Allowance{Run: ceiling, Each: map[string]time.Duration{}}
	if h.Alone <= 0 { // mutate-exempt: a time of a nanosecond is one no run measures; 0 is not known
		return a
	}
	each := slack*h.Alone + margin
	a.Each[h.ByTest] = each
	a.Run = each
	if ceiling > 0 { // mutate-exempt: a ceiling of a nanosecond is one nobody sets; 0 is none
		a.Run = min(each, ceiling)
	}
	return a
}

// key is what m's hint is kept under, and the package m is built into as Importers names it.
func (h *Hints) key(m Mutation) (hintKey, string, error) {
	dir, err := filepath.Abs(m.Package())
	if err != nil {
		return hintKey{}, "", err
	}
	h.mu.Lock()
	root, ok := h.roots[dir]
	h.mu.Unlock()
	if !ok {
		if root, err = moduleRoot(dir); err != nil {
			return hintKey{}, "", err
		}
		h.mu.Lock()
		h.roots[dir] = root
		h.mu.Unlock()
	}
	file, err := filepath.Abs(m.File)
	if err != nil { // mutate-exempt: Abs fails only when the working directory is gone, and dir's Abs above would first
		return hintKey{}, "", err
	}
	pkg, err := filepath.Rel(root, dir)
	if err != nil {
		return hintKey{}, "", err
	}
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return hintKey{}, "", err
	}
	pkg = filepath.ToSlash(pkg)
	return hintKey{Package: pkg, File: filepath.ToSlash(rel), Func: m.Func, Edit: m.What, Text: m.text, Nth: m.nth}, "./" + pkg, nil
}

func (h *Hints) path(key hintKey) string {
	// A struct of strings and an int always marshals.
	said, _ := json.Marshal(key)
	sum := sha256.Sum256(said)
	name := hex.EncodeToString(sum[:])
	return filepath.Join(h.dir, name[:2], name+".json") // mutate-exempt: the store's layout, written and read by this function alone
}

// of is the hint kept for m, and the package m is built into as Importers names it; false where
// there is none to try, a file that is no hint for m among them.
func (h *Hints) of(m Mutation) (hint, string, bool) {
	if h == nil {
		return hint{}, "", false
	}
	key, own, err := h.key(m)
	if err != nil {
		return hint{}, "", false
	}
	said, err := os.ReadFile(h.path(key))
	if err != nil {
		return hint{}, "", false
	}
	var kept hint
	if json.Unmarshal(said, &kept) != nil || kept.Version != hintVersion || kept.Key != key || !hintedTest.MatchString(kept.ByTest) {
		h.count(func(s *HintStats) { s.Unreadable++ })
		return hint{}, "", false
	}
	return kept, own, true
}

func (h *Hints) count(add func(*HintStats)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	add(&h.stats)
}

// tried counts one hint's runs: took in all, and whether they refused the edit.
func (h *Hints) tried(refused bool, took time.Duration) {
	h.count(func(s *HintStats) {
		s.Took += took
		if refused {
			s.Refused++
		} else {
			s.Missed++
		}
	})
}

// keep writes who refused m: test, of the package pkg names as Importers does, or of m's own
// where pkg is empty, which took alone with nothing broken. A refusal that names no test keeps
// nothing. What cannot be written is counted, and fails nothing: the run has its answers.
func (h *Hints) keep(m Mutation, pkg, test string, alone time.Duration) {
	if h == nil || !hintedTest.MatchString(test) {
		return
	}
	err := h.write(m, pkg, test, alone)
	h.count(func(s *HintStats) {
		if err != nil {
			s.Unwritten++
		} else {
			s.Kept++
		}
	})
}

func (h *Hints) write(m Mutation, pkg, test string, alone time.Duration) error {
	key, own, err := h.key(m)
	if err != nil {
		return err
	}
	if pkg == "" {
		pkg = own
	}
	said, err := json.Marshal(hint{Version: hintVersion, Key: key, ByPackage: pkg, ByTest: test, Alone: alone})
	if err != nil {
		return err
	}
	path := h.path(key)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("mutate: the hints: %w", err)
	}
	// Whole or not at all: a run stopped while it wrote leaves the hint that was there.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hint-")
	if err != nil {
		return fmt.Errorf("mutate: the hints: %w", err)
	}
	_, err = tmp.Write(append(said, '\n'))
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("mutate: the hints: %w", err)
	}
	return nil
}
