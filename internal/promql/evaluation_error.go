package promql

// EvaluationError is a lowering rejection that reproduces one of reference
// Prometheus's own evaluation errors, worded as reference words it. The
// handler answers it as reference's API does — 422, errorType execution —
// with the message alone, so the wire matches reference byte for byte.
type EvaluationError struct {
	err error
}

func (e *EvaluationError) Error() string { return e.err.Error() }

func (e *EvaluationError) Unwrap() error { return e.err }
