package main

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/spin-stack/go-tools/internal/mutate"
)

// A hint that could not be read, or one that could not be written, is said with its count, each
// alone as much as both; a run that lost none says nothing of either.
func TestAHintThatWasLostIsSaidWhicheverWayItWasLost(t *testing.T) {
	const first = "mutate: hints refused 3 edit(s) and missed 1, in 2s of hinted tests; 4 kept for the next run\n"
	for name, tc := range map[string]struct {
		unreadable, unwritten int
		lost                  string
	}{
		"none lost":      {0, 0, ""},
		"one unreadable": {1, 0, "  1 hint(s) could not be read, and were taken as none; 0 could not be written\n"},
		"one unwritten":  {0, 1, "  0 hint(s) could not be read, and were taken as none; 1 could not be written\n"},
		"one of each":    {1, 1, "  1 hint(s) could not be read, and were taken as none; 1 could not be written\n"},
	} {
		t.Run(name, func(t *testing.T) {
			var said strings.Builder
			sayHints(&said, mutate.HintStats{Refused: 3, Missed: 1, Took: 2 * time.Second, Kept: 4,
				Unreadable: tc.unreadable, Unwritten: tc.unwritten})
			assert.Equal(t, first+tc.lost, said.String())
		})
	}
}
