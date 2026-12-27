package chclient

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chproto "github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/tsouza/cerberus/internal/chopt"
)

// nativeRevision is the native-protocol revision nativeBalancer speaks: one
// with settings sent as strings and none of the later packets a client expects.
const nativeRevision = 54441

// nativeBalancer is a TCP load balancer and the ClickHouse servers behind it in
// one: connection k reaches servers[k%len(servers)]. A server answers every
// statement with its identity and version, and refuses one that carries the
// setting refuses names. One that breaks closes the connection after the row,
// before the end of the statement.
type nativeBalancer struct {
	addr    string
	servers []nativeServer
	conns   atomic.Int64
}

type nativeServer struct {
	id      string
	refuses string
	breaks  bool
}

func startNativeBalancer(t *testing.T, servers ...nativeServer) *nativeBalancer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	b := &nativeBalancer{addr: ln.Addr().String(), servers: servers}
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			server := b.servers[int(b.conns.Add(1)-1)%len(b.servers)]
			serving.Go(func() {
				defer func() { _ = conn.Close() }()
				if err := server.serve(conn); err != nil && !isBrokenConnError(err) {
					t.Errorf("native server %s: %v", server.id, err)
				}
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		serving.Wait()
	})
	return b
}

// serve answers one connection until the client closes it.
func (s nativeServer) serve(conn net.Conn) error {
	r := chproto.NewReader(conn)
	var out chproto.Buffer
	flush := func() error {
		_, err := conn.Write(out.Buf)
		out.Reset()
		return err
	}
	if _, err := r.UVarInt(); err != nil {
		return err
	}
	var hello chproto.ClientHello
	if err := hello.Decode(r); err != nil {
		return err
	}
	(&chproto.ServerHello{Name: "ClickHouse", Major: 26, Minor: 8, Patch: 36, Revision: nativeRevision, Timezone: "UTC"}).EncodeAware(&out, nativeRevision)
	if err := flush(); err != nil {
		return err
	}
	for {
		code, err := r.UVarInt()
		if err != nil {
			return err
		}
		if chproto.ClientCode(code) != chproto.ClientCodeQuery {
			return fmt.Errorf("client packet %d; want a query", code)
		}
		var query chproto.Query
		if err := query.DecodeAware(r, nativeRevision); err != nil {
			return err
		}
		// The empty block that ends every query's external tables.
		if _, err := r.UVarInt(); err != nil {
			return err
		}
		var data chproto.ClientData
		if err := data.DecodeAware(r, nativeRevision); err != nil {
			return err
		}
		var block chproto.Block
		if err := block.DecodeBlock(r, nativeRevision, nil); err != nil {
			return err
		}
		if err := s.answer(&out, query); err != nil {
			return err
		}
		if err := flush(); err != nil || s.breaks {
			return err
		}
	}
}

func (s nativeServer) answer(out *chproto.Buffer, query chproto.Query) error {
	for _, setting := range query.Settings {
		if setting.Key == s.refuses {
			chproto.ServerCodeException.Encode(out)
			(&chproto.Exception{
				Code:    chproto.ErrReadonly,
				Name:    "DB::Exception",
				Message: "Setting " + s.refuses + " should not be changed",
			}).EncodeAware(out, nativeRevision)
			return nil
		}
	}
	chproto.ServerCodeData.Encode(out)
	out.PutString("")
	id, version := new(chproto.ColStr), new(chproto.ColStr)
	id.Append(s.id)
	version.Append("26.8.36.3")
	input := []chproto.InputColumn{{Name: "id", Data: id}, {Name: "version", Data: version}}
	block := chproto.Block{Info: chproto.BlockInfo{BucketNum: -1}, Columns: len(input), Rows: 1}
	if err := block.EncodeBlock(out, nativeRevision, input); err != nil {
		return err
	}
	if !s.breaks {
		chproto.ServerCodeEndOfStream.Encode(out)
	}
	return nil
}

// TestProbeFleet_VerdictsStayWithTheirServerBehindABalancer probes a balancer
// over a refusing server and an open one, with a connection lifetime that has
// always passed, so a pooled connection is replaced between any two statements.
// Each verdict must be recorded against the server that gave it, whichever
// server the pass reaches first.
func TestProbeFleet_VerdictsStayWithTheirServerBehindABalancer(t *testing.T) {
	t.Parallel()
	refusing := nativeServer{id: replicaA, refuses: SettingExperimentalTSGridAggregate}
	open := nativeServer{id: replicaB}
	for _, tc := range []struct {
		name    string
		servers []nativeServer
		want    map[string]map[string]chopt.Capability
	}{
		// The refusal closes the first connection; the next reaches the open server.
		{"refusing server first", []nativeServer{refusing, open}, map[string]map[string]chopt.Capability{
			replicaA: {CanaryTSGrid: chopt.CapabilityForbidden},
			replicaB: {CanaryResultCache: chopt.CapabilityAvailable},
		}},
		{"open server first", []nativeServer{open, refusing}, map[string]map[string]chopt.Capability{
			replicaB: {CanaryTSGrid: chopt.CapabilityAvailable, CanaryResultCache: chopt.CapabilityAvailable},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := startNativeBalancer(t, tc.servers...)
			cfg := Config{Addr: b.addr, Protocol: clickhouse.Native, BreakerDisabled: true, ConnMaxLifetime: time.Nanosecond}

			pass := ProbeFleet(context.Background(), cfg, "", nil, TSGridCanary(), ResultCacheCanary())

			if got := verdictsByServer(pass.Nodes); !pass.Complete || len(pass.Unattributed) != 0 || !maps.EqualFunc(got, tc.want, maps.Equal) {
				t.Errorf("verdicts by server = %v, unattributed %v, complete=%v; want %v, none, complete", got, pass.Unattributed, pass.Complete, tc.want)
			}
			if got := b.conns.Load(); got != int64(len(tc.want)) {
				t.Errorf("the pass opened %d connections; want one per server it ran on, %d", got, len(tc.want))
			}
		})
	}
}

// TestHeldConn_DialsAgainAfterItsRowsFail: a connection that breaks while a
// statement's rows are read is not held for the next statement.
func TestHeldConn_DialsAgainAfterItsRowsFail(t *testing.T) {
	t.Parallel()
	next := nativeServer{id: replicaB}
	// The client kills the statement it lost over a connection of its own.
	b := startNativeBalancer(t, nativeServer{id: replicaA, breaks: true}, next, next)
	c, err := newHeldClient(Config{Addr: b.addr, BreakerDisabled: true})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = c.Close() }()
	if node, err := c.ProbeNode(context.Background()); err == nil {
		t.Fatalf("the statement whose rows break answered %+v; want an error", node)
	}
	node, err := c.ProbeNode(context.Background())
	if err != nil || node.ID != replicaB {
		t.Fatalf("the next statement answered %+v, %v; want server %s", node, err, replicaB)
	}
}

// poolRelease is the driver's message when a statement hands its connection
// back to the pool.
const poolRelease = "connection released to pool"

// releaseHold is a log handler that keeps the driver's pool from taking a
// connection back until let is closed.
type releaseHold struct {
	slog.Handler
	let chan struct{}
}

func newReleaseHold() releaseHold {
	return releaseHold{
		Handler: slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}),
		let:     make(chan struct{}),
	}
}

func (h releaseHold) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h releaseHold) WithGroup(string) slog.Handler      { return h }
func (h releaseHold) Handle(_ context.Context, r slog.Record) error {
	if r.Message == poolRelease {
		<-h.let
	}
	return nil
}

// TestHeldConn_DialsOnceWhereThePoolDialsTwice runs two statements one after
// the other while the driver is held between the end of a statement's rows and
// the return of its connection to the pool. The pool dials a second connection
// for the second statement; a held connection serves both.
func TestHeldConn_DialsOnceWhereThePoolDialsTwice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		open  func(*clickhouse.Options) (driver.Conn, error)
		conns int64
	}{
		{"pool", clickhouse.Open, 2},
		{"held", func(o *clickhouse.Options) (driver.Conn, error) { return openHeldConn(o) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := startNativeBalancer(t, nativeServer{id: replicaA})
			hold := newReleaseHold()
			opts := buildOptions(Config{Addr: b.addr})
			opts.Logger = slog.New(hold)
			conn, err := tc.open(opts)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = conn.Close() }()
			defer close(hold.let)
			c := newWithConn(conn)
			for i := range 2 {
				if _, err := c.ProbeNode(context.Background()); err != nil {
					t.Fatalf("statement %d: %v", i+1, err)
				}
			}
			if got := b.conns.Load(); got != tc.conns {
				t.Errorf("two statements opened %d connections; want %d", got, tc.conns)
			}
		})
	}
}
