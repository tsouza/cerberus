// Command parse-parity sends every query of the generated parse corpus
// (compatibility/prometheus/parseparity.Corpus) to a live reference
// Prometheus and to cerberus, on /api/v1/query, /query_range, /parse_query
// and /format_query, and requires the two answers to agree on the verdict,
// the HTTP status, the errorType, the error text and the formatted query
// (parseparity.Compare). It is the live half of the parse-response gate
// whose in-process half is test/regression's
// TestPromQLParseResponsesMatchThePinnedParser.
//
// Two answers may differ only where cerberus's parser options and the
// reference server's read the query differently: the in-process model
// (parseparity.Model) built with each server's options predicts the
// difference, and test/regression's TestPromQLParserOptionsMatchTheReferences
// requires every such option difference to be recorded with its issue. The
// driver also checks the model against the live reference, so an in-process
// gate built on a model that has drifted from the server fails here.
//
// It is a hard-failing driver, like cmd/error-parity: a mismatch exits
// non-zero after the JSON report is written.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/tsouza/cerberus/compatibility/prometheus/parseparity"
	"github.com/tsouza/cerberus/internal/promql/promparse"
)

// requestTimeout bounds one request to one backend.
const requestTimeout = 30 * time.Second

// workers is how many requests the driver keeps in flight.
const workers = 4

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "parse-parity: %v\n", err)
		os.Exit(1)
	}
}

// result is one (endpoint, query) outcome, as written to the report.
type result struct {
	Endpoint  parseparity.Endpoint `json:"endpoint"`
	Query     string               `json:"query"`
	Reference parseparity.Answer   `json:"reference"`
	Cerberus  parseparity.Answer   `json:"cerberus"`
	// Divergences are the fields cerberus answers differently.
	Divergences []parseparity.Divergence `json:"divergences,omitempty"`
	// OptionDifference marks divergences the two servers' parser options
	// predict: a recorded difference, not a failure.
	OptionDifference bool `json:"optionDifference,omitempty"`
	// ModelDivergences are the fields on which the in-process model
	// predicts the live reference wrongly.
	ModelDivergences []parseparity.Divergence `json:"modelDivergences,omitempty"`
	Detail           string                   `json:"detail,omitempty"`
	Pass             bool                     `json:"pass"`
}

func run(args []string) error {
	flags := flag.NewFlagSet("parse-parity", flag.ContinueOnError)
	ref := flags.String("ref", "", "reference Prometheus base URL")
	service := flags.String("ref-service", "", "the reference's compose service, whose --enable-feature flags set its parser options")
	compose := flags.String("compose", "compatibility/prometheus/docker-compose.yml", "compose file declaring -ref-service")
	cerberus := flags.String("cerberus", "", "cerberus base URL")
	report := flags.String("report", "", "JSON report output path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *ref == "" || *service == "" || *cerberus == "" || *report == "" {
		return errors.New("-ref, -ref-service, -cerberus and -report are all required")
	}
	flagOptions, _, err := parseparity.FlagOptions()
	if err != nil {
		return err
	}
	serverOpts, err := parseparity.ServerParserOptions(*compose, *service, flagOptions)
	if err != nil {
		return err
	}
	server := parseparity.NewModel(serverOpts)
	cerberusModel := parseparity.NewModel(promparse.Options())
	client := &http.Client{Timeout: requestTimeout}

	type job struct {
		ep    parseparity.Endpoint
		query string
	}
	jobs := make(chan job)
	results := make(chan result)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range jobs {
				results <- compare(client, *ref, *cerberus, server, cerberusModel, j.ep, j.query)
			}
		})
	}
	go func() {
		for _, q := range parseparity.Corpus() {
			for _, ep := range parseparity.Endpoints {
				jobs <- job{ep, q}
			}
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	var all []result
	failed, decided := 0, 0
	for r := range results {
		switch {
		case !r.Pass:
			failed++
			fmt.Fprintf(os.Stderr, "    [mismatch] %s %q: cerberus %v; model %v %s\n", r.Endpoint, r.Query, r.Divergences, r.ModelDivergences, r.Detail)
		case r.OptionDifference:
			decided++
		}
		all = append(all, r)
	}
	raw, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*report, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	fmt.Fprintf(os.Stderr, "parse-parity: %d request(s), %d mismatch(es), %d recorded option difference(s)\n", len(all), failed, decided)
	if failed > 0 {
		return fmt.Errorf("%d request(s) answered other than the reference", failed)
	}
	return nil
}

// compare asks both backends query on ep and judges the answers.
func compare(client *http.Client, ref, cerberus string, server, cerberusModel *parseparity.Model, ep parseparity.Endpoint, query string) result {
	r := result{Endpoint: ep, Query: query}
	ctx := context.Background()
	var refErr, cerbErr error
	r.Reference, refErr = parseparity.Ask(ctx, client, ref, ep, query)
	r.Cerberus, cerbErr = parseparity.Ask(ctx, client, cerberus, ep, query)
	if err := errors.Join(prefixErr("reference", refErr), prefixErr("cerberus", cerbErr)); err != nil {
		r.Detail = err.Error()
		return r
	}
	predicted := server.Predict(ep, query)
	r.ModelDivergences = parseparity.Compare(ep, r.Reference, predicted)
	r.Divergences = parseparity.Compare(ep, r.Reference, r.Cerberus)
	if len(r.Divergences) > 0 {
		r.OptionDifference = len(parseparity.Compare(ep, predicted, cerberusModel.Predict(ep, query))) > 0
	}
	r.Pass = len(r.ModelDivergences) == 0 && (len(r.Divergences) == 0 || r.OptionDifference)
	return r
}

// prefixErr names which backend a request error came from; nil stays nil.
func prefixErr(backend string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", backend, err)
}
