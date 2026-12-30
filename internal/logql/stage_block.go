package logql

import (
	"maps"
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/qlcommon"
)

// maxConditionExpansion bounds the expanded size, in expression nodes, of a
// filter's condition over the pipeline's stages: its size with every read of
// a layer's value replaced by that value's own expanded size. ClickHouse
// merges the layers below a filter into the scan and then visits the
// condition as a tree, once for each path from the condition to a value, so
// its planning cost follows the expanded size and not the size of the text.
// A stage that reads the labels and the structured metadata before it several
// times, as each rename of a `| label_format` does, multiplies that size, so
// a few stages reach hundreds of thousands of nodes. Past the bound
// [rowLayers.nestStages] computes the stages the filter reads in lambdas,
// whose bodies ClickHouse does not visit. Below it the layers take less CPU
// and memory than the lambdas, which hold every value of a block at once.
const maxConditionExpansion = 10_000

// stageBlockAliasPrefix starts the alias of each column
// [rowLayers.nestStages] defines; the columns are numbered from the scan up.
const stageBlockAliasPrefix = "_logql_stages_"

// stageConditionAliasPrefix starts the alias of the condition a run computes
// for the filter above it ([stageRun.nestCondition]).
const stageConditionAliasPrefix = "_logql_kept_"

// stageMapPrefix starts the lambda parameter a block binds a map column of
// the table to; the parameters are numbered in the order of the columns.
const stageMapPrefix = "_logql_map_"

// maxRunLayers bounds the layers one run nests: each value bound for the ones
// after it nests their text in one more lambda, and ClickHouse refuses a
// statement whose text nests deeper than max_parser_depth, 1000 by default.
// A run past the bound continues in one of its own, which reads the first
// through its column.
const maxRunLayers = 32

// nestStages rewrites the stack below consumer when a filter's condition
// expands past [maxConditionExpansion]. The values up to that filter that a
// filter reads, directly or through other layers, become one column per run
// of layers between two filters: the values bound as lambda parameters
// ([stageBinding]), and a tuple of those anything above reads. A run reads
// the runs below it through the one column of the run before it, which passes
// on what later runs need. A condition then holds one path to each run, so
// its expanded size grows with the number of runs, and each value is still
// computed once per row.
//
// Every other layer stays one, above the run it sat in, and so does a value
// ahead of the stages ([rowLayers.aheadOfStages]). carry is as in
// [rowLayers.seal].
func (r *rowLayers) nestStages(consumer *chplan.Project, carry []string) {
	base, items := r.stack()
	// alone is what filters read, directly or through the detected_level.
	alone, ahead := map[string]bool{}, map[string]bool{}
	for _, item := range slices.Backward(items) {
		switch n := item.(type) {
		case *chplan.Filter:
			addColumnsRead(alone, n.Predicate)
		case *chplan.Project:
			if r.owns(n) && n.Projections[0].Alias == detectedLevelAlias && alone[detectedLevelAlias] {
				addColumnsRead(alone, n.Projections[0].Expr)
			}
		}
	}
	for len(items) > 0 && r.aheadOfStages(items[0], alone) {
		if p, ok := items[0].(*chplan.Project); ok {
			ahead[p.Projections[0].Alias] = true
		}
		base, items = items[0], items[1:]
	}
	bound := maxConditionExpansion
	if r.nestsAll {
		bound = 0
	}
	deep := deepFilters(items, r.values(nil).defs, bound)
	if deep == 0 {
		return
	}

	read, nested := map[string]bool{}, map[*chplan.Project]bool{}
	for _, item := range slices.Backward(items[:deep]) {
		switch n := item.(type) {
		case *chplan.Filter:
			addColumnsRead(read, n.Predicate)
		case *chplan.Project:
			if value := n.Projections[0]; read[value.Alias] {
				nested[n] = true
				addColumnsRead(read, value.Expr)
			}
		}
	}

	runs := splitRuns(items, nested)
	for i, run := range runs {
		run.nestCondition(stageConditionAliasPrefix + strconv.Itoa(i))
	}
	markReads(runs, consumer, carry)
	node := base
	var below *stageBlock
	for i, run := range runs {
		if len(run.nested) > 0 {
			below = run.block(stageBlockAliasPrefix+strconv.Itoa(i), below, ahead, r.maps)
			for _, layer := range below.layers() {
				r.layers = append(r.layers, layer)
				layer.Input, node = node, layer
			}
		}
		for _, layer := range run.rest {
			layer.Input, node = node, layer
		}
		if run.end != nil {
			setInputOf(run.end, node)
			node = run.end
		}
	}
	consumer.Input, r.node = node, node
}

// aheadOfStages reports whether n, a node of the stack, stays a column to the
// stages: [rowLayers.gatherAtScan] moved it into the stream scan's scope, or
// it is the detected_level or its source and in alone, what filters read
// without a stage. Such a filter then waits for no parser.
func (r *rowLayers) aheadOfStages(n chplan.Node, alone map[string]bool) bool {
	if slices.Contains(r.atScan, n) {
		return true
	}
	p, ok := n.(*chplan.Project)
	if !ok || !r.owns(p) {
		return false
	}
	alias := p.Projections[0].Alias
	return alone[alias] && (alias == detectedLevelAlias || levelSourceAliases[alias])
}

// nestsFilters reports whether [rowLayers.nestStages] would nest r, a stack
// neither hoisted nor sealed, once hoisted. It rewrites r's filters and
// values as [rowLayers.hoist] does.
func (r *rowLayers) nestsFilters() bool {
	_, items := r.stack()
	r.resolveFilterKeys(items, r.values(r.maps).defs)
	return deepFilters(items, r.values(nil).defs, maxConditionExpansion) > 0
}

// deepFilters returns the number of nodes of items, a stack from the scan
// up, to the topmost filter whose condition expands past bound nodes over
// defs; 0 without one.
func deepFilters(items []chplan.Node, defs map[string]chplan.Expr, bound int) int {
	size := scanScope{defs: defs, expanded: map[string]int{}}
	for i, item := range slices.Backward(items) {
		if f, ok := item.(*chplan.Filter); ok && size.expandedSize(f.Predicate) > bound {
			return i + 1
		}
	}
	return 0
}

// stageRun is the layers of a stack between two of its other nodes: the ones
// [rowLayers.nestStages] nests, those it leaves as layers, and the node above
// them, nil for the last run and for one that reached [maxRunLayers].
type stageRun struct {
	nested, rest []*chplan.Project
	end          chplan.Node
	// read are the columns anything above the nested layers reads, and
	// readNested those the nested layers of the runs above read.
	read, readNested map[string]bool
}

// splitRuns splits items, a stack from the scan up, into its runs.
func splitRuns(items []chplan.Node, nested map[*chplan.Project]bool) []*stageRun {
	run := &stageRun{}
	runs := []*stageRun{run}
	for _, item := range items {
		layer, isLayer := item.(*chplan.Project)
		switch {
		case isLayer && nested[layer]:
			if len(run.nested) == maxRunLayers {
				run = &stageRun{}
				runs = append(runs, run)
			}
			run.nested = append(run.nested, layer)
		case isLayer && len(layer.Projections) > 0:
			run.rest = append(run.rest, layer)
		default:
			run.end = item
			run = &stageRun{}
			runs = append(runs, run)
		}
	}
	return runs
}

// nestCondition makes what the filter above run reads of run's nested values
// one more of them, named alias: the filter then reads a flag, and the values
// themselves leave the run only for what else reads them. ClickHouse's
// analyzer visits the run's column once per read of a value it holds, and a
// condition on a converted value reads several of them several times.
//
// A part of the condition that reads none of the nested values stays in the
// filter, ahead of the flag: ClickHouse evaluates the operands of an AND, an
// OR and an if() only for the rows the ones before leave undecided, so a row
// the detected_level settles never computes the run. There is one flag at
// most, since each read of the run's column adds to the planning time.
func (run *stageRun) nestCondition(alias string) {
	filter, ok := run.end.(*chplan.Filter)
	if !ok {
		return
	}
	split := conditionSplit{values: map[string]bool{}, alias: alias}
	for _, layer := range run.nested {
		split.values[layer.Projections[0].Alias] = true
	}
	filter.Predicate = split.condition(filter.Predicate)
	if split.flag != nil {
		run.nested = append(run.nested, split.flag)
	}
}

// conditionSplit divides a filter's condition between the filter and the run
// whose values, by alias, it reads.
type conditionSplit struct {
	values map[string]bool
	alias  string
	// flag computes the part that reads values; nil when none does.
	flag *chplan.Project
}

// condition returns e, a condition, with the smallest part that holds every
// read of values replaced by the flag, and the operands beside that part put
// ahead of it.
func (c *conditionSplit) condition(e chplan.Expr) chplan.Expr {
	if !c.inside(e) {
		return e
	}
	switch v := e.(type) {
	case *chplan.Binary:
		if v.Op != chplan.OpAnd && v.Op != chplan.OpOr {
			break
		}
		var ahead, inside []chplan.Expr
		for _, operand := range operandsOf(v, v.Op) {
			if c.inside(operand) {
				inside = append(inside, operand)
			} else {
				ahead = append(ahead, operand)
			}
		}
		if slices.ContainsFunc(ahead, readsColumn) {
			return joinOperands(v.Op, append(ahead, c.condition(joinOperands(v.Op, inside))))
		}
	case *chplan.FuncCall:
		if i := slices.IndexFunc(v.Args, c.inside); c.splitsCall(v, i) {
			args := slices.Clone(v.Args)
			args[i] = c.condition(args[i])
			return &chplan.FuncCall{Fn: v.Fn, Args: args}
		}
	}
	c.flag = &chplan.Project{Projections: []chplan.Projection{{Expr: e, Alias: c.alias}}}
	return &chplan.ColumnRef{Name: c.alias}
}

// splitsCall reports whether the flag of call can be that of its argument
// first, the first that reads values: call is a not(), or an if() whose
// condition reads none and only one of whose results does.
func (c *conditionSplit) splitsCall(call *chplan.FuncCall, first int) bool {
	switch call.Fn {
	case chplan.FnNot:
		return true
	case chplan.FnIf:
		return first > 0 && !slices.ContainsFunc(call.Args[first+1:], c.inside)
	}
	return false
}

// inside reports whether e reads one of c's values.
func (c *conditionSplit) inside(e chplan.Expr) bool {
	return chplan.ReadsAnyColumn(e, c.values)
}

// readsColumn reports whether e reads a column.
func readsColumn(e chplan.Expr) bool {
	read := map[string]bool{}
	addColumnsRead(read, e)
	return len(read) > 0
}

// markReads records in runs, which sit below consumer, what is read above
// each.
func markReads(runs []*stageRun, consumer *chplan.Project, carry []string) {
	read, readNested := map[string]bool{}, map[string]bool{}
	for _, name := range carry {
		read[name] = true
	}
	for _, p := range consumer.Projections {
		addColumnsRead(read, p.Expr)
	}
	for _, run := range slices.Backward(runs) {
		switch n := run.end.(type) {
		case *chplan.Filter:
			addColumnsRead(read, n.Predicate)
		case *chplan.OrderBy:
			for _, key := range n.Keys {
				addColumnsRead(read, key.Expr)
			}
		}
		for _, layer := range slices.Backward(run.rest) {
			delete(read, layer.Projections[0].Alias)
			addColumnsRead(read, layer.Projections[0].Expr)
		}
		run.read, run.readNested = maps.Clone(read), maps.Clone(readNested)
		for _, layer := range slices.Backward(run.nested) {
			for _, set := range []map[string]bool{read, readNested} {
				delete(set, layer.Projections[0].Alias)
				addColumnsRead(set, layer.Projections[0].Expr)
			}
		}
	}
}

// stageBlock is the column a run's nested layers become: its alias, its
// value, and the names of the values it holds, in order.
type stageBlock struct {
	alias string
	value chplan.Expr
	names []string
}

// block nests the values of run's nested layers, which read those of the
// runs below through below, the block of the nearest one that has nested
// layers, or nil, and those of ahead from their own columns. tableMapColumns
// are the map columns of the logs table.
func (run *stageRun) block(alias string, below *stageBlock, ahead map[string]bool, tableMapColumns []string) *stageBlock {
	b := &stageBlock{alias: alias}
	bound := map[string]chplan.Expr{}
	if below != nil {
		for i, name := range below.names {
			bound[name] = below.held(&chplan.BareIdent{Name: below.column()}, i)
			if run.readNested[name] {
				b.names = append(b.names, name)
			}
		}
	}
	reads, tableMaps := map[string]int{}, stageMaps{maps: tableMapColumns}
	for _, layer := range run.nested {
		countReads(reads, layer.Projections[0].Expr)
		tableMaps.noteWhole(layer.Projections[0].Expr)
	}
	// Each binding is a lambda of its own. A value read in one place is
	// written there, and consecutive values that do not read each other share
	// one; a value ahead of the stages is bound first when they read it more
	// than once. So is a map column of the table they read whole, as a map with
	// plain String keys: ClickHouse copies what a lambda reads from outside it
	// once per element, at each level of nesting, and copying the table's
	// LowCardinality keys takes more CPU than the stages themselves.
	// The column of the block below is bound with them.
	var first stageBinding
	if below != nil && (len(b.names) > 0 || slices.ContainsFunc(below.names, func(name string) bool { return reads[name] > 0 })) {
		first.add(below.column(), &chplan.ColumnRef{Name: below.column()})
	}
	for _, name := range slices.Sorted(maps.Keys(ahead)) {
		if reads[name] > 1 {
			first.add(name, &chplan.ColumnRef{Name: name})
			bound[name] = &chplan.BareIdent{Name: name}
		}
	}
	for i, name := range tableMapColumns {
		if slices.Contains(tableMaps.whole, name) {
			param := stageMapPrefix + strconv.Itoa(i)
			first.add(param, castToLabelMap(&chplan.ColumnRef{Name: name}))
			bound[name] = &chplan.BareIdent{Name: param}
		}
	}
	var bindings []stageBinding
	if len(first.params) > 0 {
		bindings = append(bindings, first)
	}
	for _, layer := range run.nested {
		value := layer.Projections[0]
		expr := chplan.BindColumns(value.Expr, bound)
		places := reads[value.Alias]
		if run.read[value.Alias] {
			b.names = append(b.names, value.Alias)
			places++
		}
		if places == 1 {
			bound[value.Alias] = expr
			continue
		}
		bound[value.Alias] = &chplan.BareIdent{Name: value.Alias}
		if n := len(bindings); n == 0 || bindings[n-1].readBy(expr) {
			bindings = append(bindings, stageBinding{})
		}
		bindings[len(bindings)-1].add(value.Alias, expr)
	}
	// The block's value: the names it holds, inside the bindings.
	held := make([]chplan.Expr, len(b.names))
	for i, name := range b.names {
		held[i] = bound[name]
	}
	b.value = held[0]
	if len(held) > 1 {
		b.value = fnCall(chplan.FnTuple, held...)
	}
	for _, binding := range slices.Backward(bindings) {
		b.value = binding.over(b.value)
	}
	return b
}

// column is the name of b's column: the one value it holds, or the tuple.
func (b *stageBlock) column() string {
	if len(b.names) == 1 {
		return b.names[0]
	}
	return b.alias
}

// held is the i-th value b holds, read from its column.
func (b *stageBlock) held(column chplan.Expr, i int) chplan.Expr {
	if len(b.names) == 1 {
		return column
	}
	return jsonTupleField(column, int64(i+1))
}

// readsInLambda is what one read of a column inside a lambda counts for in
// [countReads]: the lambda's body runs once per element, so a value written
// there would be computed as often.
const readsInLambda = 2

// countReads adds to reads the times e reads each column.
func countReads(reads map[string]int, e chplan.Expr) {
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		switch v := sub.(type) {
		case *chplan.ColumnRef:
			reads[v.Name]++
		case *chplan.Lambda:
			inside := map[string]bool{}
			addColumnsRead(inside, v.Body)
			for name := range inside {
				reads[name] += readsInLambda
			}
			return false
		}
		return true
	})
}

// stageBinding is a lambda's parameters and the values bound to them, none of
// which reads another.
type stageBinding struct {
	params []string
	values []chplan.Expr
}

func (s *stageBinding) add(param string, value chplan.Expr) {
	s.params, s.values = append(s.params, param), append(s.values, value)
}

// readBy reports whether e reads a parameter of s.
func (s stageBinding) readBy(e chplan.Expr) bool {
	return slices.ContainsFunc(s.params, func(param string) bool { return readsParam(e, param) })
}

// over binds s's values for body ([qlcommon.LetAll]). A body that is the one
// parameter of s is its value.
func (s stageBinding) over(body chplan.Expr) chplan.Expr {
	if ref, ok := body.(*chplan.BareIdent); ok && len(s.params) == 1 && ref.Name == s.params[0] {
		return s.values[0]
	}
	return qlcommon.LetAll(s.params, s.values, body)
}

// layers returns the layers that define b's column and, under their own
// names, the values it holds.
func (b *stageBlock) layers() []*chplan.Project {
	layer := func(alias string, value chplan.Expr) *chplan.Project {
		return &chplan.Project{Projections: []chplan.Projection{{Expr: value, Alias: alias}}}
	}
	out := []*chplan.Project{layer(b.column(), b.value)}
	if len(b.names) > 1 {
		for i, name := range b.names {
			out = append(out, layer(name, b.held(&chplan.ColumnRef{Name: b.alias}, i)))
		}
	}
	return out
}

// readsParam reports whether e reads the lambda parameter name.
func readsParam(e chplan.Expr, name string) bool {
	found := false
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		if ref, ok := sub.(*chplan.BareIdent); ok && ref.Name == name {
			found = true
		}
		return !found
	})
	return found
}
