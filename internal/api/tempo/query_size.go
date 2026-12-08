package tempo

import (
	"errors"
	"fmt"
)

// QueryExpressionTooLargeError refuses a TraceQL expression longer than the
// traces schema's MaxQueryExpressionSizeBytes, before it is parsed. It is
// reference Tempo's refusal: its query frontend's queryValidatorWare
// (modules/frontend/pipeline/async_query_validator_middleware.go) answers a
// search, metrics query_range or metrics instant query longer than
// max_query_expression_size_bytes with a bad request carrying this text,
// 400 over HTTP and codes.InvalidArgument over gRPC. ClassifyErr maps it to
// ErrClassParse, which encodes to that pair.
type QueryExpressionTooLargeError struct {
	// MaxBytes is the configured maximum the expression exceeds.
	MaxBytes int
}

func (e *QueryExpressionTooLargeError) Error() string {
	return fmt.Sprintf("TraceQL expression exceeds the configured maximum size of %d bytes, "+
		"reduce the query expression size or contact your system administrator", e.MaxBytes)
}

// checkQueryExpressionSize refuses a query longer than maxBytes bytes.
// parseExpr runs it ahead of the parser, as Tempo's validator runs ahead of
// its handlers' work. It bounds what a query costs to read; how deep one may
// nest is the parser's own bound, whatever this one is set to.
func checkQueryExpressionSize(query string, maxBytes int) error {
	if len(query) > maxBytes {
		return &QueryExpressionTooLargeError{MaxBytes: maxBytes}
	}
	return nil
}

// parseStageError marks a parseExpr failure as a parse-stage error for
// ClassifyErr. A query refused for its size is returned as it is, so its
// message stays Tempo's text with no stage prefix in front of it.
func parseStageError(err error) error {
	if errors.As(err, new(*QueryExpressionTooLargeError)) {
		return err
	}
	return fmt.Errorf("%w: %w", errParseStage, err)
}
