// Command error-parity asserts the error answers the PromQL compatibility
// corpus pins. The upstream promql-compliance-tester checks only that a
// `should_fail` case fails, which a 502 from a broken backend satisfies as
// well as the reference's own rejection; a case that also carries
// `expect_status` and `expect_error_type` (querycorpus.Case) is the
// reference's exact answer, and this driver sends the case's query to the
// reference Prometheus and to cerberus and requires BOTH to answer that
// status with that `errorType`.
//
// It is a hard-failing driver, like compatibility/cmd/rejection-parity and
// cmd/metadata-parity: every assertion is a claim the corpus makes, so a
// mismatch exits non-zero after the JSON report is written.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/tsouza/cerberus/compatibility/prometheus/querycorpus"
)

// requestTimeout bounds one query against one backend.
const requestTimeout = 30 * time.Second

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error-parity: %v\n", err)
		os.Exit(1)
	}
}

// caseResult is one corpus case's outcome, as written to the report.
type caseResult struct {
	Query             string `json:"query"`
	ExpectStatus      int    `json:"expectStatus"`
	ExpectErrorType   string `json:"expectErrorType"`
	RefStatus         int    `json:"refStatus"`
	RefErrorType      string `json:"refErrorType"`
	CerberusStatus    int    `json:"cerberusStatus"`
	CerberusErrorType string `json:"cerberusErrorType"`
	// Detail names a request that got no Prometheus envelope back.
	Detail string `json:"detail,omitempty"`
	Pass   bool   `json:"pass"`
}

func run(args []string) error {
	flags := flag.NewFlagSet("error-parity", flag.ContinueOnError)
	source := flags.String("source", "compatibility/prometheus/query-corpus", "query corpus directory")
	ref := flags.String("ref", "", "reference Prometheus base URL")
	cerberus := flags.String("cerberus", "", "cerberus base URL")
	end := flags.String("end", "", "evaluation instant, RFC 3339 (the seeded fixture's window end)")
	report := flags.String("report", "", "JSON report output path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *ref == "" || *cerberus == "" || *end == "" || *report == "" {
		return errors.New("-ref, -cerberus, -end and -report are all required")
	}
	evalTime, err := time.Parse(time.RFC3339, *end)
	if err != nil {
		return fmt.Errorf("-end: %w", err)
	}
	_, cases, err := querycorpus.Load(*source)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: requestTimeout}
	var results []caseResult
	failed := 0
	for _, c := range cases {
		if c.ExpectStatus == 0 {
			continue
		}
		r := caseResult{Query: c.Query, ExpectStatus: c.ExpectStatus, ExpectErrorType: c.ExpectErrorType}
		var refErr, cerbErr error
		r.RefStatus, r.RefErrorType, refErr = query(client, *ref, c.Query, evalTime)
		r.CerberusStatus, r.CerberusErrorType, cerbErr = query(client, *cerberus, c.Query, evalTime)
		if err := errors.Join(prefixErr("reference", refErr), prefixErr("cerberus", cerbErr)); err != nil {
			r.Detail = err.Error()
		}
		r.Pass = r.Detail == "" && r.RefStatus == c.ExpectStatus && r.RefErrorType == c.ExpectErrorType &&
			r.CerberusStatus == c.ExpectStatus && r.CerberusErrorType == c.ExpectErrorType
		if !r.Pass {
			failed++
			fmt.Fprintf(os.Stderr, "    [mismatch] %s: want %d %s; reference %d %s; cerberus %d %s %s\n",
				c.Query, c.ExpectStatus, c.ExpectErrorType, r.RefStatus, r.RefErrorType, r.CerberusStatus, r.CerberusErrorType, r.Detail)
		}
		results = append(results, r)
	}
	if len(results) == 0 {
		return errors.New("the corpus carries no case with expect_status; nothing was asserted")
	}
	raw, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*report, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	fmt.Fprintf(os.Stderr, "error-parity: %d case(s), %d mismatch(es)\n", len(results), failed)
	if failed > 0 {
		return fmt.Errorf("%d case(s) answered other than the corpus pins", failed)
	}
	return nil
}

// query sends q as an instant query at t and returns the HTTP status and
// the Prometheus envelope's errorType ("" on success).
func query(client *http.Client, base, q string, t time.Time) (int, string, error) {
	v := url.Values{}
	v.Set("query", q)
	v.Set("time", t.Format(time.RFC3339))
	resp, err := client.Get(base + "/api/v1/query?" + v.Encode())
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}
	var envelope struct {
		ErrorType string `json:"errorType"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return 0, "", fmt.Errorf("status %d, body is not a Prometheus envelope: %w", resp.StatusCode, err)
	}
	return resp.StatusCode, envelope.ErrorType, nil
}

// prefixErr names which backend a request error came from; nil stays nil.
func prefixErr(backend string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", backend, err)
}
