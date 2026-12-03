//go:build linux

package mutate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// asRun makes this test's run of itself the mutate run that starts a test process and dies; its
// value is the file it writes the test process's pid to.
const asRun = "MUTATE_TEST_AS_RUN"

// runExits makes that run exit once its test process runs, rather than wait to be killed.
const runExits = "MUTATE_TEST_RUN_EXITS"

// A test process ends with the run that started it, however the run ends: a run SIGKILLed cancels
// nothing, and a mutant that hangs, under -test.timeout=0, ran orphaned for six days. A run that
// exits cancels nothing either, and unlike a killed one it writes its coverage, which is how
// mutate sees this test reach what it holds. Both ways a test process is held: measured from
// /proc, and in a cgroup systemd delegated.
func TestATestProcessEndsWithItsRun(t *testing.T) {
	if pidFile := os.Getenv(asRun); pidFile != "" {
		beTheRun(t, pidFile)
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := []string{self, "-test.run=^" + t.Name() + "$", "-test.count=1"}
	scope := []string{"systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", "Delegate=yes"}
	for _, held := range []struct {
		name    string
		argv    []string
		inScope bool
	}{
		{name: "measured from /proc", argv: run},
		{name: "in a delegated cgroup", argv: append(scope, run...), inScope: true},
	} {
		for _, exits := range []bool{false, true} {
			name := held.name + ", the run killed with SIGKILL"
			if exits {
				name = held.name + ", the run exited"
			}
			t.Run(name, func(t *testing.T) {
				if held.inScope {
					if err := exec.Command("systemd-run", "--user", "--scope", "--quiet", "true").Run(); err != nil {
						t.Skipf("no systemd user manager to delegate a scope: %v", err)
					}
				}
				pidFile := filepath.Join(t.TempDir(), "test-process")
				parent := exec.Command(held.argv[0], held.argv[1:]...) //nolint:gosec // this test binary, run again
				parent.Env = append(os.Environ(), asRun+"="+pidFile)
				if held.inScope {
					parent.Env = append(parent.Env, inScope+"=1")
				}
				if exits {
					parent.Env = append(parent.Env, runExits+"=1")
				}
				var said bytes.Buffer
				parent.Stdout, parent.Stderr = &said, &said
				if err := parent.Start(); err != nil {
					t.Fatal(err)
				}
				child := pidIn(t, pidFile, parent, &said)
				if !exits {
					_ = parent.Process.Kill()
				}
				_ = parent.Wait()
				for deadline := time.Now().Add(5 * time.Second); alive(child); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						if p, err := os.FindProcess(child); err == nil {
							_ = p.Kill()
						}
						t.Fatalf("test process %d outlived its run", child)
					}
				}
			})
		}
	}
}

// Nothing a test process started outlives it once it ends, on its own or cancelled at its
// allowance: not a process orphaned out of its tree, nor one in a session and process group of
// its own, as a test's own commands are when it runs them through bounded.
func TestNothingATestProcessStartedOutlivesIt(t *testing.T) {
	t.Cleanup(func() { testCgroup = "" })
	testCgroup = ""
	for _, cancelled := range []bool{false, true} {
		name := "ended on its own"
		if cancelled {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "grandchild")
			script := `setsid sh -c 'sleep 300 & echo $! > "$0"' "$0"`
			if cancelled {
				script += "; sleep 300"
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, _, err := bounded("a test", exec.CommandContext(ctx, "sh", "-c", script, pidFile), nil) //nolint:gosec // a file of this test
				done <- err
			}()
			var grandchild int
			for deadline := time.Now().Add(10 * time.Second); grandchild == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the test process never started its grandchild")
				}
				raw, _ := os.ReadFile(pidFile)
				grandchild, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			}
			t.Cleanup(func() {
				if p, err := os.FindProcess(grandchild); err == nil {
					_ = p.Kill()
				}
			})
			if cancelled {
				cancel()
			}
			<-done
			for deadline := time.Now().Add(5 * time.Second); alive(grandchild); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("process %d, which the test process started, outlived it", grandchild)
				}
			}
		})
	}
}

// beTheRun starts a test process that hangs, as a mutant does, writes its pid to pidFile, and dies.
func beTheRun(t *testing.T, pidFile string) {
	t.Helper()
	if os.Getenv(inScope) != "" {
		if dir, err := Confine(t.Context()); err != nil || dir == "" {
			t.Fatalf("a delegated scope was taken as %q, %v", dir, err)
		}
	}
	started := pidFile + ".started"
	ended := make(chan string, 1)
	go func() {
		out, _, err := bounded("a test", exec.CommandContext(t.Context(), "sh", "-c", `echo $$ > "$0"; exec sleep 300`, started), nil) //nolint:gosec // a file of the test that started this run
		ended <- fmt.Sprintf("%v\n%s", err, out)
	}()
	for _, err := os.Stat(started); err != nil; _, err = os.Stat(started) {
		select {
		case said := <-ended:
			t.Fatalf("the test process ended before its run did: %s", said)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.Rename(started, pidFile); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(runExits) != "" {
		os.Exit(0)
	}
	t.Fatalf("the test process ended before its run did: %s", <-ended)
}

// pidIn is the pid the run writes to file once its test process runs.
func pidIn(t *testing.T, file string, parent *exec.Cmd, said *bytes.Buffer) int {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		raw, _ := os.ReadFile(file)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			return pid
		}
		if time.Now().After(deadline) {
			_ = parent.Process.Kill()
			_ = parent.Wait()
			t.Fatalf("the run never started its test process:\n%s", said)
		}
	}
}

// alive is whether pid is a process that has not exited: a zombie has, and is only not yet
// reaped by whoever took it over.
func alive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z"
}
