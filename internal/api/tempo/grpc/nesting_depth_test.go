package grpc_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tsouza/cerberus/internal/thirdparty/tempopb"
)

// grpcDeepInputBytes is the length of the deep inputs sent over gRPC: the
// server's default 4 MiB message limit, less room for the request's other
// fields.
const grpcDeepInputBytes = 4<<20 - 1<<10

// TestDeepTagQueryNarrowsNothingOverGRPC sends a `q` of nearly 4 MiB of `(`
// to the V2 tag-discovery RPCs. Before the parser's nesting-depth bound it
// overflowed the goroutine stack, which kills the process. Reference Tempo
// narrows nothing for a tag query that does not parse
// (pkg/traceql/lenient_extract.go's ExtractConditionGroups), so each RPC
// answers what it answers with no query, down to the SQL.
func TestDeepTagQueryNarrowsNothingOverGRPC(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("(", grpcDeepInputBytes)
	rpcs := map[string]func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) any{
		"SearchTagsV2": func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) any {
			stream, err := c.SearchTagsV2(ctx, &tempopb.SearchTagsRequest{Scope: "span", Query: query, Start: 1778580000, End: 1778583600})
			if err != nil {
				t.Fatalf("open stream: %v", err)
			}
			frames, err := recvAll[tempopb.SearchTagsV2Response](t, stream)
			if err != nil {
				t.Fatalf("recv: %v", err)
			}
			return frames
		},
		"SearchTagValuesV2": func(ctx context.Context, t *testing.T, c tempopb.StreamingQuerierClient, query string) any {
			stream, err := c.SearchTagValuesV2(ctx, &tempopb.SearchTagValuesRequest{TagName: "span.http.method", Query: query, Start: 1778580000, End: 1778583600})
			if err != nil {
				t.Fatalf("open stream: %v", err)
			}
			frames, err := recvAll[tempopb.SearchTagValuesV2Response](t, stream)
			if err != nil {
				t.Fatalf("recv: %v", err)
			}
			return frames
		},
	}
	for name, call := range rpcs {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			t.Cleanup(cancel)
			baseQ := &fakeQuerier{strings: []string{"GET"}}
			base := call(ctx, t, newTagsTestServer(t, baseQ), "")
			deepQ := &fakeQuerier{strings: []string{"GET"}}
			got := call(ctx, t, newTagsTestServer(t, deepQ), deep)
			if !reflect.DeepEqual(base, got) {
				t.Errorf("deep query changed the answer:\n  no query: %v\n      deep: %v", base, got)
			}
			if strings.Join(deepQ.lastSQLs, "\n") != strings.Join(baseQ.lastSQLs, "\n") {
				t.Errorf("deep query narrowed the lookup:\n  no query: %v\n      deep: %v", baseQ.lastSQLs, deepQ.lastSQLs)
			}
		})
	}
}

// TestDeepTagNameAnswersOverGRPC sends a tag name of nearly 4 MiB of `(` to
// the V1 SearchTagValues RPC. Reference Tempo's V1 route never parses the
// name (pkg/api/search_tags.go enforces TraceQL on V2 only) and looks it up
// as it stands; cerberus looks a name its parser rejects up as a bare key,
// so the stream ends cleanly with the lookup's values.
func TestDeepTagNameAnswersOverGRPC(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	q := &fakeQuerier{strings: []string{"GET"}}
	stream, err := newTagsTestServer(t, q).SearchTagValues(ctx, &tempopb.SearchTagValuesRequest{
		TagName: strings.Repeat("(", grpcDeepInputBytes), Start: 1778580000, End: 1778583600,
	})
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	frames, err := recvAll[tempopb.SearchTagValuesResponse](t, stream)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if len(frames) != 1 || len(frames[0].GetTagValues()) != 1 || frames[0].GetTagValues()[0] != "GET" {
		t.Errorf("frames: got %v; want one frame answering the lookup's value GET", frames)
	}
}
