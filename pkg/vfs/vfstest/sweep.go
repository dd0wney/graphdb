package vfstest

import (
	"errors"
	"fmt"
	"testing"

	"github.com/dd0wney/graphdb/pkg/vfs"
)

// Sweep walks the point of failure through every I/O operation a scenario
// performs.
//
// SQLite states the loop plainly: "Rig the alternative interface to give an I/O
// error on the N-th system call, for N=1,2,3,.... Repeat until no I/O errors
// occur." The termination condition carries the meaning — when a run completes
// without the fault firing, N has passed the end of the sequence and every
// error path the scenario can reach has been visited.
//
// A single fault test picks one point in that sequence, and picks it by luck.
// The interesting points are the ones inside a rename, between a write and its
// fsync, or on the close after a failed sync, and no one guesses those.
//
// run performs the scenario against the supplied filesystem and returns
// whatever error it produced; an injected fault is an expected outcome, not a
// test failure. check runs after every step and is where the invariant lives:
// typically that a store reopens, that no committed record was lost, and that
// nothing panicked.
//
// maxOps bounds the walk so a scenario that grows its own work per step cannot
// loop forever. Exceeding it fails the test rather than passing quietly,
// because a sweep that never reaches its end has not proved what it claims.
func Sweep(t *testing.T, maxOps int, run func(fs vfs.FileSystem) error, check func(t *testing.T, n int, runErr error)) {
	t.Helper()

	if maxOps <= 0 {
		maxOps = 512
	}

	for n := 1; ; n++ {
		if n > maxOps {
			t.Fatalf("sweep did not terminate within %d operations: the fault kept firing, "+
				"so the scenario performs more I/O each step or the driver is not counting", maxOps)
		}

		fs := NewFaults(vfs.OS(), "sweep")
		fs.FailNthOp(n)

		err := run(fs)
		check(t, n, err)

		if !fs.Fired() {
			// N ran off the end of the sequence: every operation has now been
			// failed once, in turn.
			if n == 1 {
				t.Fatal("the scenario performed no I/O at all, so the sweep proved nothing")
			}
			return
		}
	}
}

// SweepCount reports how many I/O operations a scenario performs, without
// injecting anything. Useful for asserting that a scenario is doing the amount
// of work a test believes it is — a sweep over three operations is not the
// coverage a reader assumes from the word "sweep".
func SweepCount(run func(fs vfs.FileSystem) error) (ops int, err error) {
	fs := NewFaults(vfs.OS(), "count")
	err = run(fs)
	return fs.Ops(), err
}

// SweepCrash walks a simulated power cut through every I/O operation a
// scenario performs, and repeats each point with different damage.
//
// The crash-testing slide gives all three parts, and graphdb previously had
// only the middle one:
//
//	Rig the virtual filesystem to make a snapshot of its state on the N-th
//	system call, for N=1,2,3,....
//	  - Make random changes to the snapshot that are typical of what one
//	    expects of a real filesystem following a power loss
//	  - Restart on the corrupted filesystem snapshot and verify that it
//	    recovers correctly.
//	  - Repeat the previous two steps multiple times for each N value.
//
// The repeats matter because the damage is random. One cut at operation N
// exercises one of the many states a real power loss could leave; the same N
// with a different seed leaves a different one. A single repeat per N is a
// sweep in name only.
//
// run performs the scenario; it will fail, because every operation from the
// cut onward returns ErrPowerLoss, and that error is the expected outcome
// rather than a test failure. check runs after each repeat and is where
// recovery is inspected: reopen the store, and assert whatever the design
// promises about what survives.
//
// The last cut lands after a run that completed. It is the only one that finds
// a missing sync at the end of the scenario, because no operation follows it to
// cut at. That run must succeed: if it does not, no check ever saw a confirmed
// change.
//
// opts configure the driver of each run, for example LoseDirEntries.
func SweepCrash(
	t *testing.T,
	maxOps, repeats int,
	policy CrashPolicy,
	run func(fs vfs.FileSystem) error,
	check func(t *testing.T, n, repeat int, runErr error),
	opts ...func(*CrashFS),
) {
	t.Helper()
	err := sweepCrash(maxOps, repeats, policy, run, func(n, repeat int, runErr error) {
		t.Helper()
		check(t, n, repeat, runErr)
	}, opts...)
	if err != nil {
		t.Fatal(err)
	}
}

// sweepCrash is SweepCrash without the testing.T, so that a test can see it
// refuse a sweep.
func sweepCrash(
	maxOps, repeats int,
	policy CrashPolicy,
	run func(fs vfs.FileSystem) error,
	check func(n, repeat int, runErr error),
	opts ...func(*CrashFS),
) error {
	if maxOps <= 0 {
		maxOps = 256
	}
	if repeats <= 0 {
		repeats = 4
	}

	for n := 1; n <= maxOps; n++ {
		fired := false
		for r := 0; r < repeats; r++ {
			// Seed from both n and r so every (operation, damage) pair is
			// reproducible from the failure message alone.
			fs := NewCrash(vfs.OS(), "crash-sweep", int64(n)*1_000_003+int64(r))
			fs.SetPolicy(policy)
			for _, opt := range opts {
				opt(fs)
			}
			fs.CrashAt(n)

			runErr := run(fs)
			if fs.Crashed() {
				fired = true
			} else {
				if runErr != nil {
					return fmt.Errorf("the run without a cut failed, so the crash sweep confirmed nothing: %w", runErr)
				}
				if _, err := fs.Crash(); err != nil {
					return err
				}
			}
			check(n, r, runErr)
		}

		if !fired {
			if n == 1 {
				return errors.New("the scenario performed no I/O, so the crash sweep proved nothing")
			}
			return nil
		}
	}
	return fmt.Errorf("crash sweep did not terminate within %d operations", maxOps)
}
