package traceql_test

import (
	"testing"

	"github.com/tsouza/cerberus/internal/traceql"
)

// TestEvaluationErrorMessage pins the recovery of reference Tempo's error
// text from a guard message: ClickHouse appends the failing expression's
// context to a throwIf message, which is dropped, and a guard that is not an
// evaluation error is not one.
func TestEvaluationErrorMessage(t *testing.T) {
	const context = ": while executing 'FUNCTION throwIf(_ :: 3, 'x') -> throwIf(_, 'x') UInt8 : 4'. (FUNCTION_THROW_IF_VALUE_IS_NON_ZERO)"
	cases := []struct {
		guard, want string
		ok          bool
	}{
		{traceql.DivisionByZeroMessage + context, traceql.DivisionByZeroMessage, true},
		{traceql.ModuloByZeroMessage, traceql.ModuloByZeroMessage, true},
		{
			"expression (!span.flag) expected a boolean, but got TypeNil" + context + " expression (!span.flag) expected a boolean, but got TypeString",
			"expression (!span.flag) expected a boolean, but got TypeNil", true,
		},
		{traceql.SpansetOperationMultipleMessage, "", false},
		{"expected a boolean, but got TypeNil", "", false},
	}
	for _, tc := range cases {
		got, ok := traceql.EvaluationErrorMessage(tc.guard)
		if got != tc.want || ok != tc.ok {
			t.Errorf("EvaluationErrorMessage(%q) = %q, %t; want %q, %t", tc.guard, got, ok, tc.want, tc.ok)
		}
	}
}
