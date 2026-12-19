// Package containertest removes the containers a test starts through
// testcontainers-go.
//
// Every test that starts a container registers its removal with [Cleanup]
// on the line after the start call, before it checks the start error:
//
//	container, err := tcclickhouse.Run(ctx, image, opts...)
//	containertest.Cleanup(t, container)
//	if err != nil {
//		t.Fatalf("start clickhouse: %v", err)
//	}
//
// The removal runs on a fresh context bounded by [TerminateTimeout], never on
// a context the test owns: a test's own context is typically cancelled by a
// deferred cancel before t.Cleanup runs, and a removal on a cancelled context
// fails at once and leaves the container running. A removal that fails is
// reported with t.Errorf, so a leaked container fails the test that leaked it.
// A start that fails after the container was created still returns the
// container, which is why the cleanup is registered before the error check.
//
// [Terminate] removes a container in the middle of a test, for a test that
// replaces one server with another. The cleanup registered for the same
// container still runs afterwards and finds it gone, which is not a failure.
//
// test/regression/container_cleanup_test.go holds every container start in the
// tree to this shape.
package containertest

import (
	"context"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/testcontainers/testcontainers-go"
)

// TerminateTimeout bounds one container removal: stopping the container (whose
// own grace period testcontainers sets to ten seconds by default) and removing
// it with its anonymous volumes.
const TerminateTimeout = 2 * time.Minute

// Terminator is the part of a testcontainers-go container this package uses.
// Every container type testcontainers-go and its modules return implements it.
type Terminator interface {
	Terminate(ctx context.Context, opts ...testcontainers.TerminateOption) error
}

// Cleanup registers the removal of c to run when t and all its subtests have
// finished. c may be nil, or a nil pointer, as a start call returns it when it
// failed before creating a container; nothing is removed then.
func Cleanup(t testing.TB, c Terminator, opts ...testcontainers.TerminateOption) {
	t.Helper()
	t.Cleanup(func() { Terminate(t, c, opts...) })
}

// Terminate removes c now, on a fresh context bounded by TerminateTimeout, and
// reports a failed removal with t.Errorf. It returns whether c is gone. A
// container that no longer exists, or whose removal is already in progress, is
// not a failure. c may be nil, or a nil pointer. The fresh context also
// replaces any testcontainers.StopContext among opts, so no option can hand the
// stop a context the test has cancelled.
func Terminate(t testing.TB, c Terminator, opts ...testcontainers.TerminateOption) bool {
	t.Helper()
	if isNil(c) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), TerminateTimeout)
	defer cancel()
	opts = append(slices.Clip(opts), testcontainers.StopContext(ctx))
	if err := c.Terminate(ctx, opts...); err != nil && !alreadyGone(err) {
		t.Errorf("terminate container: %v", err)
		return false
	}
	return true
}

// isNil reports whether c holds no container: a nil interface, or a nil
// pointer such as the *ClickHouseContainer a failed start returns.
func isNil(c Terminator) bool {
	if c == nil {
		return true
	}
	v := reflect.ValueOf(c)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// removalInProgress is the message the Docker daemon answers a removal of a
// container another removal is already deleting with.
var removalInProgress = regexp.MustCompile(`removal of container .* is already in progress`)

// alreadyGone reports whether every error in err says that the thing it
// removes no longer exists or is already being removed. Terminate joins and
// wraps the errors of its separate steps, so the tree is walked node by node
// and every branch has to end in one of those two: a not-found removal joined
// with a real failure, at any depth, is still a failure. errors.Is cannot
// decide this, because it answers for the first match anywhere in the tree.
func alreadyGone(err error) bool {
	switch {
	case isKind[interface{ NotFound() }](err, errdefs.ErrNotFound):
		return true
	case isKind[interface{ Conflict() }](err, errdefs.ErrConflict):
		return removalInProgress.MatchString(err.Error())
	}
	//nolint:errorlint // classifies each node of the tree itself, not a match anywhere in its chain
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, part := range e.Unwrap() {
			if !alreadyGone(part) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		inner := e.Unwrap()
		return inner != nil && alreadyGone(inner)
	}
	return false
}

// isKind reports whether err itself, not anything it wraps, is of the
// errdefs class sentinel names: it carries the class's marker method T, as
// errdefs' own values and the Docker client's not-found errors do, or its Is
// method matches sentinel, as the Docker client's HTTP status errors do.
func isKind[T any](err, sentinel error) bool {
	if _, ok := err.(T); ok { //nolint:errorlint // this node only; see alreadyGone
		return true
	}
	x, ok := err.(interface{ Is(error) bool }) //nolint:errorlint // this node only; see alreadyGone
	return ok && x.Is(sentinel)
}
