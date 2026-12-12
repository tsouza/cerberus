// Command declared-differences asks every query of the PromQL compatibility
// lane's declared-differences file (compatibility/prometheus/declared) of
// cerberus and of both reference servers, as an instant `/api/v1/query` at
// the lane's end time, and fails when any server's answer is not the one
// the file records. A declared difference is therefore re-proven on every
// run in both directions: cerberus still answers what it answers, and each
// reference still answers what it answers.
//
// With -record it rewrites the recorded answers of the declared queries
// from the live servers instead, for a reviewed change to the file; it
// never adds or removes a query, and it refuses to write an entry that no
// longer differs from any reference.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/tsouza/cerberus/compatibility/prometheus/declared"
)

// requestTimeout bounds one query against one server.
const requestTimeout = 60 * time.Second

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "declared-differences:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("declared-differences", flag.ContinueOnError)
	path := flags.String("declared", "compatibility/prometheus/declared-differences.json", "declared-differences file")
	cerberus := flags.String("cerberus", "http://localhost:29091", "cerberus base URL")
	stock := flags.String("stock", "http://localhost:29090", "reference Prometheus with default flags")
	unquoted := flags.String("unquoted-names", "http://localhost:29092", "reference Prometheus with promql-unquoted-utf8-names")
	end := flags.String("end", "", "evaluation time (RFC 3339), the lane's end time")
	record := flags.Bool("record", false, "rewrite the recorded answers from the live servers")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *end == "" {
		return errors.New("-end is required")
	}
	f, err := declared.Load(*path)
	if err != nil {
		return err
	}
	servers := map[string]string{declared.Cerberus: *cerberus, declared.Stock: *stock, declared.UnquotedNames: *unquoted}
	client := &http.Client{Timeout: requestTimeout}

	var drift int
	for i, d := range f.Differences {
		for name, base := range servers {
			got, err := ask(client, base, d.Query, *end)
			if err != nil {
				return fmt.Errorf("%s: %q: %w", name, d.Query, err)
			}
			if *record {
				f.Differences[i].Answers[name] = got
				continue
			}
			if want := d.Answers[name]; !got.Equal(want) {
				drift++
				gotJSON, _ := json.Marshal(got)
				wantJSON, _ := json.Marshal(want)
				fmt.Fprintf(stdout, "::error title=declared difference drifted::%s answers %q with %s; %s records %s\n", name, d.Query, gotJSON, *path, wantJSON)
			}
		}
	}
	if *record {
		return write(*path, f)
	}
	if drift > 0 {
		return fmt.Errorf("%d answer(s) differ from %s", drift, *path)
	}
	fmt.Fprintf(stdout, "declared-differences: %d queries answered as recorded by cerberus and both references\n", len(f.Differences))
	return nil
}

// ask runs query as an instant query at end against base.
func ask(client *http.Client, base, query, end string) (declared.Answer, error) {
	resp, err := client.PostForm(base+"/api/v1/query", url.Values{"query": {query}, "time": {end}}) //nolint:noctx // bounded by the client timeout
	if err != nil {
		return declared.Answer{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return declared.Answer{}, err
	}
	var env struct {
		Data  json.RawMessage `json:"data"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return declared.Answer{}, fmt.Errorf("decode %s: %w", body, err)
	}
	answer := declared.Answer{Status: resp.StatusCode, Error: env.Error}
	if resp.StatusCode == http.StatusOK {
		var compact bytes.Buffer
		if err := json.Compact(&compact, env.Data); err != nil {
			return declared.Answer{}, err
		}
		answer.Data = compact.Bytes()
	}
	return answer, nil
}

// write stores f at path after checking it still validates.
func write(path string, f declared.File) error {
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if _, err := declared.Load(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
