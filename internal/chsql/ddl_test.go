package chsql

import (
	"fmt"
	"testing"
	"time"
)

// renderFrag is a tiny helper: render a standalone Frag to its SQL string.
func renderFrag(f Frag) string {
	sql, _ := Render(f)
	return sql
}

// TestOnCluster pins the ON CLUSTER clause: the keyword plus a
// backtick-quoted cluster name, with embedded backticks doubled.
func TestOnCluster(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "prod", "ON CLUSTER `prod`"},
		{"with_dash", "ch-prod", "ON CLUSTER `ch-prod`"},
		{"embedded_backtick", "a`b", "ON CLUSTER `a``b`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderFrag(OnCluster(tc.in)); got != tc.want {
				t.Errorf("OnCluster(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestDatabaseEngineReplicated pins the Replicated database engine clause —
// the three string-literal args, single-quoted, with the server macros
// passed through verbatim.
func TestDatabaseEngineReplicated(t *testing.T) {
	got := renderFrag(DatabaseEngineReplicated("/clickhouse/databases/otel", "{shard}", "{replica}"))
	want := "Replicated('/clickhouse/databases/otel', '{shard}', '{replica}')"
	if got != want {
		t.Errorf("DatabaseEngineReplicated = %q; want %q", got, want)
	}
}

// TestEngineReplicatedMergeTree pins the BARE ReplicatedMergeTree table-engine
// clause — no arguments. This is the form a Replicated database requires: the
// database supplies the Keeper path / replica, and ClickHouse 24.8+ rejects
// explicit (path, replica) args there with code 36. A Replicated database does
// not auto-convert MergeTree, so this bare engine is what cerberus emits to
// replicate table DATA.
func TestEngineReplicatedMergeTree(t *testing.T) {
	got := renderFrag(EngineReplicatedMergeTree())
	want := "ReplicatedMergeTree"
	if got != want {
		t.Errorf("EngineReplicatedMergeTree = %q; want %q", got, want)
	}
}

// TestTableTTL pins the TTL clause across every rounding bucket and the
// no-TTL (nil Frag) case. The column is wrapped in toDateTime(...) as a
// bare identifier, matching the upstream template form.
func TestTableTTL(t *testing.T) {
	if f := TableTTL("TimeUnix", 0); f != nil {
		t.Errorf("TableTTL with d=0 must return nil, got %q", renderFrag(f))
	}
	if f := TableTTL("TimeUnix", -time.Hour); f != nil {
		t.Errorf("TableTTL with negative d must return nil, got %q", renderFrag(f))
	}
	cases := []struct {
		name string
		col  string
		d    time.Duration
		want string
	}{
		{"week", "Timestamp", 14 * 24 * time.Hour, "TTL toDateTime(Timestamp) + toIntervalWeek(2)"},
		{"day", "TimeUnix", 48 * time.Hour, "TTL toDateTime(TimeUnix) + toIntervalDay(2)"},
		// 90 days is not a whole number of weeks, so it stays in days.
		{"day_not_week", "TimeUnix", 90 * 24 * time.Hour, "TTL toDateTime(TimeUnix) + toIntervalDay(90)"},
		{"hour", "Timestamp", 3 * time.Hour, "TTL toDateTime(Timestamp) + toIntervalHour(3)"},
		{"minute", "Start", 90 * time.Minute, "TTL toDateTime(Start) + toIntervalMinute(90)"},
		{"second", "TimeUnix", 45 * time.Second, "TTL toDateTime(TimeUnix) + toIntervalSecond(45)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderFrag(TableTTL(tc.col, tc.d)); got != tc.want {
				t.Errorf("TableTTL(%q, %v) = %q; want %q", tc.col, tc.d, got, tc.want)
			}
		})
	}
}

// TestTableTTLTiered pins the hot/cold clause: ClickHouse takes ONE TTL clause
// per table whose actions are comma-separated, so the move rule and the delete
// rule land in the same clause, move first. The degenerate inputs are the
// backward-compatibility contract — with no volume or no move age the output
// must be byte-identical to TableTTL, because that is what every deployment
// that never configures tiering renders.
func TestTableTTLTiered(t *testing.T) {
	const (
		day      = 24 * time.Hour
		coldVol  = "cold"
		moveWeek = 7 * day
		keep30d  = 30 * day
	)
	cases := []struct {
		name      string
		col       string
		retention time.Duration
		moveAfter time.Duration
		volume    string
		want      string
	}{
		{
			name: "move_and_delete", col: "Timestamp",
			retention: keep30d, moveAfter: moveWeek, volume: coldVol,
			want: "TTL toDateTime(Timestamp) + toIntervalWeek(1) TO VOLUME 'cold', " +
				"toDateTime(Timestamp) + toIntervalDay(30) DELETE",
		},
		{
			name: "move_only_no_retention", col: "TimeUnix",
			retention: 0, moveAfter: moveWeek, volume: coldVol,
			want: "TTL toDateTime(TimeUnix) + toIntervalWeek(1) TO VOLUME 'cold'",
		},
		{
			// No volume: the move age alone cannot name a destination, so the
			// clause degrades to the retention-only form (implicit DELETE).
			name: "no_volume_degrades_to_delete_only", col: "Timestamp",
			retention: keep30d, moveAfter: moveWeek, volume: "",
			want: "TTL toDateTime(Timestamp) + toIntervalDay(30)",
		},
		{
			// No move age: same degradation, from the other side.
			name: "no_move_age_degrades_to_delete_only", col: "Start",
			retention: keep30d, moveAfter: 0, volume: coldVol,
			want: "TTL toDateTime(Start) + toIntervalDay(30)",
		},
		{
			// A volume name is a CH string literal, so an embedded quote is
			// escaped rather than closing the literal early.
			name: "volume_name_is_quoted_literal", col: "Timestamp",
			retention: 0, moveAfter: day, volume: "co'ld",
			want: `TTL toDateTime(Timestamp) + toIntervalDay(1) TO VOLUME 'co\'ld'`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderFrag(TableTTLTiered(tc.col, tc.retention, tc.moveAfter, tc.volume))
			if got != tc.want {
				t.Errorf("TableTTLTiered = %q; want %q", got, tc.want)
			}
		})
	}

	// Neither rule → no clause at all (nil), the same contract TableTTL has.
	if f := TableTTLTiered("Timestamp", 0, 0, coldVol); f != nil {
		t.Errorf("TableTTLTiered with no retention and no move age must be nil, got %q", renderFrag(f))
	}

	// The non-tiered path is byte-identical to TableTTL for every bucket, which
	// is what keeps existing deployments' DDL unchanged.
	for _, d := range []time.Duration{45 * time.Second, 90 * time.Minute, 3 * time.Hour, 90 * day, 14 * day} {
		plain := renderFrag(TableTTL("Timestamp", d))
		tiered := renderFrag(TableTTLTiered("Timestamp", d, 0, ""))
		if plain != tiered {
			t.Errorf("untiered TableTTLTiered(%v) = %q; want TableTTL's %q", d, tiered, plain)
		}
	}
}

// TestCreateDatabase pins the CREATE DATABASE statement builder across its
// fluent options: IF NOT EXISTS, ON CLUSTER, and a Replicated ENGINE. The
// database name is emitted bare (matching the established cerberus +
// upstream-exporter form) and the statement carries no positional args.
func TestCreateDatabase(t *testing.T) {
	cases := []struct {
		name string
		stmt *CreateDatabaseBuilder
		want string
	}{
		{
			"bare",
			CreateDatabase("otel"),
			"CREATE DATABASE otel",
		},
		{
			"if_not_exists",
			CreateDatabase("otel").IfNotExists(),
			"CREATE DATABASE IF NOT EXISTS otel",
		},
		{
			"default_db",
			CreateDatabase("default").IfNotExists(),
			"CREATE DATABASE IF NOT EXISTS default",
		},
		{
			"on_cluster",
			CreateDatabase("otel").IfNotExists().OnCluster("prod"),
			"CREATE DATABASE IF NOT EXISTS otel ON CLUSTER `prod`",
		},
		{
			"replicated_engine",
			CreateDatabase("otel").IfNotExists().Engine(
				DatabaseEngineReplicated("/clickhouse/databases/otel", "{shard}", "{replica}"),
			),
			"CREATE DATABASE IF NOT EXISTS otel ENGINE = Replicated('/clickhouse/databases/otel', '{shard}', '{replica}')",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// seriesProjectionBody is the curated proj_series body: one row per
// (MetricName, Attributes) carrying max(TimeUnix). It serves every windowless
// enumeration shape (label_values, label-names, __name__, cardinality). Built
// with the same typed QueryBuilder used for reads.
func seriesProjectionBody() *QueryBuilder {
	return NewQuery().
		Select(Col("MetricName"), Col("Attributes"), Call("max", Col("TimeUnix"))).
		GroupBy(Col("MetricName"), Col("Attributes"))
}

// metadataProjectionBody is the curated proj_metric_metadata body: one row per
// MetricName carrying any(MetricDescription)/any(MetricUnit) + max(TimeUnix),
// serving the windowless /api/v1/metadata listing.
func metadataProjectionBody() *QueryBuilder {
	return NewQuery().
		Select(Col("MetricName"), Call("any", Col("MetricDescription")), Call("any", Col("MetricUnit")), Call("max", Col("TimeUnix"))).
		GroupBy(Col("MetricName"))
}

// TestAlterTableAddProjection pins the ADD PROJECTION statement: the
// fully-qualified <db>.<table>, the idempotent IF NOT EXISTS guard, the
// projection body wrapped in exactly one pair of parentheses, and the
// optional ON CLUSTER clause. The statement carries no positional args.
func TestAlterTableAddProjection(t *testing.T) {
	cases := []struct {
		name string
		stmt *AddProjectionBuilder
		want string
	}{
		{
			"series_plain",
			AlterTableAddProjection("otel", "otel_metrics_gauge", "proj_series", seriesProjectionBody()),
			"ALTER TABLE otel.otel_metrics_gauge ADD PROJECTION IF NOT EXISTS proj_series " +
				"(SELECT `MetricName`, `Attributes`, max(`TimeUnix`) GROUP BY `MetricName`, `Attributes`)",
		},
		{
			"series_default_db",
			AlterTableAddProjection("default", "otel_metrics_sum", "proj_series", seriesProjectionBody()),
			"ALTER TABLE default.otel_metrics_sum ADD PROJECTION IF NOT EXISTS proj_series " +
				"(SELECT `MetricName`, `Attributes`, max(`TimeUnix`) GROUP BY `MetricName`, `Attributes`)",
		},
		{
			"metadata_on_cluster",
			AlterTableAddProjection("otel", "otel_metrics_histogram", "proj_metric_metadata", metadataProjectionBody()).OnCluster("prod"),
			"ALTER TABLE otel.otel_metrics_histogram ON CLUSTER `prod` ADD PROJECTION IF NOT EXISTS proj_metric_metadata " +
				"(SELECT `MetricName`, any(`MetricDescription`), any(`MetricUnit`), max(`TimeUnix`) GROUP BY `MetricName`)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableModifyColumn pins the MODIFY COLUMN statement: the optional
// <db>. qualifier, the idempotent IF EXISTS guard, the quoted column name, the
// caller's type fragment, and the optional ON CLUSTER clause. The statement
// carries no positional args, so RenderDDL accepts it.
func TestAlterTableModifyColumn(t *testing.T) {
	enum := TypeEnum8(EnumPair{Name: "ok", Value: 0}, EnumPair{Name: "error", Value: 1})
	cases := []struct {
		name string
		stmt *ModifyColumnBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableModifyColumn("", "cerberus_router_corpus", "exit_status", enum),
			"ALTER TABLE cerberus_router_corpus MODIFY COLUMN IF EXISTS `exit_status` " +
				"Enum8('ok' = 0, 'error' = 1)",
		},
		{
			"qualified_table",
			AlterTableModifyColumn("otel", "cerberus_router_corpus", "exit_status", enum),
			"ALTER TABLE otel.cerberus_router_corpus MODIFY COLUMN IF EXISTS `exit_status` " +
				"Enum8('ok' = 0, 'error' = 1)",
		},
		{
			"on_cluster",
			AlterTableModifyColumn("otel", "cerberus_router_corpus", "exit_status", enum).OnCluster("prod"),
			"ALTER TABLE otel.cerberus_router_corpus ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `exit_status` " +
				"Enum8('ok' = 0, 'error' = 1)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableModifyColumnCodec pins the codec-only MODIFY COLUMN statement
// (cerberus issue #2768): the optional <db>. qualifier, the idempotent IF
// EXISTS guard, the quoted column name, NO type (deliberately, unlike
// TestAlterTableModifyColumn's retyping shape), the CODEC(...) clause, and
// the optional ON CLUSTER clause. The statement carries no positional args,
// so RenderDDL accepts it.
func TestAlterTableModifyColumnCodec(t *testing.T) {
	doubleDeltaZSTD1 := Codec(BareIdent("DoubleDelta"), Call("ZSTD", InlineLit(1)))
	cases := []struct {
		name string
		stmt *ModifyColumnCodecBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableModifyColumnCodec("", "otel_metrics_gauge", "TimeUnix", doubleDeltaZSTD1),
			"ALTER TABLE otel_metrics_gauge MODIFY COLUMN IF EXISTS `TimeUnix` CODEC(DoubleDelta, ZSTD(1))",
		},
		{
			"qualified_table",
			AlterTableModifyColumnCodec("otel", "otel_metrics_gauge", "TimeUnix", doubleDeltaZSTD1),
			"ALTER TABLE otel.otel_metrics_gauge MODIFY COLUMN IF EXISTS `TimeUnix` CODEC(DoubleDelta, ZSTD(1))",
		},
		{
			"on_cluster",
			AlterTableModifyColumnCodec("otel", "otel_metrics_gauge", "TimeUnix", doubleDeltaZSTD1).OnCluster("prod"),
			"ALTER TABLE otel.otel_metrics_gauge ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `TimeUnix` CODEC(DoubleDelta, ZSTD(1))",
		},
		{
			"single_stage_no_args",
			AlterTableModifyColumnCodec("otel", "otel_logs", "Body", Codec(Call("ZSTD", InlineLit(3)))),
			"ALTER TABLE otel.otel_logs MODIFY COLUMN IF EXISTS `Body` CODEC(ZSTD(3))",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableModifyColumnTTL pins the column-TTL MODIFY COLUMN statement
// (cerberus issue #2769): the optional <db>. qualifier, the idempotent IF
// EXISTS guard, the quoted column name (a dotted Nested subcolumn name
// quoted as ONE identifier, not split into two), the REQUIRED type (unlike
// TestAlterTableModifyColumnCodec's codec-only shape — verified empirically
// that ClickHouse's MODIFY COLUMN TTL grammar rejects an omitted type), the
// TTL age expression (the SAME toDateTime(<col>) + toIntervalXxx(N) shape
// TableTTL renders for a table's own row-level TTL), and the optional ON
// CLUSTER clause. The statement carries no positional args, so RenderDDL
// accepts it.
func TestAlterTableModifyColumnTTL(t *testing.T) {
	cases := []struct {
		name string
		stmt *ModifyColumnTTLBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableModifyColumnTTL("", "otel_logs", "Body", BareIdent("String"), "Timestamp", 7*24*time.Hour),
			"ALTER TABLE otel_logs MODIFY COLUMN IF EXISTS `Body` String TTL toDateTime(Timestamp) + toIntervalWeek(1)",
		},
		{
			"qualified_table",
			AlterTableModifyColumnTTL("otel", "otel_logs", "Body", BareIdent("String"), "Timestamp", 7*24*time.Hour),
			"ALTER TABLE otel.otel_logs MODIFY COLUMN IF EXISTS `Body` String TTL toDateTime(Timestamp) + toIntervalWeek(1)",
		},
		{
			"on_cluster",
			AlterTableModifyColumnTTL("otel", "otel_logs", "Body", BareIdent("String"), "Timestamp", 7*24*time.Hour).OnCluster("prod"),
			"ALTER TABLE otel.otel_logs ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `Body` String TTL toDateTime(Timestamp) + toIntervalWeek(1)",
		},
		{
			"nested_subcolumn_dotted_name_single_identifier",
			AlterTableModifyColumnTTL("otel", "otel_traces", "Events.Attributes", BareIdent("Array(Map(LowCardinality(String), String))"), "Timestamp", 3*24*time.Hour),
			"ALTER TABLE otel.otel_traces MODIFY COLUMN IF EXISTS `Events.Attributes` Array(Map(LowCardinality(String), String)) TTL toDateTime(Timestamp) + toIntervalDay(3)",
		},
		{
			"non_exact_week_uses_finest_matching_interval",
			AlterTableModifyColumnTTL("", "otel_logs", "Body", BareIdent("String"), "Timestamp", 90*time.Minute),
			"ALTER TABLE otel_logs MODIFY COLUMN IF EXISTS `Body` String TTL toDateTime(Timestamp) + toIntervalMinute(90)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableModifyColumnTTL_PanicsOnNonPositiveTTL pins that a
// construction-time invalid ttl (<= 0) panics rather than silently
// rendering DDL ClickHouse would reject (or, worse, DDL that quietly means
// something other than what the caller asked for) — mirroring
// AlterTableAddIndex's granularity guard and AlterTableAddStatistics's
// empty-list guards.
func TestAlterTableModifyColumnTTL_PanicsOnNonPositiveTTL(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Hour} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("AlterTableModifyColumnTTL(ttl=%s) did not panic", ttl)
				}
			}()
			AlterTableModifyColumnTTL("", "otel_logs", "Body", BareIdent("String"), "Timestamp", ttl)
		}()
	}
}

// TestAlterTableModifyColumnRemoveTTL pins the column-TTL removal: the
// optional <db>. qualifier, the IF EXISTS guard, a dotted Nested subcolumn
// quoted as one identifier, and the optional ON CLUSTER clause.
func TestAlterTableModifyColumnRemoveTTL(t *testing.T) {
	cases := []struct {
		name string
		stmt *ModifyColumnRemoveTTLBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableModifyColumnRemoveTTL("", "otel_traces", "Events.Attributes"),
			"ALTER TABLE otel_traces MODIFY COLUMN IF EXISTS `Events.Attributes` REMOVE TTL",
		},
		{
			"qualified_table",
			AlterTableModifyColumnRemoveTTL("otel", "otel_traces", "Links.Attributes"),
			"ALTER TABLE otel.otel_traces MODIFY COLUMN IF EXISTS `Links.Attributes` REMOVE TTL",
		},
		{
			"on_cluster",
			AlterTableModifyColumnRemoveTTL("otel", "otel_traces", "Events.Attributes").OnCluster("prod"),
			"ALTER TABLE otel.otel_traces ON CLUSTER `prod` MODIFY COLUMN IF EXISTS `Events.Attributes` REMOVE TTL",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableAddColumn pins the ADD COLUMN statement: the optional <db>.
// qualifier, the idempotent IF NOT EXISTS guard, the quoted column name, the
// caller's type fragment, and the optional ON CLUSTER clause. The guard is IF
// NOT EXISTS (not MODIFY's IF EXISTS) because the statement exists precisely
// for the case where the column is absent. It carries no positional args, so
// RenderDDL accepts it.
func TestAlterTableAddColumn(t *testing.T) {
	u8 := TypeRaw("UInt8")
	cases := []struct {
		name string
		stmt *AddColumnBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableAddColumn("", "cerberus_router_corpus", "parallelism", u8),
			"ALTER TABLE cerberus_router_corpus ADD COLUMN IF NOT EXISTS `parallelism` UInt8",
		},
		{
			"qualified_table",
			AlterTableAddColumn("otel", "cerberus_router_corpus", "parallelism", u8),
			"ALTER TABLE otel.cerberus_router_corpus ADD COLUMN IF NOT EXISTS `parallelism` UInt8",
		},
		{
			"on_cluster",
			AlterTableAddColumn("otel", "cerberus_router_corpus", "parallelism", u8).OnCluster("prod"),
			"ALTER TABLE otel.cerberus_router_corpus ON CLUSTER `prod` " +
				"ADD COLUMN IF NOT EXISTS `parallelism` UInt8",
		},
		{
			"low_cardinality_type",
			AlterTableAddColumn("", "cerberus_router_corpus", "note", TypeLowCardinality(TypeRaw("String"))),
			"ALTER TABLE cerberus_router_corpus ADD COLUMN IF NOT EXISTS `note` LowCardinality(String)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableAddColumn_Default pins the DEFAULT clause AddColumnBuilder.Default
// adds (cerberus issue #2776): a materialized attribute column's ADD COLUMN
// carries `DEFAULT <mapCol>['<key>']` so ClickHouse computes it LAZILY for
// any row whose part predates the ALTER — see the method's own doc comment
// for the real-ClickHouse evidence this relies on.
func TestAlterTableAddColumn_Default(t *testing.T) {
	cases := []struct {
		name string
		stmt *AddColumnBuilder
		want string
	}{
		{
			"default_map_subscript",
			AlterTableAddColumn("otel", "otel_traces", "__cerberus_materialized_http.status_code", TypeLowCardinality(TypeRaw("String"))).
				Default(Subscript(Col("SpanAttributes"), InlineLit("http.status_code"))),
			"ALTER TABLE otel.otel_traces ADD COLUMN IF NOT EXISTS " +
				"`__cerberus_materialized_http.status_code` LowCardinality(String) " +
				"DEFAULT `SpanAttributes`['http.status_code']",
		},
		{
			"default_and_on_cluster",
			AlterTableAddColumn("otel", "otel_traces", "__cerberus_materialized_rpc.method", TypeLowCardinality(TypeRaw("String"))).
				OnCluster("prod").
				Default(Subscript(Col("SpanAttributes"), InlineLit("rpc.method"))),
			"ALTER TABLE otel.otel_traces ON CLUSTER `prod` " +
				"ADD COLUMN IF NOT EXISTS `__cerberus_materialized_rpc.method` LowCardinality(String) " +
				"DEFAULT `SpanAttributes`['rpc.method']",
		},
		{
			"no_default_unchanged",
			AlterTableAddColumn("", "cerberus_router_corpus", "parallelism", TypeRaw("UInt8")),
			"ALTER TABLE cerberus_router_corpus ADD COLUMN IF NOT EXISTS `parallelism` UInt8",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableMaterializeIndex pins the MATERIALIZE INDEX statement: the
// qualified (or bare) <db>.<table>, the bare index identifier, and the
// optional ON CLUSTER clause.
func TestAlterTableMaterializeIndex(t *testing.T) {
	cases := []struct {
		name string
		stmt *MaterializeIndexBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableMaterializeIndex("", "otel_metrics_gauge", "idx_attr_le"),
			"ALTER TABLE otel_metrics_gauge MATERIALIZE INDEX idx_attr_le",
		},
		{
			"qualified_table",
			AlterTableMaterializeIndex("otel", "otel_metrics_gauge", "idx_attr_le"),
			"ALTER TABLE otel.otel_metrics_gauge MATERIALIZE INDEX idx_attr_le",
		},
		{
			"on_cluster",
			AlterTableMaterializeIndex("otel", "otel_metrics_gauge", "idx_attr_le").OnCluster("prod"),
			"ALTER TABLE otel.otel_metrics_gauge ON CLUSTER `prod` MATERIALIZE INDEX idx_attr_le",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableMaterializeColumn pins the MATERIALIZE COLUMN statement
// (cerberus issue #2776): the fully-qualified (or bare) <db>.<table>, the
// bare column identifier (MATERIALIZE COLUMN has no IF NOT EXISTS-shaped
// guard — see the builder's own doc comment), and the optional ON CLUSTER
// clause. The statement carries no positional args.
func TestAlterTableMaterializeColumn(t *testing.T) {
	cases := []struct {
		name string
		stmt *MaterializeColumnBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableMaterializeColumn("", "otel_traces", "__cerberus_materialized_http.status_code"),
			"ALTER TABLE otel_traces MATERIALIZE COLUMN `__cerberus_materialized_http.status_code`",
		},
		{
			"qualified_table",
			AlterTableMaterializeColumn("otel", "otel_traces", "__cerberus_materialized_http.status_code"),
			"ALTER TABLE otel.otel_traces MATERIALIZE COLUMN `__cerberus_materialized_http.status_code`",
		},
		{
			"on_cluster",
			AlterTableMaterializeColumn("otel", "otel_traces", "__cerberus_materialized_http.status_code").OnCluster("prod"),
			"ALTER TABLE otel.otel_traces ON CLUSTER `prod` " +
				"MATERIALIZE COLUMN `__cerberus_materialized_http.status_code`",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableAddIndex pins the ADD INDEX statement: the fully-qualified
// (or bare) <db>.<table>, the idempotent IF NOT EXISTS guard, the indexed
// expression, the TYPE and GRANULARITY clauses, and the optional ON CLUSTER
// clause. The statement carries no positional args.
func TestAlterTableAddIndex(t *testing.T) {
	cases := []struct {
		name string
		stmt *AddIndexBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableAddIndex("", "otel_metrics_sum", "idx_agg_temporality", Col("AggregationTemporality"), "minmax", 1),
			"ALTER TABLE otel_metrics_sum ADD INDEX IF NOT EXISTS idx_agg_temporality `AggregationTemporality` TYPE minmax GRANULARITY 1",
		},
		{
			"qualified_table",
			AlterTableAddIndex("otel", "otel_metrics_histogram", "idx_agg_temporality", Col("AggregationTemporality"), "minmax", 1),
			"ALTER TABLE otel.otel_metrics_histogram ADD INDEX IF NOT EXISTS idx_agg_temporality `AggregationTemporality` TYPE minmax GRANULARITY 1",
		},
		{
			"on_cluster",
			AlterTableAddIndex("otel", "otel_metrics_sum", "idx_agg_temporality", Col("AggregationTemporality"), "minmax", 1).OnCluster("prod"),
			"ALTER TABLE otel.otel_metrics_sum ON CLUSTER `prod` " +
				"ADD INDEX IF NOT EXISTS idx_agg_temporality `AggregationTemporality` TYPE minmax GRANULARITY 1",
		},
		{
			"different_granularity",
			AlterTableAddIndex("", "otel_metrics_sum", "idx_agg_temporality", Col("AggregationTemporality"), "minmax", 4),
			"ALTER TABLE otel_metrics_sum ADD INDEX IF NOT EXISTS idx_agg_temporality `AggregationTemporality` TYPE minmax GRANULARITY 4",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableAddIndex_RejectsNonPositiveGranularity pins the
// construction-time guard on GRANULARITY: 0 or negative is not a valid
// ClickHouse skip-index clause, so AlterTableAddIndex must panic rather than
// let a caller render DDL ClickHouse would reject at apply time.
func TestAlterTableAddIndex_RejectsNonPositiveGranularity(t *testing.T) {
	for _, g := range []int{0, -1} {
		t.Run(fmt.Sprintf("granularity_%d", g), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("AlterTableAddIndex(granularity=%d) did not panic", g)
				}
			}()
			AlterTableAddIndex("", "otel_metrics_sum", "idx_agg_temporality", Col("AggregationTemporality"), "minmax", g)
		})
	}
}

// TestAlterTableDropIndex pins the DROP INDEX statement: the fully-qualified
// (or bare) <db>.<table>, the idempotent IF EXISTS guard, the index name,
// and the optional ON CLUSTER clause. The statement carries no positional
// args.
func TestAlterTableDropIndex(t *testing.T) {
	cases := []struct {
		name string
		stmt *DropIndexBuilder
		want string
	}{
		{
			"unqualified_table",
			AlterTableDropIndex("", "otel_logs", "idx_lower_body"),
			"ALTER TABLE otel_logs DROP INDEX IF EXISTS idx_lower_body",
		},
		{
			"qualified_table",
			AlterTableDropIndex("otel", "otel_logs", "idx_lower_body"),
			"ALTER TABLE otel.otel_logs DROP INDEX IF EXISTS idx_lower_body",
		},
		{
			"on_cluster",
			AlterTableDropIndex("otel", "otel_logs", "idx_lower_body").OnCluster("prod"),
			"ALTER TABLE otel.otel_logs ON CLUSTER `prod` DROP INDEX IF EXISTS idx_lower_body",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableAddStatistics pins the ADD STATISTICS statement: the
// fully-qualified (or bare) <db>.<table>, the idempotent IF NOT EXISTS
// guard, the bare (no-parens) comma-separated column and TYPE lists, and the
// optional ON CLUSTER clause. The statement carries no positional args.
func TestAlterTableAddStatistics(t *testing.T) {
	cases := []struct {
		name string
		stmt *AddStatisticsBuilder
		want string
	}{
		{
			"unqualified_table_single_column_single_type",
			AlterTableAddStatistics("", "otel_traces", []string{"Duration"}, []string{"minmax"}),
			"ALTER TABLE otel_traces ADD STATISTICS IF NOT EXISTS `Duration` TYPE minmax",
		},
		{
			"qualified_table_multi_column_multi_type",
			AlterTableAddStatistics("otel", "otel_metrics_sum", []string{"ServiceName", "MetricName"}, []string{"minmax", "uniq"}),
			"ALTER TABLE otel.otel_metrics_sum ADD STATISTICS IF NOT EXISTS `ServiceName`, `MetricName` TYPE minmax, uniq",
		},
		{
			"on_cluster",
			AlterTableAddStatistics("otel", "otel_traces", []string{"Duration"}, []string{"minmax", "uniq", "tdigest"}).OnCluster("prod"),
			"ALTER TABLE otel.otel_traces ON CLUSTER `prod` " +
				"ADD STATISTICS IF NOT EXISTS `Duration` TYPE minmax, uniq, tdigest",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.stmt.SQL(); got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestAlterTableAddStatistics_RejectsEmptyLists pins the construction-time
// guard: ClickHouse's grammar requires both the column list and the TYPE
// list non-empty, so AlterTableAddStatistics must panic rather than let a
// caller render DDL ClickHouse would reject at apply time.
func TestAlterTableAddStatistics_RejectsEmptyLists(t *testing.T) {
	cases := []struct {
		name    string
		columns []string
		types   []string
	}{
		{"empty_columns", nil, []string{"minmax"}},
		{"empty_types", []string{"Duration"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("AlterTableAddStatistics(columns=%v, types=%v) did not panic", tc.columns, tc.types)
				}
			}()
			AlterTableAddStatistics("", "otel_traces", tc.columns, tc.types)
		})
	}
}

// TestQueryBuilderHaving pins the HAVING clause render: it follows GROUP BY,
// precedes ORDER BY, and AND-joins multiple conditions. HAVING (not WHERE) is
// what lets the metric-name enumeration route to the aggregating projection.
func TestQueryBuilderHaving(t *testing.T) {
	sql, args := NewQuery().
		Select(As(Col("MetricName"), "value")).
		From(Col("otel_metrics_gauge")).
		GroupBy(Col("MetricName")).
		Having(Gte(Call("max", Col("TimeUnix")), InlineLit(int64(1700000000)))).
		OrderBy(Col("value"), false).
		Build()
	want := "SELECT `MetricName` AS `value` FROM `otel_metrics_gauge` GROUP BY `MetricName` " +
		"HAVING max(`TimeUnix`) >= 1700000000 ORDER BY `value`"
	if sql != want {
		t.Errorf("Build() = %q; want %q", sql, want)
	}
	if len(args) != 0 {
		t.Errorf("inline HAVING must bind no args, got %v", args)
	}

	multi, _ := NewQuery().
		Select(Col("MetricName")).
		From(Col("t")).
		GroupBy(Col("MetricName")).
		Having(
			Gte(Call("max", Col("TimeUnix")), InlineLit(int64(1))),
			Lte(Call("min", Col("TimeUnix")), InlineLit(int64(2))),
		).
		Build()
	wantMulti := "SELECT `MetricName` FROM `t` GROUP BY `MetricName` " +
		"HAVING max(`TimeUnix`) >= 1 AND min(`TimeUnix`) <= 2"
	if multi != wantMulti {
		t.Errorf("multi-HAVING Build() = %q; want %q", multi, wantMulti)
	}
}

// TestRenderDDL_PanicsOnBoundArg locks the DDL no-bindings invariant: a
// fragment that binds a positional `?` (here via Lit) must panic rather
// than silently drop the binding and emit an unfillable `?` into the DDL.
// This is what makes the DDL render path safe to return a bare string.
func TestRenderDDL_PanicsOnBoundArg(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("RenderDDL must panic when the fragment binds positional args")
		}
	}()
	_ = RenderDDL(Lit(5)) // Lit emits a `?` and binds 5 — illegal in DDL
}

// TestRenderDDL_InlineValuesOK confirms the legitimate DDL path: inline
// values (InlineLit / Call) bind nothing, so RenderDDL returns the text
// without panicking.
func TestRenderDDL_InlineValuesOK(t *testing.T) {
	if got := RenderDDL(Call("toIntervalDay", InlineLit(int64(2)))); got != "toIntervalDay(2)" {
		t.Errorf("RenderDDL = %q; want toIntervalDay(2)", got)
	}
}

// TestCreateTableDatabase pins CreateTableBuilder's Database() qualifier:
// unset renders the bare table name (the pre-existing optcorpus shape),
// set renders `<db>.<table>`.
func TestCreateTableDatabase(t *testing.T) {
	cols := []ColumnDef{{Name: "a", Type: TypeRaw("String")}}
	unqualified := CreateTable("t").IfNotExists().Columns(cols...).Engine(EngineMergeTree()).SQL()
	wantUnqualified := "CREATE TABLE IF NOT EXISTS t (`a` String) ENGINE = MergeTree"
	if unqualified != wantUnqualified {
		t.Errorf("unqualified SQL() = %q; want %q", unqualified, wantUnqualified)
	}

	qualified := CreateTable("t").Database("otel").IfNotExists().Columns(cols...).Engine(EngineMergeTree()).SQL()
	wantQualified := "CREATE TABLE IF NOT EXISTS otel.t (`a` String) ENGINE = MergeTree"
	if qualified != wantQualified {
		t.Errorf("qualified SQL() = %q; want %q", qualified, wantQualified)
	}
}

// TestEngineDistributed pins the Distributed-engine clause (cerberus issue
// #3077): three single-quoted string-literal args (cluster, database, LOCAL
// table) mirroring DatabaseEngineReplicated's own convention, plus the
// sharding-key Frag rendered as a bare expression (unquoted).
func TestEngineDistributed(t *testing.T) {
	got := renderFrag(EngineDistributed("bwc_cluster", "otel", "otel_metrics_sum_local", Call("rand")))
	want := "Distributed('bwc_cluster', 'otel', 'otel_metrics_sum_local', rand())"
	if got != want {
		t.Errorf("EngineDistributed = %q; want %q", got, want)
	}
}

// TestEngineDistributed_ColumnShardingKey pins that an arbitrary expression
// Frag (not just a bare function call) renders unquoted as the fourth
// argument — the sharding key is SQL, never a string literal.
func TestEngineDistributed_ColumnShardingKey(t *testing.T) {
	got := renderFrag(EngineDistributed("c", "db", "t_local", Call("cityHash64", Col("TraceId"))))
	want := "Distributed('c', 'db', 't_local', cityHash64(`TraceId`))"
	if got != want {
		t.Errorf("EngineDistributed = %q; want %q", got, want)
	}
}

// TestCreateTableOnCluster pins CreateTableBuilder.OnCluster: the same
// backtick-quoted ON CLUSTER clause CreateDatabaseBuilder.OnCluster renders,
// placed between the table name and the column list.
func TestCreateTableOnCluster(t *testing.T) {
	cols := []ColumnDef{{Name: "a", Type: TypeRaw("String")}}
	got := CreateTable("t").Database("otel").IfNotExists().OnCluster("bwc_cluster").
		Columns(cols...).Engine(EngineMergeTree()).SQL()
	want := "CREATE TABLE IF NOT EXISTS otel.t ON CLUSTER `bwc_cluster` (`a` String) ENGINE = MergeTree"
	if got != want {
		t.Errorf("SQL() = %q; want %q", got, want)
	}
}

// TestCreateTableAs pins the `CREATE TABLE x AS y` shape (cerberus issue
// #3077's Distributed wrapper table): no column list at all — As suppresses
// it entirely, even when Columns was also called, since the two are mutually
// exclusive ClickHouse syntax.
func TestCreateTableAs(t *testing.T) {
	got := CreateTable("otel_metrics_sum").Database("otel").IfNotExists().OnCluster("bwc_cluster").
		As("otel", "otel_metrics_sum_local").
		Engine(EngineDistributed("bwc_cluster", "otel", "otel_metrics_sum_local", Call("rand"))).
		SQL()
	want := "CREATE TABLE IF NOT EXISTS otel.otel_metrics_sum ON CLUSTER `bwc_cluster` " +
		"AS otel.otel_metrics_sum_local ENGINE = Distributed('bwc_cluster', 'otel', 'otel_metrics_sum_local', rand())"
	if got != want {
		t.Errorf("SQL() = %q; want %q", got, want)
	}

	// As wins over a Columns call that also happens to be set — no stray
	// "(...)" clause survives alongside AS.
	withColumns := CreateTable("t").Columns(ColumnDef{Name: "a", Type: TypeRaw("String")}).
		As("", "src").Engine(EngineMergeTree()).SQL()
	wantWithColumns := "CREATE TABLE t AS src ENGINE = MergeTree"
	if withColumns != wantWithColumns {
		t.Errorf("SQL() with both Columns and As = %q; want %q", withColumns, wantWithColumns)
	}

	// Unqualified As (database "").
	unqualified := CreateTable("t").As("", "src").SQL()
	wantUnqualified := "CREATE TABLE t AS src"
	if unqualified != wantUnqualified {
		t.Errorf("unqualified As SQL() = %q; want %q", unqualified, wantUnqualified)
	}
}

// TestDropTable pins DropTableBuilder across the shapes internal/optcorpus
// quotes as the engine-mismatch remedy: unqualified (the connection's own
// database), database-qualified, and carrying the ON CLUSTER clause a classic
// distributed-DDL deployment needs so the DROP reaches every node rather than
// repairing one of N.
//
// The cluster name is asserted BACKTICK-QUOTED, including one that needs the
// quotes. That is the whole reason this statement is built rather than
// concatenated: the remedy is a statement an operator pastes, and an unquoted
// name would come back as one they cannot run.
func TestDropTable(t *testing.T) {
	for _, tc := range []struct {
		name     string
		database string
		table    string
		cluster  string
		want     string
	}{
		{
			name:  "unqualified",
			table: "cerberus_router_corpus",
			want:  "DROP TABLE cerberus_router_corpus",
		},
		{
			name:     "database-qualified",
			database: "otel",
			table:    "cerberus_router_corpus",
			want:     "DROP TABLE otel.cerberus_router_corpus",
		},
		{
			name:    "on-cluster",
			table:   "cerberus_router_corpus",
			cluster: "bwc_cluster",
			want:    "DROP TABLE cerberus_router_corpus ON CLUSTER `bwc_cluster`",
		},
		{
			name:    "on-cluster-name-needing-quotes",
			table:   "cerberus_router_corpus",
			cluster: "prod cluster",
			want:    "DROP TABLE cerberus_router_corpus ON CLUSTER `prod cluster`",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DropTable(tc.database, tc.table).OnCluster(tc.cluster).SQL()
			if got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}

// TestEngineAggregatingMergeTree pins the bare AggregatingMergeTree /
// ReplicatedAggregatingMergeTree engine clauses — no positional arguments,
// mirroring EngineMergeTree / EngineReplicatedMergeTree.
func TestEngineAggregatingMergeTree(t *testing.T) {
	if got := renderFrag(EngineAggregatingMergeTree()); got != "AggregatingMergeTree" {
		t.Errorf("EngineAggregatingMergeTree = %q; want AggregatingMergeTree", got)
	}
	if got := renderFrag(EngineReplicatedAggregatingMergeTree()); got != "ReplicatedAggregatingMergeTree" {
		t.Errorf("EngineReplicatedAggregatingMergeTree = %q; want ReplicatedAggregatingMergeTree", got)
	}
}

// deltaPrefixMVBody builds a small representative aggregate SELECT — the
// same shape internal/deltaprefix and internal/schema/ddl compose for the
// real DELTA-prefix table — reused by TestCreateMaterializedView and
// TestInsertSelect below.
func deltaPrefixMVBody() *QueryBuilder {
	return NewQuery().
		Select(
			Col("MetricName"),
			Col("Attributes"),
			As(Call("toStartOfDay", Col("TimeUnix")), "BucketStart"),
			As(Call("sum", Col("Value")), "PartialSum"),
		).
		From(Qual("otel", "otel_metrics_sum")).
		Where(Eq(Col("AggregationTemporality"), InlineLit(int64(1)))).
		GroupBy(Col("MetricName"), Col("Attributes"), Call("toStartOfDay", Col("TimeUnix")))
}

// TestCreateMaterializedView pins the CREATE MATERIALIZED VIEW ... TO ...
// AS ... shape: the optional <db>. qualifier on the view's own name, the
// idempotent IF NOT EXISTS guard, the optional ON CLUSTER clause, the
// <db>.<table> TO target, and the bare (unparenthesized) SELECT body. The
// statement carries no positional args (the body uses only InlineLit), so
// RenderDDL accepts it.
func TestCreateMaterializedView(t *testing.T) {
	wantBody := "SELECT `MetricName`, `Attributes`, toStartOfDay(`TimeUnix`) AS `BucketStart`, " +
		"sum(`Value`) AS `PartialSum` FROM `otel`.`otel_metrics_sum` WHERE `AggregationTemporality` = 1 " +
		"GROUP BY `MetricName`, `Attributes`, toStartOfDay(`TimeUnix`)"

	got := CreateMaterializedView("otel_metrics_sum_delta_prefix_mv").
		Database("otel").
		IfNotExists().
		To("otel", "otel_metrics_sum_delta_prefix").
		As(deltaPrefixMVBody()).
		SQL()
	want := "CREATE MATERIALIZED VIEW IF NOT EXISTS otel.otel_metrics_sum_delta_prefix_mv " +
		"TO otel.otel_metrics_sum_delta_prefix AS " + wantBody
	if got != want {
		t.Errorf("SQL() = %q; want %q", got, want)
	}

	gotCluster := CreateMaterializedView("v").
		IfNotExists().
		OnCluster("prod").
		To("", "t").
		As(NewQuery().Select(Col("a")).From(Col("t"))).
		SQL()
	wantCluster := "CREATE MATERIALIZED VIEW IF NOT EXISTS v ON CLUSTER `prod` TO t AS SELECT `a` FROM `t`"
	if gotCluster != wantCluster {
		t.Errorf("clustered SQL() = %q; want %q", gotCluster, wantCluster)
	}
}

// TestCreateMaterializedView_RefreshEveryMinutes pins the `REFRESH EVERY
// <n> MINUTE` clause's exact position in the statement — between the
// optional ON CLUSTER clause and the TO target, matching ClickHouse's own
// grammar (cerberus issue #2770) — and that a non-positive n panics rather
// than silently omitting the clause.
func TestCreateMaterializedView_RefreshEveryMinutes(t *testing.T) {
	got := CreateMaterializedView("loki_label_catalog_mv").
		Database("otel").
		IfNotExists().
		RefreshEveryMinutes(5).
		To("otel", "loki_label_catalog").
		As(NewQuery().Select(Col("LabelKey")).From(Col("otel_logs"))).
		SQL()
	want := "CREATE MATERIALIZED VIEW IF NOT EXISTS otel.loki_label_catalog_mv REFRESH EVERY 5 MINUTE " +
		"TO otel.loki_label_catalog AS SELECT `LabelKey` FROM `otel_logs`"
	if got != want {
		t.Errorf("SQL() = %q; want %q", got, want)
	}

	gotCluster := CreateMaterializedView("v").
		OnCluster("prod").
		RefreshEveryMinutes(10).
		To("", "t").
		As(NewQuery().Select(Col("a")).From(Col("t"))).
		SQL()
	wantCluster := "CREATE MATERIALIZED VIEW v ON CLUSTER `prod` REFRESH EVERY 10 MINUTE TO t AS SELECT `a` FROM `t`"
	if gotCluster != wantCluster {
		t.Errorf("clustered SQL() = %q; want %q", gotCluster, wantCluster)
	}

	defer func() {
		if recover() == nil {
			t.Fatal("RefreshEveryMinutes(0) did not panic")
		}
	}()
	CreateMaterializedView("v").RefreshEveryMinutes(0)
}

// TestCreateMaterializedView_PanicsWithoutToOrAs pins the fail-fast guard:
// calling SQL() without To(...) or without As(...) must panic naming the
// missing call, rather than silently rendering a `TO  AS ...` statement
// with an empty target identifier (invalid SQL ClickHouse would only
// reject at apply time) or nil-dereferencing inside frag's writeInto call.
func TestCreateMaterializedView_PanicsWithoutToOrAs(t *testing.T) {
	t.Run("missing_To", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("SQL() without To(...) did not panic")
			}
		}()
		CreateMaterializedView("v").As(NewQuery().Select(Col("a")).From(Col("t"))).SQL()
	})
	t.Run("missing_As", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("SQL() without As(...) did not panic")
			}
		}()
		CreateMaterializedView("v").To("", "t").SQL()
	})
}

// TestInsertSelect pins the INSERT INTO ... (<cols>) <SELECT ...> shape,
// including the case that actually motivates the builder: a body carrying a
// real positional `?` binding (Lit), which Build() must surface in its args
// return rather than dropping — the DML counterpart of RenderDDL's
// no-bindings assertion for the CREATE/ALTER builders.
func TestInsertSelect(t *testing.T) {
	sql, args := InsertSelect(
		"otel", "otel_metrics_sum_delta_prefix",
		[]string{"MetricName", "Attributes", "BucketStart", "PartialSum"},
		deltaPrefixMVBody(),
	).Build()
	want := "INSERT INTO otel.otel_metrics_sum_delta_prefix (`MetricName`, `Attributes`, `BucketStart`, `PartialSum`) " +
		"SELECT `MetricName`, `Attributes`, toStartOfDay(`TimeUnix`) AS `BucketStart`, sum(`Value`) AS `PartialSum` " +
		"FROM `otel`.`otel_metrics_sum` WHERE `AggregationTemporality` = 1 " +
		"GROUP BY `MetricName`, `Attributes`, toStartOfDay(`TimeUnix`)"
	if sql != want {
		t.Errorf("Build() sql = %q; want %q", sql, want)
	}
	if len(args) != 0 {
		t.Errorf("inline-only body must bind no args, got %v", args)
	}

	body := NewQuery().
		Select(Col("MetricName")).
		From(Qual("otel", "otel_metrics_sum")).
		Where(Lt(Col("TimeUnix"), Lit(int64(1700000000))))
	sqlBound, argsBound := InsertSelect("otel", "t", []string{"MetricName"}, body).Build()
	wantBound := "INSERT INTO otel.t (`MetricName`) SELECT `MetricName` FROM `otel`.`otel_metrics_sum` WHERE `TimeUnix` < ?"
	if sqlBound != wantBound {
		t.Errorf("bound Build() sql = %q; want %q", sqlBound, wantBound)
	}
	if len(argsBound) != 1 || argsBound[0] != int64(1700000000) {
		t.Errorf("bound Build() args = %v; want [1700000000]", argsBound)
	}

	unqualified, _ := InsertSelect("", "t", []string{"a"}, NewQuery().Select(Col("a")).From(Col("t"))).Build()
	wantUnqualified := "INSERT INTO t (`a`) SELECT `a` FROM `t`"
	if unqualified != wantUnqualified {
		t.Errorf("unqualified Build() sql = %q; want %q", unqualified, wantUnqualified)
	}
}

// TestDropView pins DropViewBuilder: IF EXISTS always present (the drop is
// part of an idempotent re-provision), optional database qualifier, and a
// backtick-quoted ON CLUSTER clause.
func TestDropView(t *testing.T) {
	for _, tc := range []struct {
		name     string
		database string
		view     string
		cluster  string
		want     string
	}{
		{
			name: "unqualified",
			view: "otel_metrics_sum_downsample_tier_mv",
			want: "DROP VIEW IF EXISTS otel_metrics_sum_downsample_tier_mv",
		},
		{
			name:     "database-qualified",
			database: "otel",
			view:     "otel_metrics_sum_downsample_tier_mv",
			want:     "DROP VIEW IF EXISTS otel.otel_metrics_sum_downsample_tier_mv",
		},
		{
			name:    "on-cluster-name-needing-quotes",
			view:    "otel_metrics_sum_downsample_tier_mv",
			cluster: "prod cluster",
			want:    "DROP VIEW IF EXISTS otel_metrics_sum_downsample_tier_mv ON CLUSTER `prod cluster`",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := DropView(tc.database, tc.view).OnCluster(tc.cluster).SQL()
			if got != tc.want {
				t.Errorf("SQL() = %q; want %q", got, tc.want)
			}
		})
	}
}
