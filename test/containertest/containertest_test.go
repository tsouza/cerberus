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

// fakeStopTimeout is a stop timeout distinct from testcontainers' default, so
// a test can tell that the option passed through.
const fakeStopTimeout = 3 * time.Second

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

// fakeContainer resolves its options the way testcontainers' own containers
// do, records the contexts the removal and the stop would run on, as they
// stood at the moment of the call, and answers with err.
type fakeContainer struct {
	err         error
	calls       int
	ctxErr      error
	stopCtxErr  error
	deadline    time.Duration
	stopTimeout time.Duration
}

func (f *fakeContainer) Terminate(ctx context.Context, opts ...testcontainers.TerminateOption) error {
	f.calls++
	f.ctxErr = ctx.Err()
	if d, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(d)
	}
	resolved := testcontainers.NewTerminateOptions(ctx, opts...)
	f.stopCtxErr = resolved.Context().Err()
	if st := resolved.StopTimeout(); st != nil {
		f.stopTimeout = *st
	}
	return f.err
}

// httpStatusError is the shape of the Docker client's error for an HTTP status:
// its class is answered by an Is method, not a marker method, and it wraps
// the daemon's plain message.
type httpStatusError struct {
	msg   error
	class error
}

func (e httpStatusError) Error() string        { return e.msg.Error() }
func (e httpStatusError) Unwrap() error        { return e.msg }
func (e httpStatusError) Is(target error) bool { return errors.Is(e.class, target) }

// TestCleanupOutlivesTheTestsCancelledContext is the leak the package exists
// to prevent: a test cancels its own context with a deferred cancel before
// t.Cleanup runs, and the removal must still get a live context — the stop
// too, even when the test passed its own context as a StopContext option.
func TestCleanupOutlivesTheTestsCancelledContext(t *testing.T) {
	tb := &recordingTB{}
	c := &fakeContainer{}
	var testCtx context.Context
	func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		testCtx = ctx
		Cleanup(tb, c, testcontainers.StopTimeout(fakeStopTimeout), testcontainers.StopContext(ctx))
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
	if c.stopCtxErr != nil {
		t.Errorf("the stop ran on a dead context: %v", c.stopCtxErr)
	}
	if c.stopTimeout != fakeStopTimeout {
		t.Errorf("stop timeout = %v, want the %v passed to Cleanup", c.stopTimeout, fakeStopTimeout)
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

func TestTerminateAcceptsAContainerThatIsAlreadyGone(t *testing.T) {
	gone := fmt.Errorf("remove: %w", errdefs.ErrNotFound)
	daemonGone := httpStatusError{msg: errors.New("No such container: 0123"), class: errdefs.ErrNotFound}
	inProgress := httpStatusError{
		msg:   errors.New("removal of container 0123 is already in progress"),
		class: errdefs.ErrConflict,
	}
	for name, err := range map[string]error{
		"not found":              gone,
		"daemon 404":             fmt.Errorf("remove: %w", daemonGone),
		"removal in progress":    inProgress,
		"joined not found":       errors.Join(gone, fmt.Errorf("volume: %w", daemonGone)),
		"wrapped join, all gone": fmt.Errorf("stop: %w", errors.Join(gone, inProgress)),
	} {
		t.Run(name, func(t *testing.T) {
			tb := &recordingTB{}
			if !Terminate(tb, &fakeContainer{err: err}) || len(tb.errs) != 0 {
				t.Errorf("an already-removed container reported %q", tb.errs)
			}
		})
	}
}

func TestTerminateReportsARealFailure(t *testing.T) {
	gone := fmt.Errorf("remove: %w", errdefs.ErrNotFound)
	real := errors.New("hook failed")
	for name, err := range map[string]error{
		"plain":                       errors.New("daemon refused"),
		"joined with not found":       errors.Join(gone, real),
		"wrapped join with not found": fmt.Errorf("stop: %w", errors.Join(gone, real)),
		"another conflict":            httpStatusError{msg: errors.New("container is paused"), class: errdefs.ErrConflict},
		"wrapper with no inner error": fmt.Errorf("stop: %w", nil),
	} {
		t.Run(name, func(t *testing.T) {
			tb := &recordingTB{}
			if Terminate(tb, &fakeContainer{err: err}) || len(tb.errs) != 1 {
				t.Errorf("reported %q, want the one real failure", tb.errs)
			}
		})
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
