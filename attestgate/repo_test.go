package attestgate_test

import (
	"testing"

	"github.com/spin-stack/go-tools/attestgate"
)

// This repository's release is held to the rule it gives the others: it publishes only through task
// release:signed, which runs sign attest -type slsaprovenance1 over the files before task release
// uploads them, under the job's token; a step running task release alone fails. CI's uploads are
// the run's own coverage and trace, which nobody installs.
func TestThisRepositoryPassesTheGate(t *testing.T) {
	g := attestgate.Gate{Root: "..", UploadTasks: []string{"release", "release:signed"}, SelfAttesting: []string{"release:signed"},
		NotPublished: map[string]string{
			"ci.yml/gate/Upload Go coverage HTML":       "the run's coverage, kept seven days",
			"ci.yml/gate/Upload the waterfall":          "the run's trace, kept seven days",
			"ci.yml/gate/Upload the trace for Perfetto": "the run's trace, kept seven days",
			"ci.yml/gate/Keep the spans":                "the spans the run's trace is drawn from, kept seven days",
		}}
	if err := g.Check(); err != nil {
		t.Error(err)
	}
}
