//go:build !linux

package mutate

import "os/exec"

// endsWithRun does nothing where there is no parent-death signal: there a test process outlives
// a run killed before its cancel ran.
func endsWithRun(*exec.Cmd) (release func()) { return func() {} }
