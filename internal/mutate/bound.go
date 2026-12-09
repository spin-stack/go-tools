package mutate

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// memLimit is how many bytes a test process and every process it started may hold between them;
// 0 is no bound. -test.timeout bounds a test's time and nothing its memory: an edit that flips the
// only exit of a loop that appends allocates gigabytes a second, and before its minute is out it
// has the machine, and a CI runner's job with it.
var memLimit int64

// memPoll is how often the processes are measured: at the gigabyte a second such a loop takes,
// what one passes its bound by before it is stopped.
const memPoll = 100 * time.Millisecond

// available is the memory this run may take: what the machine has free, and no more than any
// cgroup above this process has left under its memory.max. spin's gate-scope.sh holds its slice to
// 80% of the machine, and a share of the machine's free memory gave the jobs together more than
// the slice has, so the kernel killed inside the slice - mutate itself, or a build - before any
// job reached its bound. 0 where there is no /proc to read, which bounds nothing.
func available() int64 {
	meminfo, _ := os.ReadFile("/proc/meminfo")
	free := memAvailable(meminfo)
	self, _ := os.ReadFile("/proc/self/cgroup")
	if left, ok := cgroupLeft("/sys/fs/cgroup", self); ok {
		free = min(free, left)
	}
	return free
}

// cgroupLeft is the least any cgroup from this process's, as self (a /proc/self/cgroup) names it,
// up to root has left under its memory.max; false where none has one, or self is not cgroup v2's:
// a hybrid's lines name no directory there.
func cgroupLeft(root string, self []byte) (int64, bool) {
	path, ok := strings.CutPrefix(strings.TrimSpace(string(self)), "0::")
	if !ok {
		return 0, false
	}
	var least int64
	found := false
	for dir := filepath.Join(root, path); strings.HasPrefix(dir, root); dir = filepath.Dir(dir) {
		limit, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err == nil {
			maxBytes, maxErr := strconv.ParseInt(strings.TrimSpace(string(limit)), 10, 64)
			current, curErr := os.ReadFile(filepath.Join(dir, "memory.current"))
			used, usedErr := strconv.ParseInt(strings.TrimSpace(string(current)), 10, 64)
			// "max" is no limit; a current that cannot be read is no measure of what is left.
			if maxErr == nil && curErr == nil && usedErr == nil && (!found || maxBytes-used < least) {
				least, found = max(maxBytes-used, 0), true
			}
		}
		if dir == root {
			break
		}
	}
	return least, found
}

// memAvailable is the MemAvailable line of a /proc/meminfo, in bytes; 0 where it has none.
func memAvailable(meminfo []byte) int64 {
	for line := range strings.Lines(string(meminfo)) {
		// MemAvailable:   12345678 kB
		if rest, ok := strings.CutPrefix(line, "MemAvailable:"); ok {
			kb, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			return kb << 10
		}
	}
	return 0
}

// Confine holds every test process to its bound in a cgroup of its own when this run was
// delegated one, and says which; empty when the bound is measured from /proc. Call it once,
// after Share and before anything is asked.
//
// mutate-lane: TestATestProcessIsHeldByItsCgroup
func Confine(ctx context.Context) (string, error) {
	dir, err := delegated(ctx)
	testCgroup = dir
	return dir, err
}

// resourceError is what prevented a build or test run from finishing.
type resourceError string

func (s resourceError) Error() string { return string(s) }

func memoryStop() resourceError {
	return resourceError(fmt.Sprintf("memory limit (%s)", gib(memLimit)))
}

// gib is n bytes as people read it.
func gib(n int64) string {
	return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
}

// bounded captures cmd's output and stops the job at its resource limit. It also
// streams the output to tap when one is given.
func bounded(what string, cmd *exec.Cmd, tap io.Writer) (out []byte, stop resourceError, err error) {
	var buf bytes.Buffer
	said := io.Writer(&buf)
	if tap != nil {
		said = io.MultiWriter(&buf, tap)
	}
	cmd.Stdout, cmd.Stderr = said, said
	defer endsWithRun(cmd)()
	if testCgroup != "" {
		stop, err := confined(what, cmd)
		return buf.Bytes(), stop, err
	}
	// Cancelled, cmd is stopped with every process under it, as one that holds too much is: one a
	// test started with an environment of its own has no mark, and would outlive the run.
	cmd.Cancel = func() error {
		stopOver(cmd.Process, -1) // mutate-exempt: any limit below zero is under what every tree holds
		return nil
	}
	// A process that left its parent's tree before the scan still holds the output open, and Wait
	// would wait for it for ever.
	cmd.WaitDelay = time.Second
	mark := marked(cmd)
	started := time.Now()
	if err := cmd.Start(); err != nil {
		account(what, cmd, time.Since(started))
		return nil, "", err
	}
	// Its own scan of /proc each tick, a couple of milliseconds: at -j 10 a fifth of one core,
	// beside the ten test processes it measures.
	done, stopped := make(chan struct{}), make(chan bool, 1)
	if memLimit > 0 { // mutate-exempt: a bound of one byte is one nobody sets; 0 is none
		go func() { stopped <- watch(cmd.Process, memLimit, done) }()
	} else {
		stopped <- false
	}
	err = cmd.Wait()
	close(done)
	endMarked(mark)
	if <-stopped {
		stop = memoryStop()
	}
	account(what, cmd, time.Since(started))
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // cmd itself succeeded; what it left holding the output is not its answer
	}
	return buf.Bytes(), stop, err
}

// marked puts in cmd's environment a mark of its own, which every process it starts inherits
// unless it clears its environment, and answers it. A process orphaned out of cmd's tree, or in a
// process group of its own, is found by it once cmd ends, when neither its tree nor its group
// names it. The name is the mark's own, not a value of one name: a test process runs its own
// commands through bounded, and their marks add to its run's rather than replace it.
func marked(cmd *exec.Cmd) []byte {
	mark := "SPIN_MUTATE_PROCESS_" + rand.Text() + "=1"
	cmd.Env = append(cmd.Environ(), mark)
	return []byte(mark)
}

// endMarked kills every process that holds mark in its environment; none where there is no /proc.
// Nothing but holds decides what is killed: this runs under mutate's own edits as well, and an
// edit of a condition beside it would kill every process the user has.
func endMarked(mark []byte) {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if !holds(e.Name(), mark) {
			continue
		}
		pid, _ := strconv.Atoi(e.Name())
		p, _ := os.FindProcess(pid)
		_ = p.Kill()
	}
}

// holds is whether the process /proc names pid has mark among its environment's entries.
func holds(pid string, mark []byte) bool {
	environ, _ := os.ReadFile("/proc/" + pid + "/environ")
	for entry := range bytes.SplitSeq(environ, []byte{0}) {
		if bytes.Equal(entry, mark) {
			return true
		}
	}
	return false
}

// watch measures proc's tree every memPoll until done, and stops it once it holds more than
// limit, which it answers.
func watch(proc *os.Process, limit int64, done <-chan struct{}) bool {
	tick := time.NewTicker(memPoll)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return false
		case <-tick.C:
			if stopOver(proc, limit) {
				return true
			}
		}
	}
}

// stopOver kills proc and every process under it when together they hold more than limit, and
// says whether it did.
func stopOver(proc *os.Process, limit int64) bool {
	tree, rss := treeOf(processes(), proc.Pid)
	if rss <= limit {
		return false
	}
	// The root through the handle Start gave, which never signals a pid reused after it was
	// waited for. Its tree by pid, which a pidfd makes safe on Linux, where alone /proc names a
	// child: go test's binary does not die with the go command, and would go on growing.
	_ = proc.Kill()
	for _, child := range tree[1:] {
		p, _ := os.FindProcess(child)
		_ = p.Kill()
	}
	return true
}

// treeOf is root and every process under it in procs, root first, and what they hold between
// them.
func treeOf(procs map[int]process, root int) ([]int, int64) {
	children := map[int][]int{}
	for pid, p := range procs {
		children[p.ppid] = append(children[p.ppid], pid)
	}
	// Seen, since /proc is read a process at a time: a pid reused while it is read can close a
	// loop of parents, which would be walked for ever.
	tree, seen := []int{root}, map[int]bool{root: true}
	var rss int64
	for i := 0; i < len(tree); i++ {
		rss += procs[tree[i]].rss
		for _, child := range children[tree[i]] {
			if !seen[child] {
				seen[child] = true
				tree = append(tree, child)
			}
		}
	}
	return tree, rss
}

type process struct {
	ppid int
	rss  int64
}

// processes is every process /proc lists, with its parent and resident memory; none where there
// is no /proc, which bounds nothing.
func processes() map[int]process {
	out := map[int]process{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		// Unread when it is gone since it was listed, which parses as nothing.
		stat, _ := os.ReadFile("/proc/" + e.Name() + "/stat")
		if p, ok := parseStat(stat, int64(os.Getpagesize())); ok {
			out[pid] = p
		}
	}
	return out
}

// parseStat is a /proc/<pid>/stat's parent and resident memory, which it counts in pages of page
// bytes.
func parseStat(stat []byte, page int64) (process, bool) {
	// pid (comm) state ppid ... rss is the 24th field; comm may hold spaces and parentheses, so
	// the fields are counted from its last.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 22 {
		return process{}, false
	}
	ppid, errP := strconv.Atoi(fields[1])
	rss, errR := strconv.ParseInt(fields[21], 10, 64)
	if errP != nil || errR != nil {
		return process{}, false
	}
	return process{ppid: ppid, rss: rss * page}, true
}
