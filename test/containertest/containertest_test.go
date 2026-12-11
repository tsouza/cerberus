package containertest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/testcontainers/testcontainers-go"
)

// recordingTB stands in for the test a container belongs to: it keeps the
// cleanups registered on it and the failures reported to it, so a test here
// can run the cleanups when it chooses and read what they reported.
type recordingTB struct {
	testing.TB
	cleanups []func()
	errs     []string
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }

func (r *recordingTB) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// finish runs the registered cleanups in the order testing runs them, last
// registered first.
func (r *recordingTB) finish() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

// fakeContainer records the context each Terminate call received, as it
// stood at the moment of the call, and answers with err.
type fakeContainer struct {
	err      error
	calls    int
	ctxErr   error
	deadline time.Duration
	opts     int
}

func (f *fakeContainer) Terminate(ctx context.Context, opts ...testcontainers.TerminateOption) error {
	f.calls++
	f.ctxErr = ctx.Err()
	if d, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(d)
	}
	f.opts = len(opts)
	return f.err
}

// TestCleanupOutlivesTheTestsCancelledContext is the leak the package exists
// to prevent: a test cancels its own context with a deferred cancel before
// t.Cleanup runs, and the removal must still get a live context.
func TestCleanupOutlivesTheTestsCancelledContext(t *testing.T) {
	tb := &recordingTB{}
	c := &fakeContainer{}
	var testCtx context.Context
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		testCtx = ctx
		Cleanup(tb, c, testcontainers.StopTimeout(time.Second))
	}()
	if testCtx.Err() == nil {
		t.Fatal("the test's own context is still live at cleanup, so this test cannot tell a fresh context from it")
	}
	tb.finish()

	if c.calls != 1 {
		t.Fatalf("Terminate called %d times, want 1", c.calls)
	}
	if c.ctxErr != nil {
		t.Errorf("Terminate ran on a dead context: %v", c.ctxErr)
	}
	if c.deadline <= 0 || c.deadline > TerminateTimeout {
		t.Errorf("Terminate's context has %v left, want a deadline within (0, %v]", c.deadline, TerminateTimeout)
	}
	if c.opts != 1 {
		t.Errorf("Terminate got %d options, want the 1 passed to Cleanup", c.opts)
	}
	if len(tb.errs) != 0 {
		t.Errorf("a successful removal reported %q", tb.errs)
	}
}

func TestCleanupRunsOnlyWhenTheTestFinishes(t *testing.T) {
	tb := &recordingTB{}
	c := &fakeContainer{}
	Cleanup(tb, c)
	if c.calls != 0 {
		t.Fatalf("Cleanup removed the container before the test finished")
	}
	tb.finish()
	if c.calls != 1 {
		t.Fatalf("Terminate called %d times after the test finished, want 1", c.calls)
	}
}

func TestTerminateReportsAFailedRemoval(t *testing.T) {
	tb := &recordingTB{}
	c := &fakeContainer{err: errors.New("daemon refused")}
	Terminate(tb, c)
	if len(tb.errs) != 1 {
		t.Fatalf("reported %q, want one failure", tb.errs)
	}
}

func TestTerminateAcceptsAContainerThatIsAlreadyGone(t *testing.T) {
	gone := fmt.Errorf("remove: %w", errdefs.ErrNotFound)
	for name, err := range map[string]error{
		"not found":        gone,
		"joined not found": errors.Join(gone, fmt.Errorf("volume: %w", errdefs.ErrNotFound)),
	} {
		t.Run(name, func(t *testing.T) {
			tb := &recordingTB{}
			Terminate(tb, &fakeContainer{err: err})
			if len(tb.errs) != 0 {
				t.Errorf("an already-removed container reported %q", tb.errs)
			}
		})
	}
}

func TestTerminateReportsARealFailureJoinedWithNotFound(t *testing.T) {
	tb := &recordingTB{}
	err := errors.Join(fmt.Errorf("remove: %w", errdefs.ErrNotFound), errors.New("hook failed"))
	Terminate(tb, &fakeContainer{err: err})
	if len(tb.errs) != 1 {
		t.Fatalf("reported %q, want the joined real failure", tb.errs)
	}
}

func TestTerminateSkipsANilContainer(t *testing.T) {
	var typedNil *fakeContainer
	for name, c := range map[string]Terminator{"nil interface": nil, "nil pointer": typedNil} {
		t.Run(name, func(t *testing.T) {
			tb := &recordingTB{}
			Cleanup(tb, c)
			tb.finish()
			if len(tb.errs) != 0 {
				t.Errorf("a nil container reported %q", tb.errs)
			}
		})
	}
}
