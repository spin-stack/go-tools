package mutate

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// testProcs is the GOMAXPROCS of every test process a run starts; 0 leaves each the machine's.
// A test binary takes every core by default, and so does each of its t.Parallel tests: four
// mutations of the control plane's app package asked at once were nineteen processes running and
// a load of 24 on a 20-core machine, though they used a fraction of its CPU.
var testProcs int

// Share divides the machine among jobs test processes run at once, each held to its share of the
// cores and to memory bytes, with every process it starts; 0 is its share of what the run may take
// now (available), which jobs at their bound at once and the one build beside them cannot pass,
// and a negative is no bound. A jobs of 0, as many as the machine has room for, shares it as half
// its cores' worth would: more start only while the cores and that memory are spare (room). Call
// it once, before anything is asked.
func Share(jobs int, memory int64) {
	if jobs <= 0 {
		jobs = runtime.NumCPU() / 2
	}
	testProcs = max(runtime.NumCPU()/max(jobs, 1), 1)
	if memory == 0 {
		// The build is one more: it runs beside the jobs, and is held to no share (building).
		memory = available() / int64(max(jobs, 1)+1)
	}
	memLimit = max(memory, 0)
}

// testEnv is the environment a test process runs in: this one's, its share of the machine, every
// build it makes -trimpath, and extra.
//
// The build cache keys a package of the main module by its directory, so a test that builds the
// module compiles all of it again in a tree that has not built it, where Cover measured it in
// another: a test that builds spin took 25 s in such a tree against 6 s, nearer its allowance
// than its time. With -trimpath the key has no directory, and the build is a cache hit in every
// tree (5 s). Added to the GOFLAGS this one has, which the environment's last GOFLAGS replaces.
func testEnv(extra ...string) []string {
	env := os.Environ()
	if testProcs > 0 {
		env = append(env, "GOMAXPROCS="+strconv.Itoa(testProcs))
	}
	env = append(env, "GOFLAGS="+strings.TrimSpace(os.Getenv("GOFLAGS")+" -trimpath"))
	return append(env, extra...)
}
