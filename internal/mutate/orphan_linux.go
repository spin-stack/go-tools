package mutate

import (
	"os/exec"
	"runtime"
	"syscall"
)

// endsWithRun has the kernel kill cmd when this run ends, however it ends: a run SIGKILLed - as
// systemd-oomd stops one - cancels nothing, and a mutant that hangs under -test.timeout=0 runs on
// for ever. The kernel sends the signal when the thread that started cmd ends, not the process,
// and the runtime ends a thread a goroutine left locked; so the caller's goroutine holds its own
// thread until it calls what this returns, once cmd is waited for.
func endsWithRun(cmd *exec.Cmd) (release func()) {
	runtime.LockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return runtime.UnlockOSThread
}
