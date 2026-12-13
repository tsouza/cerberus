// Package parseparity compares what a Prometheus API server answers for a
// query at the parse boundary — /api/v1/query, /query_range, /parse_query
// and /format_query — on four fields: the verdict (refused while the query
// is built, or not), the HTTP status, the `errorType` and the `error` text,
// plus the formatted query /format_query answers.
//
// The reference answer comes from one of two places. [Model] computes it in
// process from the pinned Prometheus parser and engine, the way upstream
// web/api/v1 builds its answer: a parse error, or any error the engine
// raises while it builds the query, is a 400 bad_data in the `query`
// parameter's envelope. A live reference server answers it over HTTP
// ([Ask]). test/regression runs the in-process comparison against
// cerberus's handler on every pull request; compatibility/prometheus's
// cmd/parse-parity runs the live one in the compatibility lane.
package parseparity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
)

// Endpoint is one parse-boundary endpoint of the Prometheus API.
type Endpoint string

// The compared endpoints.
const (
	Query       Endpoint = "/api/v1/query"
	QueryRange  Endpoint = "/api/v1/query_range"
	ParseQuery  Endpoint = "/api/v1/parse_query"
	FormatQuery Endpoint = "/api/v1/format_query"
)

// Endpoints lists every compared endpoint.
var Endpoints = []Endpoint{Query, QueryRange, ParseQuery, FormatQuery}

// The instants every request evaluates at. They are fixed so the
// in-process model and the servers build the same query: `@ start()`,
// `step()` and the range-query type check all read them.
var (
	// EvalTime is /query's `time` and /query_range's `end`.
	EvalTime = time.Unix(1_700_000_000, 0).UTC()
	// RangeStart is /query_range's `start`.
	RangeStart = EvalTime.Add(-time.Hour)
)

// RangeStep is /query_range's `step`.
const RangeStep = time.Minute

// Answer is the part of a response the comparison reads.
type Answer struct {
	// Status is the HTTP status. Zero means "not refused while the query is
	// built": the in-process model's answer for a /query or /query_range
	// the engine builds, whose status the evaluation decides.
	Status int `json:"status"`
	// ErrorType and Error are the error envelope's fields.
	ErrorType string `json:"errorType,omitempty"`
	Error     string `json:"error,omitempty"`
	// Formatted is /format_query's `data`.
	Formatted string `json:"formatted,omitempty"`
}

// Refused reports whether the answer refuses the query while it is built:
// upstream answers every such refusal 400.
func (a Answer) Refused() bool { return a.Status == http.StatusBadRequest }

// Divergence is one compared field on which two answers differ.
type Divergence struct {
	Field     string `json:"field"`
	Reference string `json:"reference"`
	Cerberus  string `json:"cerberus"`
}

// The compared fields.
const (
	FieldVerdict   = "verdict"
	FieldStatus    = "status"
	FieldErrorType = "errorType"
	FieldError     = "error"
	FieldFormatted = "formatted"
)

// Compare returns the fields on which got differs from the reference answer
// ref for a request to ep. Where neither refuses the query, a /query or
// /query_range answer is the evaluation's, which this comparison does not
// judge; /parse_query and /format_query answer it at the parse boundary
// alone, so their status (and /format_query's formatted text) is compared
// too.
func Compare(ep Endpoint, ref, got Answer) []Divergence {
	var out []Divergence
	add := func(field, r, g string) {
		if r != g {
			out = append(out, Divergence{Field: field, Reference: r, Cerberus: g})
		}
	}
	add(FieldVerdict, verdict(ref), verdict(got))
	if !ref.Refused() && !got.Refused() && (ep == Query || ep == QueryRange) {
		return out
	}
	add(FieldStatus, strconv.Itoa(ref.Status), strconv.Itoa(got.Status))
	add(FieldErrorType, ref.ErrorType, got.ErrorType)
	add(FieldError, ref.Error, got.Error)
	if ep == FormatQuery {
		add(FieldFormatted, ref.Formatted, got.Formatted)
	}
	return out
}

func verdict(a Answer) string {
	if a.Refused() {
		return "refused"
	}
	return "accepted"
}

// Model is the in-process reference: the pinned parser and engine, built
// with one server's parser options.
type Model struct {
	parser parser.Parser
	engine *promql.Engine
}

// modelMaxSamples and modelTimeout are engine limits the model never meets:
// it builds queries and never runs one.
const (
	modelMaxSamples = 1
	modelTimeout    = time.Minute
)

// NewModel builds the in-process reference parsing with opts. The engine
// options are the compatibility reference server's: the `@` modifier and
// negative offsets enabled, as every Prometheus 3 server has them.
func NewModel(opts parser.Options) *Model {
	p := parser.NewParser(opts)
	return &Model{
		parser: p,
		engine: promql.NewEngine(promql.EngineOpts{
			MaxSamples:           modelMaxSamples,
			Timeout:              modelTimeout,
			EnableAtModifier:     true,
			EnableNegativeOffset: true,
			Parser:               p,
		}),
	}
}

// Predict is the reference's answer to query on ep, computed the way
// upstream web/api/v1 computes it: formatQuery and parseQuery parse the
// text, query and queryRange build the query with the engine, and any error
// is invalidParamError(err, "query") — a 400 bad_data.
func (m *Model) Predict(ep Endpoint, query string) Answer {
	var err error
	formatted := ""
	switch ep {
	case FormatQuery, ParseQuery:
		var expr parser.Expr
		expr, err = m.parser.ParseExpr(query)
		if err == nil && ep == FormatQuery {
			formatted = expr.Pretty(0)
		}
	case Query, QueryRange:
		var q promql.Query
		if ep == Query {
			q, err = m.engine.NewInstantQuery(context.Background(), nil, nil, query, EvalTime)
		} else {
			q, err = m.engine.NewRangeQuery(context.Background(), nil, nil, query, RangeStart, EvalTime, RangeStep)
		}
		if err == nil {
			q.Close()
			return Answer{}
		}
	}
	if err != nil {
		return Answer{
			Status:    http.StatusBadRequest,
			ErrorType: "bad_data",
			Error:     fmt.Sprintf("invalid parameter %q: %v", "query", err),
		}
	}
	return Answer{Status: http.StatusOK, Formatted: formatted}
}

// Request builds the POST a server answers query on ep with, at the fixed
// instants.
func Request(ctx context.Context, base string, ep Endpoint, query string) (*http.Request, error) {
	form := url.Values{"query": {query}}
	switch ep {
	case Query:
		form.Set("time", strconv.FormatInt(EvalTime.Unix(), 10))
	case QueryRange:
		form.Set("start", strconv.FormatInt(RangeStart.Unix(), 10))
		form.Set("end", strconv.FormatInt(EvalTime.Unix(), 10))
		form.Set("step", strconv.FormatInt(int64(RangeStep/time.Second), 10))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+string(ep), bytes.NewBufferString(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req, nil
}

// Ask sends query to the server at base on ep and reads its answer.
func Ask(ctx context.Context, client *http.Client, base string, ep Endpoint, query string) (Answer, error) {
	req, err := Request(ctx, base, ep, query)
	if err != nil {
		return Answer{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return Answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	return ReadAnswer(ep, resp.StatusCode, resp.Body)
}

// ReadAnswer reads a Prometheus API envelope answered with status.
func ReadAnswer(ep Endpoint, status int, body io.Reader) (Answer, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return Answer{}, err
	}
	var env struct {
		ErrorType string          `json:"errorType"`
		Error     string          `json:"error"`
		Data      json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return Answer{}, fmt.Errorf("%s answered %d with a body that is no Prometheus envelope: %w", ep, status, err)
	}
	a := Answer{Status: status, ErrorType: env.ErrorType, Error: env.Error}
	if ep == FormatQuery && status == http.StatusOK {
		if err := json.Unmarshal(env.Data, &a.Formatted); err != nil {
			return Answer{}, fmt.Errorf("%s answered 200 with non-string data: %w", ep, err)
		}
	}
	return a, nil
}
