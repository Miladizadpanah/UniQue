package web

import (
	"testing"
)

// The failure this pins: robfig/cron runs each job on a bare goroutine, so a
// panic inside a job unwinds the runtime and KILLS THE PANEL — and Xray, its
// child process, with it. The live hub died this way every few hours on a
// metrics tick. guard() makes a panic in one job survivable.
func TestGuardContainsAPanicInsteadOfKillingTheProcess(t *testing.T) {
	// Silence the noise the test itself produces.

	ran := false
	protected := guard("test job", func() {
		ran = true
		panic("counter cannot decrease in value")
	})

	// The panic must NOT escape this call: if it did, this test would die the
	// same way the panel did.
	protected()

	if !ran {
		t.Error("the job body did not run under guard")
	}
}

// A panicking job must not take the NEXT one with it: the scheduler runs them
// in sequence on its worker, so a recovered panic has to leave the worker able
// to run the following job.
func TestGuardLeavesTheWorkerAliveForTheNextJob(t *testing.T) {

	first := guard("first", func() { panic("boom") })
	secondRan := false
	second := guard("second", func() { secondRan = true })

	first()
	second()

	if !secondRan {
		t.Error("a panicking job stopped the worker from running the next one")
	}
}

// guard() must not swallow a normal run's result.
func TestGuardPassesNormalRunsThrough(t *testing.T) {
	ran := false
	guard("fine", func() { ran = true })()
	if !ran {
		t.Error("guard() blocked a non-panicking job")
	}
}
