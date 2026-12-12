package mutate

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"
)

// room is how many processes of one kind a run has going at once. Up to floor whatever the machine
// is doing; past it, one more whenever the machine has room for it (spare), up to ceiling. A fixed
// count left the machine idle: spin's mutation lane ran half its cores' worth of test processes,
// which used 7% of the CPU (16 min of 8 cores' 3.7 hours, spin-stack/spin 48984851908), since a
// test of the control plane mostly waits - on PostgreSQL, on a timer, on a process it started.
type room struct {
	floor, ceiling int
	spare          func() bool
	// pace is how long after letting one past floor the next may be: a process just started is
	// not running yet, and every waiter would read the same idle machine and start at once.
	pace time.Duration

	mu    sync.Mutex
	in    int
	last  time.Time
	freed chan struct{} // closed when one leaves, and replaced
}

// fixedRoom is exactly n at once, as -j asks: the machine is not asked.
func fixedRoom(n int) *room {
	n = max(n, 1)
	return &room{floor: n, ceiling: n, freed: make(chan struct{})}
}

// machineRoom is floor at once and more while the machine has room, up to ceiling.
func machineRoom(floor, ceiling int) *room {
	floor = max(floor, 1)
	return &room{floor: floor, ceiling: max(ceiling, floor), spare: machineSpare, pace: 100 * time.Millisecond,
		freed: make(chan struct{})}
}

// enter waits until there is room for one more, or ctx is done.
func (r *room) enter(ctx context.Context) error {
	for {
		r.mu.Lock()
		if r.admit() {
			r.in++
			r.mu.Unlock()
			return nil
		}
		freed := r.freed
		// The machine changes with no one leaving: ask it again.
		askAgain := r.in < r.ceiling && r.spare != nil
		r.mu.Unlock()
		var tick <-chan time.Time
		if askAgain {
			tick = time.After(r.pace)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-freed:
		case <-tick:
		}
	}
}

// admit is whether one more may start now; r.mu is held.
func (r *room) admit() bool {
	switch {
	case r.in < r.floor:
		return true
	case r.in >= r.ceiling || r.spare == nil || time.Since(r.last) < r.pace || !r.spare():
		return false
	}
	r.last = time.Now()
	return true
}

// leave gives back what enter took.
func (r *room) leave() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.in--
	close(r.freed)
	r.freed = make(chan struct{})
}

// machineSpare is whether the machine has room for one more process: fewer threads runnable than
// it has cores, and the memory for one more test process at its bound (memLimit) beside what runs.
func machineSpare() bool {
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return false // not Linux: the floor alone
	}
	running, ok := procsRunning(stat)
	// procs_running counts the thread reading it.
	if !ok || running-1 >= runtime.NumCPU() {
		return false
	}
	return memLimit <= 0 || available() > memLimit
}

// procsRunning is the runnable threads a /proc/stat says.
func procsRunning(stat []byte) (int, bool) {
	for line := range bytes.Lines(stat) {
		if rest, ok := bytes.CutPrefix(line, []byte("procs_running ")); ok {
			n, err := strconv.Atoi(string(bytes.TrimSpace(rest)))
			return n, err == nil
		}
	}
	return 0, false
}
