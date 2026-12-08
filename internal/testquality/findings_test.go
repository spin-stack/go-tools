package testquality

import (
	"go/token"
	"runtime"
	"testing"
)

func TestVetRespectsAndDoesNotChangeGoConcurrency(t *testing.T) {
	previous := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(previous)

	if jobs, procs := vetJobs(), runtime.GOMAXPROCS(0); jobs != 4 || procs != 8 {
		t.Errorf("got %d vet jobs and GOMAXPROCS=%d, want 4 and 8", jobs, procs)
	}

	runtime.GOMAXPROCS(1)
	if jobs := vetJobs(); jobs != 1 {
		t.Errorf("got %d vet jobs with one available processor, want 1", jobs)
	}
}

func TestVetPositionsKeepDriveLettersAndOptionalColumns(t *testing.T) {
	for input, want := range map[string]token.Position{
		`C:\src\case_test.go:8:4`: {Filename: `C:\src\case_test.go`, Line: 8, Column: 4},
		"source.go:20":            {Filename: "source.go", Line: 20},
	} {
		got, err := parsePosition(input)
		if err != nil || got != want {
			t.Errorf("parsePosition(%q) = %v, %v, want %v", input, got, err, want)
		}
	}
	for _, input := range []string{"12", "source.go:bad"} {
		if _, err := parsePosition(input); err == nil {
			t.Errorf("parsePosition(%q) accepted a malformed position", input)
		}
	}
}
