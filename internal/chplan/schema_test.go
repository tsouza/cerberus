package chplan

import (
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestRowTypeEveryNode(t *testing.T) {
	roles := []Column{{Name: "name", Role: RoleMetricName}, {Name: "labels", Role: RoleAttributes}, {Name: "time", Role: RoleTimestamp}, {Name: "value", Role: RoleValue}}
	scan := &Scan{Table: "samples", Columns: []string{"name", "labels", "time", "value"}, Roles: roles}
	key := &ColumnRef{Name: "labels"}
	groups := []Expr{key}
	grid := &RangeWindowGridNative{Input: scan, GroupBy: groups, TimestampColumn: "time", ValueColumn: "value"}
	traceRoles := []Column{{Name: "trace", Role: RoleTraceID}, {Name: "span", Role: RoleSpanID}, {Name: "parent", Role: RoleParentSpanID}}
	traces := &Scan{Table: "spans", Columns: []string{"trace", "span", "parent"}, Roles: traceRoles}
	canonical := Schema{Columns: roles}
	groupValue := Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "value", Role: RoleValue}}}
	hist := histogramColumns()
	cases := []struct {
		node Node
		want Schema
	}{
		{scan, canonical},
		{&OneRow{}, Schema{Columns: []Column{{Name: "1"}}}},
		{&StepGrid{}, Schema{Columns: []Column{{Name: "anchor_ts", Role: RoleAnchor}}}},
		{&Filter{Input: scan}, canonical},
		{&Limit{Input: scan}, canonical},
		{&OrderBy{Input: scan}, canonical},
		{&SearchTraceLimit{Input: traces}, Schema{Columns: traceRoles}},
		{&ChosenTraces{Rank: traces, Overlap: TraceOverlap{TraceIDColumn: "TraceId"}}, Schema{Columns: []Column{{Name: "TraceId", Role: RoleTraceID}}}},
		{&TraceLookupFilter{Input: traces, Lookups: []Node{scan}, Predicate: &LitBool{V: true}}, Schema{Columns: traceRoles}},
		{&MetricsSecondStage{Input: scan}, canonical},
		{&TopK{Input: scan, Columns: []string{"labels", "value"}}, groupValue},
		{&Project{Input: scan, Projections: []Projection{{Expr: key}, {Expr: &LitInt{V: 1}, Alias: "value"}}}, groupValue},
		{&Aggregate{Input: scan, GroupBy: groups, AggFuncs: []AggFunc{{Fn: FnSum, Alias: "value"}}}, groupValue},
		{&CrossJoin{Left: scan, Right: &StepGrid{}}, Schema{Columns: append(slices.Clone(roles), Column{Name: "anchor_ts", Role: RoleAnchor})}},
		{&UnionAll{Inputs: []Node{scan, scan}}, canonical},
		{&SetOperation{Left: traces, Right: traces}, Schema{Columns: traceRoles}},
		{&NestedSetAnnotate{Input: traces}, Schema{Columns: append(slices.Clone(traceRoles), Column{Name: NestedSetLeftColumn}, Column{Name: NestedSetRightColumn}, Column{Name: NestedSetParentColumn})}},
		{&RangeLWR{Input: scan, MetricNameCol: "name", AttributesCol: "labels", TimestampCol: "time", ValueCol: "value"}, canonical},
		{&RangeWindowStaleResample{Input: scan}, canonical},
		{&VectorJoin{Left: scan, Right: scan, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, canonical},
		{&VectorSetOp{Left: scan, Right: scan, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, canonical},
		{&NaryVectorSetOp{Arms: []Node{scan, scan}, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, canonical},
		{&InfoJoin{Input: scan, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, canonical},
		{&HistogramProjection{Input: scan, GroupBy: groups}, Schema{Columns: append([]Column{{Name: "labels", Role: RoleAttributes}}, hist...)}},
		{&HistogramQuantile{Input: scan, GroupBy: groups}, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "Value", Role: RoleValue}}}},
		{&HistogramQuantileNative{Input: scan, GroupBy: groups}, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "Value", Role: RoleValue}}}},
		{&HistogramQuantiles{Histogram: &HistogramQuantile{Input: scan, GroupBy: groups}}, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "Value", Role: RoleValue}}}},
		{&HistogramQuantilesNative{Histogram: &HistogramQuantileNative{Input: scan, GroupBy: groups}}, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "Value", Role: RoleValue}}}},
		{&AbsentOverTime{Input: scan, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, canonical},
		{grid, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "anchor_ts", Role: RoleAnchor}, {Name: "time", Role: RoleTimestamp}, {Name: "value", Role: RoleValue}}}},
		{&RangeWindowGridNativeInstant{Input: scan, GroupBy: groups, ValueColumn: "value"}, groupValue},
		{&RangeWindow{Input: scan, GroupBy: groups, ValueColumn: "value"}, groupValue},
		{&RangeBucketFanout{Input: scan, GroupBy: groups, AnchorAlias: "anchor", AggFuncs: []AggFunc{{Alias: "value"}}}, Schema{Columns: []Column{{Name: "anchor", Role: RoleAnchor}, {Name: "labels", Role: RoleAttributes}, {Name: "value", Role: RoleValue}}}},
		{&RangeBucketGridNative{Input: scan, GroupBy: groups, AnchorAlias: "anchor", BucketCountsCol: "counts", ExplicitBoundsCol: "bounds"}, Schema{Columns: []Column{{Name: "anchor", Role: RoleAnchor}, {Name: "labels", Role: RoleAttributes}, {Name: "counts", Role: RoleHistogramField, HistogramField: HistogramFieldBucketCounts}, {Name: "bounds", Role: RoleHistogramField, HistogramField: HistogramFieldExplicitBounds}}}},
		{&RangeWindowGridNativeVectorAgg{Input: grid, GroupBy: groups, GroupByAliases: []string{"labels"}, AnchorAlias: "time"}, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "anchor_ts", Role: RoleAnchor}, {Name: "time", Role: RoleTimestamp}, {Name: "value", Role: RoleValue}}}},
		{&MetricsAggregate{Inner: scan, GroupBy: groups, ValueAlias: "value"}, groupValue},
		{&MetricsHistogramOverTime{Inner: scan, GroupBy: groups, ValueAlias: "value"}, Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "__bucket"}, {Name: "value", Role: RoleValue}}}},
		{&MetricsCompare{Inner: traces}, Schema{Columns: []Column{{Name: "is_selection"}, {Name: "attr"}, {Name: "val"}, {Name: "Value", Role: RoleValue}}}},
		{&StructuralJoin{Left: traces, Right: traces, TraceIDColumn: "trace", SpanIDColumn: "span", ParentSpanIDColumn: "parent"}, Schema{Columns: traceRoles}},
	}
	// Payload joins use deliberately opaque names: their public outputs are
	// qualified intermediate fields, not directly forwardable sample columns.
	hj := &HistogramVectorJoin{Left: scan, Right: scan, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time"}
	hjNames := []string{"name", "labels", "time", "HistogramScale", "HistogramCount", "HistogramSum", "HistogramZeroCount", "HistogramZeroThreshold", "HistogramPositiveOffset", "HistogramPositiveBucketCounts", "HistogramNegativeOffset", "HistogramNegativeBucketCounts"}
	wantJoin := func(prefix string, names []string) Schema {
		out := Schema{}
		for _, name := range names {
			for _, side := range []string{"L", "R"} {
				out.Columns = append(out.Columns, Column{Name: prefix + "_" + side + "_" + name})
			}
		}
		return out
	}
	cases = append(cases, struct {
		node Node
		want Schema
	}{hj, wantJoin("_hq", hjNames)})
	mixedNames := []string{"name", "labels", "time", "value"}
	for _, c := range hist {
		mixedNames = append(mixedNames, c.Name)
	}
	mixedNames = append(mixedNames, MixedDiscriminatorColumn)
	cases = append(cases, struct {
		node Node
		want Schema
	}{&MixedVectorJoin{Left: scan, Right: scan, MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, wantJoin("_mvj", mixedNames)})
	hf := Schema{Columns: append([]Column(nil), roles[:len(roles)-1]...)}
	for _, name := range hjNames[len(roles)-1:] {
		hf.Columns = append(hf.Columns, roleColumn(name, Schema{}, nil))
	}
	hf.Columns = append(hf.Columns, Column{Name: "value", Role: RoleValue})
	cases = append(cases, struct {
		node Node
		want Schema
	}{&HistogramFloatVectorJoin{MetricNameColumn: "name", AttributesColumn: "labels", TimestampColumn: "time", ValueColumn: "value"}, hf})
	covered := map[string]bool{}
	for _, tc := range cases {
		name := reflect.TypeOf(tc.node).Elem().Name()
		covered[name] = true
		t.Run(name, func(t *testing.T) {
			if got := tc.node.RowType(); !got.Equal(tc.want) {
				t.Fatalf("RowType = %#v; want %#v", got, tc.want)
			}
		})
	}
	assertCoversEverySealedKind(t, nodeMarkerMethod, covered, "RowType cases", "add an output-schema assertion")
}

func TestNestedSetAnnotateRowTypePreservesChildIdentityRoles(t *testing.T) {
	t.Parallel()
	child := &Project{
		Input: &Scan{Table: "source"},
		Projections: []Projection{
			{Expr: &ColumnRef{Name: "physical_trace"}, Alias: "child_trace"},
			{Expr: &ColumnRef{Name: "physical_span"}, Alias: "child_span"},
		},
		Roles: []Column{
			{Name: "child_trace", Role: RoleTraceID},
			{Name: "child_span", Role: RoleSpanID},
		},
	}
	got := (&NestedSetAnnotate{
		Input:         child,
		TraceIDColumn: "lookup_trace",
		SpanIDColumn:  "lookup_span",
	}).RowType()
	want := Schema{Columns: []Column{
		{Name: "child_trace", Role: RoleTraceID},
		{Name: "child_span", Role: RoleSpanID},
		{Name: NestedSetLeftColumn},
		{Name: NestedSetRightColumn},
		{Name: NestedSetParentColumn},
	}}
	if !got.Equal(want) {
		t.Fatalf("RowType = %#v, want %#v", got, want)
	}
}

func TestHistogramProjectionRowTypeDeclaresCanonicalRoles(t *testing.T) {
	t.Parallel()

	h := &HistogramProjection{
		Input: &OneRow{},
		GroupBy: []Expr{
			&LitString{V: "metric"},
			&LitString{V: "labels"},
			&LitString{V: "time"},
			&LitFloat{V: 0},
		},
		GroupByAliases:   []string{"source_name", "source_labels", "source_time", "source_value"},
		MetricNameColumn: "source_name",
		AttributesColumn: "source_labels",
		TimestampColumn:  "source_time",
		ValueColumn:      "source_value",
	}

	want := sampleSchema("source_name", "source_labels", "source_time", "source_value")
	want.Columns = append(want.Columns, histogramColumns()...)
	if got := h.RowType(); !got.Equal(want) {
		t.Fatalf("HistogramProjection.RowType() = %#v, want %#v", got, want)
	}
	if got := h.RowType().SampleKind(); got != SampleKindHistogram {
		t.Fatalf("HistogramProjection sample kind = %s, want %s", got, SampleKindHistogram)
	}
}

func TestRowTypeDeclarations(t *testing.T) {
	roles := []Column{{Name: "renamed_value", Role: RoleValue}, {Name: "renamed_labels", Role: RoleAttributes}}
	p := &Project{Input: &OneRow{}, Roles: roles, Projections: []Projection{{Expr: &LitInt{V: 1}, Alias: "renamed_value"}}}
	if got := p.RowType(); !got.Equal(Schema{Columns: roles[:1]}) {
		t.Fatalf("synthesized output: %#v", got)
	}
	clone := CloneNode(p).(*Project)
	clone.Roles[0].Role = RoleOpaque
	if p.Equal(clone) || p.Roles[0].Role != RoleValue {
		t.Fatal("declaration not isolated in clone/equality")
	}
	if got := (&Project{Input: p, Projections: []Projection{{Expr: &ColumnRef{Name: "renamed_value"}, Alias: "private"}}}).RowType(); got.Has(RoleValue) {
		t.Fatal("private alias inherited a public value role")
	}
	open := (&Scan{Table: "samples", Roles: roles}).RowType()
	if !open.Open || !open.Equal(Schema{Columns: roles, Open: true}) {
		t.Fatalf("open scan: %#v", open)
	}
}

func TestProjectRowTypeAlignedDeclarations(t *testing.T) {
	roles := []Column{{Name: "value", Role: RoleValue}, {Name: "opaque", Role: RoleOpaque}}
	aligned := &Project{
		Input: &OneRow{},
		Roles: roles,
		Projections: []Projection{
			{Expr: &LitInt{V: 1}, Alias: "value"},
			{Expr: &LitInt{V: 2}, Alias: "opaque"},
		},
	}
	got := aligned.RowType()
	if !got.Equal(Schema{Columns: roles}) {
		t.Fatalf("aligned declarations: %#v", got)
	}
	got.Columns[0].Role = RoleOpaque
	if aligned.Roles[0].Role != RoleValue {
		t.Fatal("RowType schema aliases the Project role declarations")
	}

	for _, tc := range []struct {
		name        string
		roles       []Column
		projections []Projection
		want        Schema
	}{
		{
			name:        "partial_roles",
			roles:       roles[:1],
			projections: aligned.Projections,
			want:        Schema{Columns: []Column{roles[0], {Name: "opaque"}}},
		},
		{
			name:        "mismatched_order",
			roles:       []Column{roles[1], roles[0]},
			projections: aligned.Projections,
			want:        Schema{Columns: roles},
		},
		{
			name:  "duplicate_names",
			roles: []Column{{Name: "duplicate", Role: RoleValue}, {Name: "duplicate", Role: RoleAttributes}},
			projections: []Projection{
				{Expr: &LitInt{V: 1}, Alias: "duplicate"},
				{Expr: &LitInt{V: 2}, Alias: "duplicate"},
			},
			want: Schema{Columns: []Column{{Name: "duplicate", Role: RoleValue}, {Name: "duplicate", Role: RoleValue}}},
		},
		{
			name:        "unnamed_role",
			roles:       []Column{{Role: RoleDiscriminator}},
			projections: []Projection{{Expr: &LitInt{V: 1}}},
			want:        Schema{Columns: []Column{{}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := &Project{Input: &OneRow{}, Roles: tc.roles, Projections: tc.projections}
			if got := project.RowType(); !got.Equal(tc.want) {
				t.Fatalf("RowType = %#v; want %#v", got, tc.want)
			}
		})
	}
}

func TestRowTypeWindowBranches(t *testing.T) {
	input := &Scan{Columns: []string{"labels", "time", "extra"}, Roles: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "time", Role: RoleTimestamp}}}
	r := &RangeWindow{Input: input, GroupBy: []Expr{&ColumnRef{Name: "labels"}}, ValueColumn: "value", TimestampColumn: "anchor_ts", OuterRange: time.Minute, Identity: true}
	want := Schema{Columns: []Column{{Name: "labels", Role: RoleAttributes}, {Name: "anchor_ts", Role: RoleAnchor}, {Name: "TimeUnix", Role: RoleTimestamp}, {Name: "value", Role: RoleValue}}}
	if got := r.RowType(); !got.Equal(want) {
		t.Fatalf("identity: %#v", got)
	}
	r.Variants = []RangeWindowVariant{{ValueColumn: "value"}}
	r.VariantColumn = "variant"
	want.Columns = []Column{{Name: "labels", Role: RoleAttributes}, {Name: "anchor_ts", Role: RoleAnchor}, {Name: "value", Role: RoleValue}, {Name: "variant"}}
	if got := r.RowType(); !got.Equal(want) {
		t.Fatalf("variants: %#v", got)
	}
	r.Variants = nil
	r.Identity = false
	r.OuterRange = 0
	r.Func = "predict_linear"
	r.PredictLinearSlopeColumn = "slope"
	want.Columns = []Column{{Name: "labels", Role: RoleAttributes}, {Name: "value", Role: RoleValue}, {Name: "slope"}}
	if got := r.RowType(); !got.Equal(want) {
		t.Fatalf("slope: %#v", got)
	}
	r.Func = "rate"
	want.Columns = want.Columns[:len(want.Columns)-1]
	if got := r.RowType(); !got.Equal(want) {
		t.Fatalf("non-predict slope ignored: %#v", got)
	}
}

func TestRowTypeMatrixAnchorSurvivesSchemaPreservingWrappers(t *testing.T) {
	input := &Scan{
		Columns: []string{"labels", "time", "value"},
		Roles: []Column{
			{Name: "labels", Role: RoleAttributes},
			{Name: "time", Role: RoleTimestamp},
			{Name: "value", Role: RoleValue},
		},
	}
	window := &RangeWindow{
		Input:           input,
		OuterRange:      time.Hour,
		GroupBy:         []Expr{&ColumnRef{Name: "labels"}},
		TimestampColumn: "time",
		ValueColumn:     "value",
	}
	project := &Project{
		Input: window,
		Projections: []Projection{
			{Expr: &ColumnRef{Name: "labels"}},
			{Expr: &ColumnRef{Name: RangeWindowAnchorColumn}},
			{Expr: &ColumnRef{Name: "time"}},
			{Expr: &ColumnRef{Name: "value"}},
		},
		Roles: input.Roles,
	}
	aggregate := &Aggregate{
		Input: project,
		GroupBy: []Expr{
			&ColumnRef{Name: "labels"},
			&ColumnRef{Name: RangeWindowAnchorColumn},
			&ColumnRef{Name: "time"},
		},
		GroupByAliases: []string{"labels", RangeWindowAnchorColumn, "time"},
		AggFuncs:       []AggFunc{{Fn: FnAny, Args: []Expr{&ColumnRef{Name: "value"}}, Alias: "value"}},
		Roles:          input.Roles,
	}

	want := Schema{Columns: []Column{
		{Name: "labels", Role: RoleAttributes},
		{Name: RangeWindowAnchorColumn, Role: RoleAnchor},
		{Name: "time", Role: RoleTimestamp},
		{Name: "value", Role: RoleValue},
	}}
	for _, tc := range []struct {
		name string
		node Node
	}{
		{name: "range_window", node: window},
		{name: "project", node: project},
		{name: "aggregate", node: aggregate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.node.RowType(); !got.Equal(want) {
				t.Fatalf("RowType = %#v, want %#v", got, want)
			}
		})
	}
}

func TestRowTypeMixedFloatNarrowing(t *testing.T) {
	mixed := &Scan{Columns: []string{MixedDiscriminatorColumn}, Roles: []Column{{Name: MixedDiscriminatorColumn, Role: RoleDiscriminator}}}
	filter := &Filter{Input: mixed, Predicate: &Binary{Op: OpEq, Left: &ColumnRef{Name: MixedDiscriminatorColumn}, Right: &LitInt{V: 0}}}
	if !IsMixedFloatNarrowing(filter) {
		t.Fatal("explicit float partition not recognized")
	}
	filter.Predicate.(*Binary).Right = &LitInt{V: 1}
	if IsMixedFloatNarrowing(filter) {
		t.Fatal("histogram partition accepted as float-only")
	}
	filter.Predicate = &Binary{Op: OpOr, Left: &Binary{Op: OpEq, Left: &ColumnRef{Name: MixedDiscriminatorColumn}, Right: &LitInt{V: 0}}, Right: &LitBool{V: true}}
	if IsMixedFloatNarrowing(filter) {
		t.Fatal("OR does not guarantee float-only rows")
	}
	filter.Predicate.(*Binary).Op = OpAnd
	if !IsMixedFloatNarrowing(filter) {
		t.Fatal("conjunctive float restriction not recognized")
	}
	filter.Input = &OneRow{}
	if IsMixedFloatNarrowing(filter) {
		t.Fatal("input without a discriminator accepted")
	}
	filter.Input = mixed
	filter.Predicate = &Binary{Op: OpEq, Left: &ColumnRef{Name: MixedDiscriminatorColumn, Qualifier: "other"}, Right: &LitInt{V: 0}}
	if IsMixedFloatNarrowing(filter) {
		t.Fatal("qualified foreign column accepted as this input's discriminator")
	}
	filter.Predicate.(*Binary).Left = &ColumnRef{Name: MixedDiscriminatorColumn}
	filter.Input = &Scan{Columns: []string{MixedDiscriminatorColumn, "actual_kind"}, Roles: []Column{{Name: MixedDiscriminatorColumn, Role: RoleOpaque}, {Name: "actual_kind", Role: RoleDiscriminator}}}
	if IsMixedFloatNarrowing(filter) {
		t.Fatal("same-spelled opaque column accepted as discriminator")
	}
	filter.Predicate.(*Binary).Left = &ColumnRef{Name: "actual_kind"}
	if !IsMixedFloatNarrowing(filter) {
		t.Fatal("explicitly declared discriminator name not recognized")
	}
	filter.Input = &CrossJoin{Left: mixed, Right: mixed}
	filter.Predicate.(*Binary).Left = &ColumnRef{Name: MixedDiscriminatorColumn}
	if IsMixedFloatNarrowing(filter) {
		t.Fatal("filtering one of two independent discriminators accepted")
	}
}

func TestLiveSampleKindCarriesOnlyRepresentedFloatProof(t *testing.T) {
	floatColumns := []Column{
		{Name: "MetricName", Role: RoleMetricName},
		{Name: "Attributes", Role: RoleAttributes},
		{Name: "TimeUnix", Role: RoleTimestamp},
		{Name: "Value", Role: RoleValue},
	}
	mixedColumns := append(slices.Clone(floatColumns), HistogramPayloadColumns()...)
	mixedColumns = append(mixedColumns, Column{Name: MixedDiscriminatorColumn, Role: RoleDiscriminator})
	names := make([]string, len(mixedColumns))
	for i, column := range mixedColumns {
		names[i] = column.Name
	}
	mixed := &Scan{Table: "mixed", Columns: names, Roles: mixedColumns}
	histogramColumns := append(slices.Clone(floatColumns), HistogramPayloadColumns()...)
	histogramNames := make([]string, len(histogramColumns))
	for i, column := range histogramColumns {
		histogramNames[i] = column.Name
	}
	histogram := &Scan{Table: "histogram", Columns: histogramNames, Roles: histogramColumns}
	narrowed := &Filter{
		Input: mixed,
		Predicate: &Binary{
			Op:    OpEq,
			Left:  &ColumnRef{Name: MixedDiscriminatorColumn},
			Right: &LitInt{V: 0},
		},
	}

	for _, tc := range []struct {
		name string
		node Node
		want SampleKind
	}{
		{name: "nil", want: SampleKindOpaque},
		{name: "mixed", node: mixed, want: SampleKindMixed},
		{name: "narrowed", node: narrowed, want: SampleKindFloat},
		{name: "filtered_narrowing", node: &Filter{Input: narrowed, Predicate: &LitBool{V: true}}, want: SampleKindFloat},
		{name: "ordered_narrowing", node: &OrderBy{Input: narrowed}, want: SampleKindFloat},
		{name: "empty_histogram", node: &Filter{Input: histogram, Predicate: &LitBool{V: false}}, want: SampleKindFloat},
		{name: "ordered_empty_histogram", node: &OrderBy{Input: &Filter{Input: histogram, Predicate: &LitBool{V: false}}}, want: SampleKindFloat},
		{name: "project_barrier", node: &Project{Input: narrowed}, want: SampleKindMixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LiveSampleKind(tc.node); got != tc.want {
				t.Fatalf("LiveSampleKind = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRowTypeCanonicalHistogramPayload(t *testing.T) {
	full := Schema{Columns: HistogramPayloadColumns()}
	if !full.HasHistogramPayload() {
		t.Fatal("complete canonical payload missing")
	}
	for i := range full.Columns {
		partial := Schema{Columns: append(slices.Clone(full.Columns[:i]), full.Columns[i+1:]...)}
		if partial.HasHistogramPayload() {
			t.Fatalf("payload missing %s accepted", full.Columns[i].Name)
		}
	}
	raw := Schema{Columns: []Column{{Name: "raw_count", Role: RoleHistogramField}, {Name: "raw_sum", Role: RoleHistogramField}}}
	if raw.HasHistogramPayload() {
		t.Fatal("raw storage fields accepted as native payload")
	}
	full.Columns[0].Role = RoleOpaque
	if full.HasHistogramPayload() {
		t.Fatal("opaque same-named column accepted as histogram field")
	}
	if !(Schema{Columns: HistogramPayloadColumns()}).HasHistogramPayload() {
		t.Fatal("caller mutation changed canonical vocabulary")
	}
}

func TestSchemaSampleKind(t *testing.T) {
	floatRoles := []Column{
		{Name: "source_name", Role: RoleMetricName},
		{Name: "source_labels", Role: RoleAttributes},
		{Name: "source_time", Role: RoleTimestamp},
		{Name: "source_value", Role: RoleValue},
	}
	histogram := HistogramPayloadColumns()
	mixed := append(slices.Clone(floatRoles), histogram...)
	mixed = append(mixed, Column{Name: "source_kind", Role: RoleDiscriminator})
	reorderedMixed := slices.Clone(mixed)
	slices.Reverse(reorderedMixed)

	for _, tc := range []struct {
		name string
		row  Schema
		want SampleKind
	}{
		{name: "float_custom_names", row: Schema{Columns: floatRoles}, want: SampleKindFloat},
		{name: "reduced_float", row: Schema{Columns: []Column{{Name: "source_value", Role: RoleValue}}}, want: SampleKindFloat},
		{name: "pure_histogram", row: Schema{Columns: histogram}, want: SampleKindHistogram},
		{name: "histogram_with_placeholder", row: Schema{Columns: append(slices.Clone(floatRoles), histogram...)}, want: SampleKindHistogram},
		{name: "mixed", row: Schema{Columns: mixed}, want: SampleKindMixed},
		{name: "mixed_reordered", row: Schema{Columns: reorderedMixed}, want: SampleKindMixed},
		{name: "opaque", row: Schema{Columns: []Column{{Name: "private"}}}, want: SampleKindOpaque},
		{name: "open_float", row: Schema{Columns: floatRoles, Open: true}, want: SampleKindOpaque},
		{name: "trace_roles", row: Schema{Columns: []Column{{Name: "trace", Role: RoleTraceID}, {Name: "span", Role: RoleSpanID}}}, want: SampleKindOpaque},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.row.SampleKind(); got != tc.want {
				t.Fatalf("SampleKind = %s, want %s; schema=%#v", got, tc.want, tc.row)
			}
		})
	}
}

func TestSchemaSampleKindRejectsMalformedContracts(t *testing.T) {
	floatRoles := []Column{{Name: "labels", Role: RoleAttributes}, {Name: "value", Role: RoleValue}}
	histogram := HistogramPayloadColumns()
	kind := Column{Name: "source_kind", Role: RoleDiscriminator}

	type sampleKindCase struct {
		name    string
		columns []Column
	}
	cases := []sampleKindCase{
		{name: "orphan_discriminator", columns: append(slices.Clone(floatRoles), kind)},
		{name: "duplicate_value_role", columns: append(slices.Clone(floatRoles), Column{Name: "other_value", Role: RoleValue})},
		{name: "unnamed_value", columns: []Column{{Role: RoleValue}}},
		{name: "shadowed_value", columns: append(slices.Clone(floatRoles), Column{Name: "value"})},
		{name: "duplicate_discriminator", columns: append(append(slices.Clone(floatRoles), histogram...), kind, Column{Name: "other_kind", Role: RoleDiscriminator})},
		{name: "unnamed_discriminator", columns: append(append(slices.Clone(floatRoles), histogram...), Column{Role: RoleDiscriminator})},
		{name: "shadowed_discriminator", columns: append(append(slices.Clone(floatRoles), histogram...), kind, Column{Name: kind.Name})},
		{name: "noncanonical_histogram_role", columns: append(slices.Clone(floatRoles), Column{Name: "raw_count", Role: RoleHistogramField})},
	}
	for i, role := range floatRoles {
		missing := slices.Delete(slices.Clone(floatRoles), i, i+1)
		columns := append(missing, histogram...)
		columns = append(columns, kind)
		cases = append(cases, sampleKindCase{name: "mixed_missing/" + role.Name, columns: columns})
	}
	for i, field := range histogram {
		missing := slices.Delete(slices.Clone(histogram), i, i+1)
		wrongRole := slices.Clone(histogram)
		wrongRole[i].Role = RoleOpaque
		duplicate := append(slices.Clone(histogram), field)
		shadowed := append(slices.Clone(histogram), Column{Name: field.Name})
		cases = append(
			cases,
			sampleKindCase{name: "missing/" + field.Name, columns: missing},
			sampleKindCase{name: "wrong_role/" + field.Name, columns: wrongRole},
			sampleKindCase{name: "duplicate/" + field.Name, columns: duplicate},
			sampleKindCase{name: "shadowed/" + field.Name, columns: shadowed},
		)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Schema{Columns: tc.columns}).SampleKind(); got != SampleKindInvalid {
				t.Fatalf("SampleKind = %s, want %s; schema=%#v", got, SampleKindInvalid, tc.columns)
			}
		})
	}
}

func TestSchemaSampleKindUsesRolesNotSampleNames(t *testing.T) {
	for _, field := range HistogramPayloadColumns() {
		row := Schema{Columns: []Column{{Name: field.Name, Role: RoleValue}}}
		if got := row.SampleKind(); got != SampleKindFloat {
			t.Fatalf("value named %q classified as %s, want %s", field.Name, got, SampleKindFloat)
		}
	}
}

func TestSampleKindString(t *testing.T) {
	for _, tc := range []struct {
		kind SampleKind
		want string
	}{
		{SampleKindOpaque, "opaque"},
		{SampleKindFloat, "float"},
		{SampleKindHistogram, "histogram"},
		{SampleKindMixed, "mixed"},
		{SampleKindInvalid, "invalid"},
		{SampleKindInvalid + 1, "unknown"},
	} {
		if got := tc.kind.String(); got != tc.want {
			t.Errorf("SampleKind(%d).String() = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestRowTypeOpenCrossJoin(t *testing.T) {
	left := &Scan{Roles: []Column{{Name: "known", Role: RoleAttributes}}}
	right := &Scan{Columns: []string{"known", "maybe"}, Roles: []Column{{Name: "known", Role: RoleAttributes}, {Name: "maybe", Role: RoleTimestamp}}}
	got := (&CrossJoin{Left: left, Right: right}).RowType()
	want := Schema{Open: true, Columns: []Column{{Name: "known", Role: RoleAttributes}, {Name: "R.known", Role: RoleAttributes}}}
	if !got.Equal(want) {
		t.Fatalf("uncertain right names advertised: got %#v want %#v", got, want)
	}
}

func TestRowTypeUnionUsesFirstArmNames(t *testing.T) {
	left := &Scan{Columns: []string{"left_value"}, Roles: []Column{{Name: "left_value", Role: RoleValue}}}
	right := &Scan{Columns: []string{"right_value"}, Roles: []Column{{Name: "right_value", Role: RoleValue}}}
	union := &UnionAll{Inputs: []Node{left, right}}
	if got := union.RowType(); !got.Equal(left.RowType()) {
		t.Fatalf("positional union names: %#v", got)
	}
	if left.RowType().Columns[0].Role != right.RowType().Columns[0].Role {
		t.Fatal("valid positional union arms disagree on role")
	}
}
