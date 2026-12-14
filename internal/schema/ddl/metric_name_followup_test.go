package ddl

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const followUpTable = "otel_metrics_sum"

var followUpALTERs = []string{"ALTER TABLE otel.otel_metrics_sum ADD PROJECTION IF NOT EXISTS a"}

func newTestFollowUp(poll time.Duration) FollowUp {
	return FollowUp{
		cfg:    Config{Database: "otel"},
		tables: []deferredTable{{table: followUpTable, statements: followUpALTERs}},
		poll:   poll,
	}
}

// TestFollowUpRun_MutationReadFailureRetries pins that a failed read of the
// MetricName mutations holds every table back, warns, and is retried on the
// next poll: the ALTERs run only once a read succeeds.
func TestFollowUpRun_MutationReadFailureRetries(t *testing.T) {
	logs := captureWarnings(t)
	rc := &recordingConn{queryErr: errors.New("code: 210, connection refused")}
	var reports [][]string
	newTestFollowUp(time.Millisecond).Run(context.Background(), rc, func(pending []string) {
		reports = append(reports, pending)
		if pending != nil && len(rc.execs) != 0 {
			t.Errorf("deferred ALTERs ran after a failed mutation read: %v", rc.execs)
		}
		rc.queryErr = nil
	})
	if want := [][]string{{followUpTable}, nil}; !slices.EqualFunc(reports, want, slices.Equal) {
		t.Errorf("reports = %v, want %v", reports, want)
	}
	if !slices.Equal(rc.execs, followUpALTERs) {
		t.Errorf("execs = %v, want %v", rc.execs, followUpALTERs)
	}
	if want := "could not read the MetricName mutations"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning lacks %q; log:\n%s", want, logs.String())
	}
}

// TestFollowUpRun_WarnsOnAFailingMutation pins that a mutation reporting a
// latest_fail_reason is warned about with that reason, and its table's ALTERs
// stay held until it is done.
func TestFollowUpRun_WarnsOnAFailingMutation(t *testing.T) {
	logs := captureWarnings(t)
	const reason = "Code: 241. DB::Exception: Memory limit exceeded"
	rc := &recordingConn{metricNameMutating: map[string][]string{followUpTable: {reason, reason}}, mutatingReads: 1}
	newTestFollowUp(time.Millisecond).Run(context.Background(), rc, func(pending []string) {
		if pending != nil && len(rc.execs) != 0 {
			t.Errorf("deferred ALTERs ran while the mutation was failing: %v", rc.execs)
		}
	})
	if !slices.Equal(rc.execs, followUpALTERs) {
		t.Errorf("execs = %v, want %v", rc.execs, followUpALTERs)
	}
	out := logs.String()
	if !strings.Contains(out, "is failing") || strings.Count(out, reason) != 1 {
		t.Errorf("want one failing-mutation warning carrying the reason once; log:\n%s", out)
	}
}

// TestFollowUpRun_StopsWhenTheContextEnds pins that Run returns as soon as
// its context ends while it waits, without running the held ALTERs and
// without reporting the work done.
func TestFollowUpRun_StopsWhenTheContextEnds(t *testing.T) {
	rc := &recordingConn{metricNameMutating: map[string][]string{followUpTable: {""}}, mutatingReads: 1 << 20}
	ctx, cancel := context.WithCancel(t.Context())
	var reports [][]string
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestFollowUp(time.Hour).Run(ctx, rc, func(pending []string) {
			reports = append(reports, pending)
			cancel()
		})
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("Run did not return after its context ended")
	}
	if want := [][]string{{followUpTable}}; !slices.EqualFunc(reports, want, slices.Equal) {
		t.Errorf("reports = %v, want %v", reports, want)
	}
	if len(rc.execs) != 0 {
		t.Errorf("execs = %v, want none", rc.execs)
	}
}

// TestRetypeRefusal pins each reason a table is reported rather than
// retyped, and that an eligible table is not refused.
func TestRetypeRefusal(t *testing.T) {
	lc, str := lcStringType, plainStringType
	for _, tt := range []struct {
		name  string
		table metricNameTable
		want  string
	}{
		{name: "eligible", table: metricNameTable{types: []string{str}, engines: []string{mergeTreeEngine}}},
		{name: "types_disagree", table: metricNameTable{types: []string{str, lc}, engines: []string{mergeTreeEngine}}, want: "hosts disagree on its type (String, LowCardinality(String)), report only"},
		{name: "engines_disagree", table: metricNameTable{types: []string{str}, engines: []string{mergeTreeEngine, replicatedMergeTreeEngine}}, want: "hosts disagree on its engine (MergeTree, ReplicatedMergeTree), report only"},
		{name: "other_engine", table: metricNameTable{types: []string{str}, engines: []string{"Log"}}, want: "Log engine, report only"},
		{name: "blocked", table: metricNameTable{types: []string{str}, engines: []string{mergeTreeEngine}, blockers: []string{"proj_series"}}, want: "read by proj_series"},
		{name: "mutating", table: metricNameTable{types: []string{str}, engines: []string{replicatedMergeTreeEngine}, mutating: true}, want: "a MetricName mutation is still running on it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := retypeRefusal(tt.table, lc); got != tt.want {
				t.Errorf("retypeRefusal = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestProjectionNames_UnterminatedQuote pins that a CREATE statement cut off
// inside a quoted token yields the projections read before it and no more.
func TestProjectionNames_UnterminatedQuote(t *testing.T) {
	create := "CREATE TABLE otel.t (`MetricName` String, PROJECTION p (SELECT MetricName), `x String COMMENT 'PROJECTION q ("
	if got, want := projectionNames(create), []string{"p"}; !slices.Equal(got, want) {
		t.Errorf("projectionNames = %q, want %q", got, want)
	}
}
