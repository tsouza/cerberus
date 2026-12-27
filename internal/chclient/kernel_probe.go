package chclient

import (
	"context"
	"errors"
	"fmt"

	chproto "github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chopt"
)

// Server error codes that mean a native kernel cannot be called on the server
// that answered, rather than that one call failed.
const (
	chCodeNumberOfArgumentsDoesntMatch = 42
	chCodeIllegalTypeOfArgument        = 43
	chCodeResourceNotFound             = 674
	chCodeWasmError                    = 770
)

// The settings that bound one call of a native kernel: how many rows
// ClickHouse hands it and how much fuel it may burn. The kernel is not called
// without them, so a server that refuses one runs no kernel
// (IsNativeKernelFailure), where a chopt.DroppableSettings entry would be left
// out.
const (
	SettingWebAssemblyMaxInputBlockSize = "webassembly_udf_max_input_block_size"
	SettingWebAssemblyMaxFuel           = "webassembly_udf_max_fuel"
)

// KernelCheck is the self-check of one native kernel, a WebAssembly UDF
// (internal/xcerb), as KernelCanary runs it.
type KernelCheck struct {
	// Feature is the ID of the chopt feature the kernel gates. A server whose
	// build cannot run it (chopt.BuildRuns) is refused without calling the
	// kernel.
	Feature string
	// Steps run in order until one fails. The first must succeed on a server
	// without the kernel, so that its absence is read as an answer that names
	// the server.
	Steps []KernelStep
	// Refused is told why a server's kernel is not used. node is the zero
	// FleetNode when the server's error does not name it. Nil discards it.
	Refused func(node FleetNode, reason error)
}

// KernelStep is one statement of a kernel's self-check. It selects one row of
// strings: the server's identity and version, as nodeSQL does, then the
// readings Verify judges.
type KernelStep struct {
	SQL  string
	Args []any
	// Settings are the settings the statement carries.
	Settings map[string]any
	Verify   func(readings []string) error
}

// KernelCanary checks a native kernel: that the server registers it, and that
// it answers its known inputs as it must. name keys the verdict:
//
//   - every step verified           -> Available
//   - a step that does not verify,
//     or a build that cannot run it -> Forbidden
//   - a refused call                -> Forbidden (isKernelRefusal)
//   - any other error               -> canaryErrAnswer's verdict
func KernelCanary(name string, check KernelCheck) FleetCanary {
	return FleetCanary{Name: name, probe: func(ctx context.Context, c *Client) canaryAnswer {
		return c.kernelAnswer(withCapabilityCanary(ctx), check)
	}}
}

// kernelAnswer runs check on c. The answer is the last step's: a step reads
// the server's identity with what it judges, so the verdict belongs to the
// server that gave it however a load balancer routes the steps.
func (c *Client) kernelAnswer(ctx context.Context, check KernelCheck) canaryAnswer {
	refuse := func(node FleetNode, reason error) {
		if check.Refused != nil {
			check.Refused(node, reason)
		}
	}
	answer := canaryAnswer{verdict: chopt.CapabilityUnknown}
	for _, step := range check.Steps {
		node, readings, err := c.kernelReadings(ctx, step)
		if err != nil {
			answer = canaryErrAnswer(err, isKernelRefusal)
			if answer.verdict == chopt.CapabilityForbidden {
				refuse(FleetNode{}, err)
			}
			return answer
		}
		answer = canaryAnswer{verdict: chopt.CapabilityAvailable, node: node, identified: true}
		reason := step.Verify(readings)
		if reason == nil && !chopt.BuildRuns(check.Feature, node.Version) {
			reason = fmt.Errorf("ClickHouse %s cannot run %s", node.Version, check.Feature)
		}
		if reason != nil {
			answer.verdict = chopt.CapabilityForbidden
			refuse(node, reason)
			return answer
		}
	}
	return answer
}

// kernelReadings runs step and splits its row into the server that answered
// and the readings.
func (c *Client) kernelReadings(ctx context.Context, step KernelStep) (FleetNode, []string, error) {
	for name, value := range step.Settings {
		ctx = WithQuerySetting(ctx, name, value)
	}
	rows, err := queryScanRows(ctx, c, step.SQL, step.Args, func(rows driver.Rows) ([]string, error) {
		row := make([]string, len(rows.Columns()))
		dest := make([]any, len(row))
		for i := range row {
			dest[i] = &row[i]
		}
		return row, rows.Scan(dest...)
	})
	if err != nil {
		return FleetNode{}, nil, err
	}
	const identityColumns = 2
	if len(rows) != 1 || len(rows[0]) < identityColumns {
		return FleetNode{}, nil, errors.New("a native kernel check answers one row that starts with the server's identity")
	}
	id, version := rows[0][0], rows[0][1]
	parsed, ok := chopt.ParseVersion(version)
	if !ok {
		return FleetNode{}, nil, fmt.Errorf("unparseable version %q", version)
	}
	return FleetNode{ID: id, Version: parsed}, rows[0][identityColumns:], nil
}

// isKernelRefusal reports whether err is the server saying it cannot run the
// kernel: the call fails (IsNativeKernelFailure), or the statement carries a
// setting the server refuses.
func isKernelRefusal(err error) bool {
	return isSettingsRefusal(err) || IsNativeKernelFailure(err)
}

// IsNativeKernelFailure reports whether err is ClickHouse failing a statement
// over the native kernel it calls, which says nothing about the query itself:
// the server does not have the function (UNKNOWN_FUNCTION), has it with another
// signature, or holds it without its module, as a server restarted with
// WebAssembly functions switched off does (RESOURCE_NOT_FOUND); or the function
// trapped, or ran out of fuel or of its sandbox's memory (WASM_ERROR); or the
// server refuses a setting that bounds the call.
//
// No code names the kernel, so a caller asks this only of a statement that
// calls one.
func IsNativeKernelFailure(err error) bool {
	return exceptionCodeIn(err, nativeKernelFailureCodes...) || refusesKernelBound(err)
}

// refusesKernelBound reports whether err is ClickHouse refusing one of the
// settings that bound a kernel's call: a constraint of the user's settings
// profile does not allow the value, or the server does not know the setting.
func refusesKernelBound(err error) bool {
	name, refused := parseSettingConstraint(err)
	if !refused {
		unknown, _ := parseUnknownName(err)
		name = unknown.name
	}
	return name == SettingWebAssemblyMaxInputBlockSize || name == SettingWebAssemblyMaxFuel
}

// nativeKernelFailureCodes are the codes ClickHouse fails a call of a native
// kernel with.
var nativeKernelFailureCodes = []chproto.Error{
	chCodeUnknownFunction, chCodeNumberOfArgumentsDoesntMatch, chCodeIllegalTypeOfArgument,
	chCodeResourceNotFound, chCodeWasmError,
}
