package chclient

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chopt"
)

// kernelConn answers each statement by name: with rows of strings, or an
// error.
type kernelConn struct {
	driver.Conn
	rows map[string][]string
	errs map[string]error
	sent []string
}

func (c *kernelConn) Query(_ context.Context, sql string, _ ...any) (driver.Rows, error) {
	c.sent = append(c.sent, sql)
	if err := c.errs[sql]; err != nil {
		return nil, err
	}
	return &stringRows{row: c.rows[sql]}, nil
}

// stringRows is one row of strings, or none.
type stringRows struct {
	driver.Rows
	row  []string
	read bool
}

func (r *stringRows) Next() bool {
	next := !r.read && r.row != nil
	r.read = true
	return next
}

func (r *stringRows) Columns() []string { return r.row }

func (r *stringRows) Scan(dest ...any) error {
	for i, value := range r.row {
		*dest[i].(*string) = value
	}
	return nil
}

func (*stringRows) Err() error   { return nil }
func (*stringRows) Close() error { return nil }

// kernelRefusal is one call of KernelCheck.Refused.
type kernelRefusal struct {
	node   FleetNode
	reason string
}

// runKernelCanary runs a two-step kernel check on conn, whose steps want the
// readings "registered" and "right", and returns its answer and refusals.
func runKernelCanary(conn *kernelConn) (canaryAnswer, []kernelRefusal) {
	want := func(reading string) func([]string) error {
		return func(readings []string) error {
			if len(readings) != 1 || readings[0] != reading {
				return errors.New("read " + strings.Join(readings, "|"))
			}
			return nil
		}
	}
	var refusals []kernelRefusal
	canary := KernelCanary("kernel", KernelCheck{
		Feature: chopt.FeatureXCerbHistogramQuantile,
		Steps: []KernelStep{
			{SQL: "registration", Verify: want("registered")},
			{SQL: "answers", Verify: want("right")},
		},
		Refused: func(node FleetNode, reason error) {
			refusals = append(refusals, kernelRefusal{node, reason.Error()})
		},
	})
	return canary.probe(context.Background(), newWithConn(conn)), refusals
}

func TestKernelCanary(t *testing.T) {
	t.Parallel()
	const good, defective = "26.8.36.3", "26.7.3.10"
	registered := []string{"a", good, "registered"}
	cases := []struct {
		name string
		conn kernelConn
		want chopt.Capability
		// server is the one the verdict is attributed to, "" for none.
		server string
		sent   int
		reason string
	}{
		{
			name: "both steps verify",
			conn: kernelConn{rows: map[string][]string{"registration": registered, "answers": {"a", good, "right"}}},
			want: chopt.CapabilityAvailable, server: "a", sent: 2,
		},
		{
			name: "the function is absent",
			conn: kernelConn{rows: map[string][]string{"registration": {"a", good, ""}}},
			want: chopt.CapabilityForbidden, server: "a", sent: 1, reason: "read ",
		},
		{
			name: "an answer differs",
			conn: kernelConn{rows: map[string][]string{"registration": registered, "answers": {"a", good, "wrong"}}},
			want: chopt.CapabilityForbidden, server: "a", sent: 2, reason: "read wrong",
		},
		{
			name: "the second step reaches another server, which answers wrong",
			conn: kernelConn{rows: map[string][]string{"registration": registered, "answers": {"b", good, "wrong"}}},
			want: chopt.CapabilityForbidden, server: "b", sent: 2, reason: "read wrong",
		},
		{
			name: "a build the kernel can crash is never asked to run it",
			conn: kernelConn{rows: map[string][]string{"registration": {"a", defective, "registered"}, "answers": {"a", defective, "right"}}},
			want: chopt.CapabilityForbidden, server: "a", sent: 1, reason: "ClickHouse 26.7.3.10 cannot run xcerb_histogram_quantile",
		},
		{
			name: "the call fails in WebAssembly",
			conn: kernelConn{
				rows: map[string][]string{"registration": registered},
				errs: map[string]error{"answers": &clickhouse.Exception{Code: chCodeWasmError, Message: "wasm trap"}},
			},
			want: chopt.CapabilityForbidden, sent: 2, reason: "wasm trap",
		},
		{
			name: "the server is busy",
			conn: kernelConn{errs: map[string]error{"registration": &clickhouse.Exception{Code: chCodeMemoryLimitExceeded}}},
			want: chopt.CapabilityUnreachable, sent: 1,
		},
		{
			name: "no row",
			want: chopt.CapabilityUnreachable, sent: 1,
		},
		{
			name: "an unparseable version",
			conn: kernelConn{rows: map[string][]string{"registration": {"a", "dev", "registered"}}},
			want: chopt.CapabilityUnreachable, sent: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := tc.conn
			got, refusals := runKernelCanary(&conn)
			if got.verdict != tc.want || got.passOnly || got.identified != (tc.server != "") || got.node.ID != tc.server {
				t.Errorf("answer = %+v; want %s from %q, held", got, tc.want, tc.server)
			}
			if len(conn.sent) != tc.sent {
				t.Errorf("sent %q; want %d statements", conn.sent, tc.sent)
			}
			if tc.want != chopt.CapabilityForbidden {
				if len(refusals) != 0 {
					t.Errorf("refusals = %+v; want none", refusals)
				}
				return
			}
			if len(refusals) != 1 || refusals[0].node.ID != tc.server || !strings.Contains(refusals[0].reason, tc.reason) {
				t.Errorf("refusals = %+v; want one from %q saying %q", refusals, tc.server, tc.reason)
			}
		})
	}
}

// TestIsKernelRefusal: the codes ClickHouse answers a call of a missing,
// differently typed or trapping WebAssembly UDF with are held as refusals.
func TestIsKernelRefusal(t *testing.T) {
	t.Parallel()
	for _, code := range []int32{chCodeUnknownFunction, chCodeNumberOfArgumentsDoesntMatch, chCodeIllegalTypeOfArgument, chCodeResourceNotFound, chCodeWasmError, chCodeSettingConstraintViolation} {
		if !isKernelRefusal(&clickhouse.Exception{Code: code}) {
			t.Errorf("code %d is not a refusal; want one", code)
		}
	}
	if isKernelRefusal(&clickhouse.Exception{Code: chCodeUnknownTable}) {
		t.Errorf("code %d is a refusal; want an unknown error", chCodeUnknownTable)
	}
}

// TestIsNativeKernelFailure_RefusedBounds: a refusal of either setting that
// bounds a kernel's call is the kernel's failure, whether a profile constrains
// the setting or the server does not know it; a refusal of any other setting is
// the query's.
func TestIsNativeKernelFailure_RefusedBounds(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		SettingWebAssemblyMaxInputBlockSize: true,
		SettingWebAssemblyMaxFuel:           true,
		"max_threads":                       false,
	} {
		for _, ex := range []*clickhouse.Exception{
			{Code: chCodeSettingConstraintViolation, Message: "Setting " + name + " should not be changed."},
			{Code: chCodeSettingConstraintViolation, Message: "Setting " + name + " shouldn't be greater than 8."},
			{Code: chCodeUnknownSetting, Message: "Unknown setting '" + name + "'"},
		} {
			if got := IsNativeKernelFailure(fmt.Errorf("chclient: query: %w", ex)); got != want {
				t.Errorf("%s: kernel failure = %v; want %v", ex.Message, got, want)
			}
		}
	}
}
