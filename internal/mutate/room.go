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
		// Nothing starts for a run that has ended, though there is room for it.
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		if r.admit() {
			r.in++
			r.mu.Unlock()
			return nil
		}
		freed := r.freed
		// Below the ceiling, the machine changes with no one leaving: ask it again. A fixed room
		// waits only at its ceiling.
		askAgain := r.in < r.ceiling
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
	case r.in >= r.ceiling || time.Since(r.last) < r.pace || !r.spare():
		return false
	}
	r.last = time.Now()
	return true
}

// with runs f once there is room for it, and leaves after; ctx's error where it ended first, and f
// did not run. Entering and leaving in one place, so that nothing between them can keep a place
// for ever and hold every waiter behind it.
func (r *room) with(ctx context.Context, f func()) error {
	if err := r.enter(ctx); err != nil {
		return err
	}
	defer r.leave()
	f()
	return nil
}

// leave gives back what enter took.
func (r *room) leave() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.in--
	close(r.freed)
	r.freed = make(chan struct{})
}

// machineSpare is whether this machine has room for one more process (spareIn). Where there is no
// /proc/stat - not Linux - it never has: the floor alone.
func machineSpare() bool {
	stat, _ := os.ReadFile("/proc/stat")
	return spareIn(stat, runtime.NumCPU(), available, memLimit)
}

// spareIn is whether a machine of cpus cores whose /proc/stat is stat has room for one more
// process: no more threads runnable than its cores - procs_running counts the one reading it -
// and, where limit bounds a test process (memLimit), more memory free than one more at its bound.
func spareIn(stat []byte, cpus int, free func() int64, limit int64) bool {
	running, ok := procsRunning(stat)
	if !ok || running > cpus {
		return false
	}
	return limit <= 0 || free() > limit
}

// procsRunning is the runnable threads a /proc/stat says.
func procsRunning(stat []byte) (n int, ok bool) {
	for line := range bytes.Lines(stat) {
		if rest, found := bytes.CutPrefix(line, []byte("procs_running ")); found {
			parsed, err := strconv.Atoi(string(bytes.TrimSpace(rest)))
			return parsed, err == nil
		}
	}
	return n, ok
}
