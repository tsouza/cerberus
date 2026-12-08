//go:build chdb

package grpc_test

import (
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tsouza/cerberus/internal/chclienttest"
	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// TestSearchHintClauses_GRPC pins reference Tempo's hint grammar on the gRPC
// Search RPC: a query may carry several `with()` clauses (`root: root
// hints`), and a hint value takes no minus sign (`hint: IDENTIFIER EQ
// static`), which Tempo answers as a parse error.
func TestSearchHintClauses_GRPC(t *testing.T) {
	c := chclienttest.NewChDB(t)
	c.Seed(t, conditionGroupsSeed)
	client, cleanup := dialChDBSearchServer(t, c)
	t.Cleanup(cleanup)
	//nolint:gosec // the fixture window is bounded well under 2^32 seconds.
	start, end := uint32(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC).Unix()), uint32(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC).Unix())

	search := func(q string) ([]string, error) {
		stream, err := client.Search(context.Background(), &tempopb.SearchRequest{Query: q, Limit: 20, Start: start, End: end})
		if err != nil {
			return nil, err
		}
		var ids []string
		for {
			f, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			for _, tr := range f.Traces {
				ids = append(ids, tr.TraceID)
			}
		}
		sort.Strings(ids)
		return ids, nil
	}

	ids, err := search(`{ } with (a = 1) with (b = 2)`)
	if err != nil {
		t.Fatalf("several hint clauses: %v, want an answer", err)
	}
	if got, want := strings.Join(ids, " "), "a0000000000000000000000000000aa1 a0000000000000000000000000000aa2"; got != want {
		t.Errorf("several hint clauses: traces %q, want %q", got, want)
	}

	const negative = "parse error at line 1, col 22: syntax error: unexpected -"
	_, err = search(`{ .a = 1 } with (a = -1)`)
	var st interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &st) || st.GRPCStatus().Code() != codes.InvalidArgument || !strings.Contains(st.GRPCStatus().Message(), negative) {
		t.Errorf("negative hint value: err %v, want InvalidArgument carrying %q", err, negative)
	}
}
