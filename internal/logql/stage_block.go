package logql

import (
	"maps"
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
)

// maxFilterExpansion bounds the expanded size, in expression nodes, of a
// filter conjunct over the values of a stack: its size with every read of a
// value replaced by the value's own expanded size. ClickHouse merges the
// layers below a filter into the scan and then visits the condition as a
// tree, once for each path from the condition to a value, so its planning
// cost follows the expanded size and not the size of the text. A stage that
// reads the labels and the structured metadata before it several times, as
// each rename of a `| label_format` does, multiplies that size, so a few
// stages reach hundreds of thousands of nodes. Past the bound
// [rowLayers.nestStages] computes the stages the filter reads in lambdas,
// whose bodies ClickHouse does not visit.
const maxFilterExpansion = 1000

// stageBlockAliasPrefix starts the alias of each column
// [rowLayers.nestStages] defines; the columns are numbered from the scan up.
const stageBlockAliasPrefix = "_logql_stages_"

// nestStages rewrites the stack below consumer when a filter on it expands
// past [maxFilterExpansion]. Each run of layers between two filters that
// such a filter reads, directly or through other layers, becomes one column:
// the layers' values bound as lambda parameters ([stageBinding]), and a
// tuple of those anything above reads. A run reads the runs below it through
// the one column of the run before it, which passes on what later runs need.
// The condition then holds one path to each run, so its expanded size grows
// with the number of runs and each value is still computed once per row.
//
// Layers no such filter reads stay layers, above the run they sat in, and so
// do the values [rowLayers.gatherAtScan] moved into the stream scan's scope,
// whose expansion it bounds. carry is as in [rowLayers.seal].
func (r *rowLayers) nestStages(consumer *chplan.Project, carry []string) {
	base, items := r.stack()
	size := scanScope{defs: r.values(nil).defs, expanded: map[string]int{}}
	expands := func(conjunct chplan.Expr) bool { return size.expandedSize(conjunct) > maxFilterExpansion }
	// deep is the number of items up to the topmost filter past the bound.
	deep := 0
	for i, item := range items {
		if f, ok := item.(*chplan.Filter); ok && slices.ContainsFunc(conjuncts(f.Predicate), expands) {
			deep = i + 1
		}
	}
	for len(items) > 0 && slices.Contains(r.atScan, items[0]) {
		base, items, deep = items[0], items[1:], deep-1
	}
	if deep <= 0 {
		return
	}

	read := map[string]bool{}
	nested := map[*chplan.Project]bool{}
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
	markReads(runs, consumer, carry)
	node := base
	var below *stageBlock
	for i, run := range runs {
		if len(run.nested) > 0 {
			below = run.block(stageBlockAliasPrefix+strconv.Itoa(i), below)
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

// stageRun is the layers of a stack between two of its other nodes: the ones
// [rowLayers.nestStages] nests, those it leaves as layers, and the node above
// them, nil for the last run.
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
// layers, or nil.
func (run *stageRun) block(alias string, below *stageBlock) *stageBlock {
	b := &stageBlock{alias: alias}
	bound := map[string]chplan.Expr{}
	if below != nil {
		for _, name := range below.names {
			bound[name] = &chplan.BareIdent{Name: name}
			if run.readNested[name] {
				b.names = append(b.names, name)
			}
		}
	}
	reads := map[string]int{}
	for _, layer := range run.nested {
		countReads(reads, layer.Projections[0].Expr)
	}
	// Each binding is a lambda of its own. A value read once is written where
	// it is read, and consecutive values that do not read each other share
	// one.
	var bindings []stageBinding
	for _, layer := range run.nested {
		value := layer.Projections[0]
		expr := chplan.BindColumns(value.Expr, bound)
		switch {
		case run.read[value.Alias]:
			b.names = append(b.names, value.Alias)
		case reads[value.Alias] == 1:
			bound[value.Alias] = expr
			continue
		}
		bound[value.Alias] = &chplan.BareIdent{Name: value.Alias}
		if n := len(bindings); n == 0 || bindings[n-1].readBy(expr) {
			bindings = append(bindings, stageBinding{})
		}
		bindings[len(bindings)-1].add(value.Alias, expr)
	}
	b.value = b.hold()
	for _, binding := range slices.Backward(bindings) {
		b.value = binding.over(b.value)
	}
	if below != nil {
		b.value = below.open(b.value)
	}
	return b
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

// over binds s's values for body: `arrayMap((p, …) -> body, [v], …)[1]`. A
// body that is the one parameter of s is its value.
func (s stageBinding) over(body chplan.Expr) chplan.Expr {
	if ref, ok := body.(*chplan.BareIdent); ok && len(s.params) == 1 && ref.Name == s.params[0] {
		return s.values[0]
	}
	args := []chplan.Expr{&chplan.Lambda{Params: s.params, Body: body}}
	for _, value := range s.values {
		args = append(args, fnCall(chplan.FnArray, value))
	}
	return &chplan.Subscript{Container: fnCall(chplan.FnArrayMap, args...), Key: &chplan.LitInt{V: 1}}
}

// hold is the value of a block over the bound names it holds.
func (b *stageBlock) hold() chplan.Expr {
	refs := make([]chplan.Expr, len(b.names))
	for i, name := range b.names {
		refs[i] = &chplan.BareIdent{Name: name}
	}
	if len(refs) == 1 {
		return refs[0]
	}
	return fnCall(chplan.FnTuple, refs...)
}

// open binds, for body, the names b holds that body reads, reading b's
// column once.
func (b *stageBlock) open(body chplan.Expr) chplan.Expr {
	if len(b.names) == 1 {
		return stageBinding{params: b.names, values: []chplan.Expr{&chplan.ColumnRef{Name: b.names[0]}}}.over(body)
	}
	var held stageBinding
	for i, name := range b.names {
		if readsParam(body, name) {
			held.add(name, jsonTupleField(&chplan.BareIdent{Name: b.alias}, int64(i+1)))
		}
	}
	whole := stageBinding{params: []string{b.alias}, values: []chplan.Expr{&chplan.ColumnRef{Name: b.alias}}}
	return whole.over(held.over(body))
}

// layers returns the layers that define b's column and, under their own
// names, the values it holds.
func (b *stageBlock) layers() []*chplan.Project {
	layer := func(alias string, value chplan.Expr) *chplan.Project {
		return &chplan.Project{Projections: []chplan.Projection{{Expr: value, Alias: alias}}}
	}
	if len(b.names) == 1 {
		return []*chplan.Project{layer(b.names[0], b.value)}
	}
	out := []*chplan.Project{layer(b.alias, b.value)}
	for i, name := range b.names {
		out = append(out, layer(name, jsonTupleField(&chplan.ColumnRef{Name: b.alias}, int64(i+1))))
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
