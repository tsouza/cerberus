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
// reports a failed removal with t.Errorf. A container that no longer exists is
// not a failure. c may be nil, or a nil pointer.
func Terminate(t testing.TB, c Terminator, opts ...testcontainers.TerminateOption) {
	t.Helper()
	if isNil(c) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), TerminateTimeout)
	defer cancel()
	if err := c.Terminate(ctx, opts...); err != nil && !alreadyGone(err) {
		t.Errorf("terminate container: %v", err)
	}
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

// alreadyGone reports whether every error in err says that what it removes
// no longer exists. Terminate joins the errors of its separate steps, so a
// joined error is gone only when each of its parts is: a not-found removal
// alongside a real failure is still a failure.
func alreadyGone(err error) bool {
	//nolint:errorlint // the parts of this one joined error, not a match anywhere in its chain
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range joined.Unwrap() {
			if !alreadyGone(part) {
				return false
			}
		}
		return true
	}
	return errdefs.IsNotFound(err)
}
