package logql

import (
	"slices"
	"strconv"

	"github.com/tsouza/cerberus/internal/chplan"
	"github.com/tsouza/cerberus/internal/schema"
)

// maxScanScopeExpansion bounds how much of a range aggregation's stack
// [rowLayers.gatherAtScan] moves into the stream scan's scope. In one
// SELECT, ClickHouse's analyzer replaces each read of an alias defined in
// that SELECT with the alias's expression, so the scope is analysed at
// its expanded size — every alias read replaced by what it names — rather
// than at the size of its text. A value or filter joins the scope only
// while the expanded size of everything counted in it stays within this
// many times the size of its text. The parser and label-filter scopes of
// the shapes the stage lowers to expand to 1.8–2.9 times their text; the
// unwrap conversion chain above them expands past 3.4, and moved into the
// scan's scope it adds seconds of analysis on ClickHouse 24.8.
//
// Three kinds of filter conjunct join past the bound, each when it reads
// only values already in the scope; none adds a layer, only its own reads
// of the scope's aliases. The first is the first conjunct of an ordered
// prefix ([scanGather.first]). A detected_level regex matcher as that one
// reads the level source three times, through two lower()s and its regex,
// which puts some patterns past the bound; left above, the scan reads the
// body for every row the level drops — 27,874,186 bytes more on 24.8 for
// `| detected_level=~"err.*" |= "error"` — while in the scope the query
// runs in 0.9 s against 6.0 s for the same stack inlined into the scan's
// WHERE. The second is a conjunct behind the first one: left above the
// scan, it leaves the scan reading more of the table than pipeline order
// needs — 120,838 bytes more on 24.8 for a `| json | status >= 400` filter
// between a level filter and a line filter — while the scope it joins
// analyses and runs in 2.6 s, against 19.3 s for the same stack inlined
// into the scan's WHERE. The third is a conjunct a moved one overtakes
// ([scanGather.admitted]), which is not counted, so the values and
// conjuncts after it move as they would without it: left above, the
// statement for `| detected_level=~"error|fatal" | logfmt | status="500"`
// parses the body for every row the level drops and peaks at 85 MiB in
// 33–37 s on 24.8, against 46 MiB in 7–11 s with the level in the scope.
// The emitted-SQL byte bound still applies to the whole scope, past which
// the chain renders nested.
const maxScanScopeExpansion = 3

// gatherAtScan moves into the stream scan's own scope the part of a range
// aggregation's stack the table is best read with, and leaves every other
// layer and filter above it in its order. It must be called before
// [rowLayers.seal], on a stack whose layers still hold their value alone;
// seal marks the Project that reads the moved part
// [chplan.Project.OneScopeRows], which the emitter renders as one SELECT
// over the table. maps names the table's map columns, and consumer the
// projections of the Project sealed over the stack.
//
// Before the walk, the layers nothing reads are dropped
// ([rowLayers.dropUnread]) and each value's presence check of a constant
// key of a table map the stage reads only by key reads the map's keys
// subcolumn ([valuesPresenceFromKeys]).
//
// Walking the stack from the bottom:
//
//   - a filter conjunct that reads no layer is folded into the stream
//     scan's own filter when no conjunct moved ahead of it, or when its
//     own text reads a key of a map column that some expression of the
//     stage, or of consumer, reads as a whole in its own text, unless it
//     follows the moved first conjunct of an ordered prefix; behind a
//     moved conjunct otherwise, it joins the moved filter;
//   - a layer whose value reads only the table's columns and the values
//     already moved, and a filter conjunct that reads only those values,
//     moves into the scan's scope while the scope stays within
//     [maxScanScopeExpansion];
//   - none of this happens to a filter conjunct whose own text reads a
//     map column as a whole, except, without inWhereOrder, one that
//     [wholeMapFiltersAhead] returns, which folds or joins the moved filter
//     as a conjunct that reads no layer does; and a value or a conjunct
//     that reads a layer does not move when its own text reads a key of a
//     map column the stage reads as a whole;
//   - with inWhereOrder, which reports that the servers run a multi-step
//     PREWHERE in the order of the WHERE conjuncts, the rule above is lifted
//     up to the filter [orderedScanPrefix] finds, when that keeps the first
//     filter it names in the scan's scope, and that first one, and a filter
//     conjunct after it and up to that filter, joins the scope whatever the
//     scope's expansion, as long as it reads only values in the scope;
//   - with inWhereOrder too, a filter conjunct left above that a later
//     moved conjunct overtakes ([scanGather.overtaken]) joins the scope
//     whatever the scope's expansion, as long as it reads only values in
//     the scope, and counts toward none of it, so every value and conjunct
//     that moved without it still moves; the rule for map columns read as
//     a whole holds for it as for the rest;
//   - without inWhereOrder, a filter conjunct that reads the detected_level
//     source joins the scope whatever the scope's expansion, as long as it
//     reads only values in the scope, and so does the normalised level
//     when it reads only values in the scope and a moved filter reads its
//     source; otherwise the level stays in its place;
//   - a moved layer that reads another value goes back to its place
//     unless a moved filter reads it;
//   - a read through a constant key of a table map column — of the key's
//     value, or of its presence from the keys subcolumn — that a layer or
//     a filter conjunct left above makes is defined in the scope, and the
//     read above reads that column ([rowLayers.liftKeys]), unless the stage
//     reads the map as a whole.
//
// Read in the scope that reads the table, a map key read resolves to its
// subcolumn and a filter on the table's columns can run in PREWHERE;
// behind a subquery both are lost. The bound keeps a value whose reads of
// another value multiply its expression — the detected_level
// normalisation reads its source once per level it compares, and an
// unwrap conversion reads its parts many times — in its own SELECT, where
// it reads the value below it as a column. A map the stage reads as a
// whole is read whole wherever it is read; a key subcolumn read of it in
// the scan's scope only reads it a second time, and on a server that keeps
// WHERE order a predicate on the whole map in the scan's scope reads it
// ahead of the rows the conjuncts after it filter.
//
// The conjuncts in the scan's scope keep the order the stage gives them,
// which is the pipeline's: a server that keeps WHERE order
// (chopt.PrewhereKeepsWhereOrder) runs a multi-step PREWHERE in that
// order, and the order the query was written in is the one a reader of it
// can tune. A server that reorders the conditions chooses their order
// itself.
//
// A detected_level filter reads the level source, so in the scan's scope
// it runs ahead of a later line filter. A server that reorders the
// conditions moves it to PREWHERE, and a scan whose output carries the
// source without the normalised level hands on an empty string for a line
// with no level: on 26.8 the reader then sizes its blocks for a narrower
// row, and an aggregation whose filter keeps every row peaks at about
// twice the memory. Computed in the scan's scope beside the source, the
// level is what the scan hands on.
//
// Moving a value below the layers it does not read changes nothing it
// computes: every layer is a pure per-row value, and an AND of predicates
// over the same row keeps the same rows wherever each of them runs.
func (r *rowLayers) gatherAtScan(maps []string, inWhereOrder bool, consumer ...chplan.Projection) {
	base, items := r.stack()
	items = r.dropUnread(items, consumer)
	if r.keyPresence {
		valuesPresenceFromKeys(base, items, maps, consumer, nil)
	}

	reads := stageMapReads(maps, consumer, items)
	values := r.values(maps)
	if !inWhereOrder {
		r.node = r.rebuild(r.gather(base, items, reads, -1, nil, wholeMapFiltersAhead(items, values, reads), nil, filtersLevelSource(items)), consumer)
		return
	}
	g := r.gather(base, items, reads, -1, nil, nil, nil, false)
	through, first := orderedScanPrefix(base, items, values, reads)
	if first != nil {
		if ordered := r.gather(base, items, reads, through, first, nil, nil, false); slices.Contains(ordered.filtered, first) {
			g = ordered
		}
	}
	if admitted := g.overtaken(items, values); admitted != nil {
		g = r.gather(base, items, reads, g.keyedThrough, g.first, nil, admitted, false)
	}
	r.node = r.rebuild(g, consumer)
}

// dropUnread returns items, the stack in pipeline order, without the
// layers whose value neither consumer, a filter, nor a layer kept for
// either reads, and removes them from r. A stage defines every value it
// produces — `| drop` and `| keep` define the structured metadata with the
// labels they delete removed — whether or not anything after it reads the
// value; [rowLayers.seal] would splice such a layer out, but only after
// the walk below has counted its reads. A layer that reads a map column
// whole would then count that column as read whole by the stage and keep
// each key read of it, such as the detected_level source's, out of the
// scan's scope, where it reads the key's subcolumn instead of the map.
func (r *rowLayers) dropUnread(items []chplan.Node, consumer []chplan.Projection) []chplan.Node {
	needed := map[string]bool{}
	for _, p := range consumer {
		addColumnsRead(needed, p.Expr)
	}
	unread := map[chplan.Node]bool{}
	for _, item := range slices.Backward(items) {
		switch n := item.(type) {
		case *chplan.Filter:
			addColumnsRead(needed, n.Predicate)
		case *chplan.Project:
			if value := n.Projections[0]; needed[value.Alias] {
				addColumnsRead(needed, value.Expr)
			} else {
				unread[n] = true
			}
		}
	}
	if len(unread) == 0 {
		return items
	}
	isUnread := func(p *chplan.Project) bool { return unread[p] }
	r.layers = slices.DeleteFunc(r.layers, isUnread)
	r.wide = slices.DeleteFunc(r.wide, isUnread)
	return slices.DeleteFunc(items, func(n chplan.Node) bool { return unread[n] })
}

// valuesPresenceFromKeys rewrites, with [presenceFromKeys], the value of
// each layer among items, a stack over base, and each projection of
// consumer. A map column one of these, a filter among items or the filter
// of base still reads as a whole keeps its checks: the scan reads that map
// whole anyway, and its keys subcolumn would be read a second time. The
// filters of resolved, whose checks stand for a key of a stage's own map,
// are rewritten like values.
func valuesPresenceFromKeys(base chplan.Node, items []chplan.Node, maps []string, consumer []chplan.Projection, resolved map[*chplan.Filter]bool) {
	eachValue := func(visit func(value *chplan.Expr)) {
		for _, item := range items {
			switch n := item.(type) {
			case *chplan.Project:
				visit(&n.Projections[0].Expr)
			case *chplan.Filter:
				if resolved[n] {
					visit(&n.Predicate)
				}
			}
		}
		for i := range consumer {
			visit(&consumer[i].Expr)
		}
	}
	reads := stageMaps{maps: maps}
	if scan, ok := base.(*chplan.Filter); ok {
		reads.noteWhole(scan.Predicate)
	}
	for _, item := range items {
		if n, ok := item.(*chplan.Filter); ok && !resolved[n] {
			reads.noteWhole(n.Predicate)
		}
	}
	eachValue(func(value *chplan.Expr) { reads.noteWhole(presenceFromKeys(*value, maps)) })
	byKey := slices.DeleteFunc(slices.Clone(maps), func(m string) bool { return slices.Contains(reads.whole, m) })
	eachValue(func(value *chplan.Expr) { *value = presenceFromKeys(*value, byKey) })
}

// overtaken returns the filter conjuncts of items that g leaves above the
// scan's scope while a conjunct the pipeline runs after them moves into
// it and reads a table column that neither the scan's filter nor any
// conjunct ahead of that one reads, whole or by any key, through the
// layers they read; in pipeline order, and nil when there are none. On a
// server that keeps WHERE order the moved conjunct reads that column for
// every row the ones left above would drop. A moved conjunct that reads
// only columns already read spares no column read by running after them,
// and the ones left above stay where the expansion bound puts them.
func (g *scanGather) overtaken(items []chplan.Node, values layerValues) []chplan.Expr {
	early := tableReads{}
	if f, ok := g.base.(*chplan.Filter); ok {
		values.addTableReads(early, f.Predicate)
	}
	var overtaken, pending []chplan.Expr
	for _, item := range items {
		f, ok := item.(*chplan.Filter)
		if !ok {
			continue
		}
		for _, conjunct := range conjuncts(f.Predicate) {
			switch {
			case !slices.Contains(g.filtered, conjunct):
				if g.leftAbove(conjunct) {
					pending = append(pending, conjunct)
				}
			case early.readsAnyColumnOutside(values.tableReads(conjunct)):
				overtaken, pending = append(overtaken, pending...), nil
			}
			values.addTableReads(early, conjunct)
		}
	}
	return overtaken
}

// leftAbove reports whether g leaves the filter conjunct e above the scan's
// scope.
func (g *scanGather) leftAbove(e chplan.Expr) bool {
	for _, rest := range g.above {
		if slices.Contains(rest.conjuncts, e) {
			return true
		}
	}
	return false
}

// rebuild stacks what g moved over the scan, then what it left above,
// once [rowLayers.liftKeys] has moved the map key reads left above, and
// those of consumer, into the scan's scope.
func (r *rowLayers) rebuild(g scanGather, consumer []chplan.Projection) chplan.Node {
	if lifted := r.liftKeys(g.reads, g.above, consumer); lifted != nil {
		g.layers = append(lifted, g.layers...)
	}
	return rebuildAtScan(g.base, g.layers, g.filtered, g.above, &r.atScan)
}

// scanKeyAliasPrefix starts the alias of each map key read
// [rowLayers.liftKeys] moves into the scan's scope; the keys are numbered
// in the order the stack first reads them.
const scanKeyAliasPrefix = "_logql_scan_key_"

// liftKeys defines in the scan's scope each read through a constant key
// of a table map column that a layer or a filter conjunct of above, or a
// projection of consumer, makes, and rewrites that read to the column it
// defines; it returns the layers that define them, one per map column and
// key, in the order the stack, then consumer, first reads them. A map
// column the stage or consumer reads as a whole is left as it is, since
// the scan reads it whole anyway.
//
// Above the scan's scope, a key read reads the map from a subquery, so the
// whole map is read from the table and handed up through every layer below
// the read; in the scan's scope it reads the key's subcolumn. Two such
// reads are a `by (...)` grouping key the consumer falls back to the
// structured metadata for, and an unwrap post-filter on `__error__`, which
// reads the conversion-error mark and so stays above. ClickHouse still
// pushes that filter into PREWHERE, where a whole map read is read for
// every row, including those the filter drops, while the key subcolumn is
// all the filter needs.
func (r *rowLayers) liftKeys(reads stageMaps, above []scanRest, consumer []chplan.Projection) []*chplan.Project {
	l := keyLift{rows: r, reads: reads}
	for i := range above {
		if layer := above[i].layer; layer != nil {
			layer.Projections[0].Expr = l.rewrite(layer.Projections[0].Expr, nil)
			continue
		}
		for j, conjunct := range above[i].conjuncts {
			above[i].conjuncts[j] = l.rewrite(conjunct, nil)
		}
	}
	for i := range consumer {
		consumer[i].Expr = l.rewrite(consumer[i].Expr, nil)
	}
	return l.lifted
}

// keyLift is the state of one [rowLayers.liftKeys]: the key reads it has
// lifted so far, by the table read each makes.
type keyLift struct {
	rows    *rowLayers
	reads   stageMaps
	aliases map[tableRead]string
	lifted  []*chplan.Project
}

// replace returns the column of the scan's scope that e reads, defining it
// on first use, or nil when e is not a read through a constant key — of
// its value ([chplan.MapAccess]) or of its presence
// ([chplan.FnMapKeysContain]) — of a map column the stage reads only by
// key.
func (l *keyLift) replace(e chplan.Expr) chplan.Expr {
	var read tableRead
	switch v := e.(type) {
	case *chplan.MapAccess:
		name, key, ok := constantKeyOf(v.Map, v.Key, l.reads.maps)
		if !ok {
			return nil
		}
		read = tableRead{column: name, key: key, keyed: true}
	case *chplan.FuncCall:
		if v.Fn != chplan.FnMapKeysContain {
			return nil
		}
		name, key, ok := constantKeyOf(v.Args[0], v.Args[1], l.reads.maps)
		if !ok {
			return nil
		}
		read = tableRead{column: name, key: key, keys: true}
	default:
		return nil
	}
	if slices.Contains(l.reads.whole, read.column) {
		return nil
	}
	alias, ok := l.aliases[read]
	if !ok {
		if l.aliases == nil {
			l.aliases = map[tableRead]string{}
		}
		alias = scanKeyAliasPrefix + strconv.Itoa(len(l.lifted))
		l.aliases[read] = alias
		layer := &chplan.Project{Projections: []chplan.Projection{{Expr: chplan.CloneExpr(e), Alias: alias}}}
		l.lifted = append(l.lifted, layer)
		l.rows.layers = append(l.rows.layers, layer)
	}
	return &chplan.ColumnRef{Name: alias}
}

// rewrite returns e with each map key read [keyLift.replace] lifts
// replaced by the column it defines; see [rewriteMapReads].
func (l *keyLift) rewrite(e chplan.Expr, bound []string) chplan.Expr {
	return rewriteMapReads(e, l.reads.maps, bound, func(read chplan.Expr) chplan.Expr { return l.replace(read) })
}

// rewriteMapReads returns e with replace applied to each read through a
// constant key of a column of maps — a [chplan.MapAccess] or a presence
// check, [chplan.FnMapContainsKey] or [chplan.FnMapKeysContain] — where
// replace returns non-nil, copying only the expressions on the way to a
// replaced read. It descends into the expressions such a read can sit in,
// and leaves any other expression as it is, so a read it does not reach is
// kept. bound are the parameters of the lambdas e sits in that are named
// like a column of maps: a read of that name reads the parameter, and is
// kept.
func rewriteMapReads(e chplan.Expr, maps, bound []string, replace func(chplan.Expr) chplan.Expr) chplan.Expr {
	recurse := func(x chplan.Expr) chplan.Expr { return rewriteMapReads(x, maps, bound, replace) }
	switch v := e.(type) {
	case *chplan.MapAccess:
		if !readsBound(v.Map, bound) {
			if out := replace(v); out != nil {
				return out
			}
		}
		if m, k := recurse(v.Map), recurse(v.Key); m != v.Map || k != v.Key {
			return &chplan.MapAccess{Map: m, Key: k}
		}
	case *chplan.Binary:
		if left, right := recurse(v.Left), recurse(v.Right); left != v.Left || right != v.Right {
			return &chplan.Binary{Op: v.Op, Left: left, Right: right}
		}
	case *chplan.FuncCall:
		if (v.Fn == chplan.FnMapContainsKey || v.Fn == chplan.FnMapKeysContain) && !readsBound(v.Args[0], bound) {
			if out := replace(v); out != nil {
				return out
			}
		}
		if args, changed := rewriteAllMapReads(v.Args, maps, bound, replace); changed {
			return &chplan.FuncCall{Fn: v.Fn, Args: args}
		}
	case *chplan.InList:
		left := recurse(v.Left)
		if list, changed := rewriteAllMapReads(v.List, maps, bound, replace); changed || left != v.Left {
			return &chplan.InList{Left: left, List: list, Negated: v.Negated}
		}
	case *chplan.Lambda:
		inner := bound
		for _, p := range v.Params {
			if slices.Contains(maps, p) {
				inner = append(slices.Clip(inner), p)
			}
		}
		if body := rewriteMapReads(v.Body, maps, inner, replace); body != v.Body {
			return &chplan.Lambda{Params: v.Params, Body: body}
		}
	}
	return e
}

// readsBound reports whether m is a column named like one of bound.
func readsBound(m chplan.Expr, bound []string) bool {
	ref, ok := m.(*chplan.ColumnRef)
	return ok && slices.Contains(bound, ref.Name)
}

// rewriteAllMapReads applies [rewriteMapReads] to each of exprs and
// reports whether any changed; the slice it returns is a copy when one
// did, and exprs itself otherwise.
func rewriteAllMapReads(exprs []chplan.Expr, maps, bound []string, replace func(chplan.Expr) chplan.Expr) ([]chplan.Expr, bool) {
	var out []chplan.Expr
	for i, e := range exprs {
		r := rewriteMapReads(e, maps, bound, replace)
		if r != e && out == nil {
			out = slices.Clone(exprs)
		}
		if out != nil {
			out[i] = r
		}
	}
	if out == nil {
		return exprs, false
	}
	return out, true
}

// presenceFromKeys returns e with each presence check of a constant key of
// a column of maps, [chplan.FnMapContainsKey], read from the column's keys
// subcolumn instead, [chplan.FnMapKeysContain]: in the scope that reads the
// table, ClickHouse then reads the keys alone rather than the whole map.
// It is for values: a filter conjunct's own mapContains is what a skip
// index over the map's keys matches.
func presenceFromKeys(e chplan.Expr, maps []string) chplan.Expr {
	return rewriteMapReads(e, maps, nil, func(read chplan.Expr) chplan.Expr {
		f, ok := read.(*chplan.FuncCall)
		if !ok || f.Fn != chplan.FnMapContainsKey {
			return nil
		}
		if _, _, constant := constantKeyOf(f.Args[0], f.Args[1], maps); !constant {
			return nil
		}
		return &chplan.FuncCall{Fn: chplan.FnMapKeysContain, Args: []chplan.Expr{chplan.CloneExpr(f.Args[0]), chplan.CloneExpr(f.Args[1])}}
	})
}

// gather walks items, the stack over base, and returns what it moves into
// the scan's scope, folds into the scan's filter and leaves above, with
// keyedThrough, first, wholeAtScan, admitted and levelBesideSource as
// [scanGather]'s.
func (r *rowLayers) gather(base chplan.Node, items []chplan.Node, reads stageMaps, keyedThrough int, first chplan.Expr, wholeAtScan, admitted []chplan.Expr, levelBesideSource bool) scanGather {
	aliases := map[string]bool{}
	for _, layer := range r.layers {
		aliases[layer.Projections[0].Alias] = true
	}
	scope := scanScope{aliases: aliases, defs: map[string]chplan.Expr{}, expanded: map[string]int{}}
	g := scanGather{reads: reads, base: base, keyedThrough: keyedThrough, first: first, wholeAtScan: wholeAtScan, admitted: admitted, levelBesideSource: levelBesideSource}
	for i, item := range items {
		keyed := i <= keyedThrough
		switch n := item.(type) {
		case *chplan.Project:
			g.takeLayer(&scope, i, keyed, n)
		case *chplan.Filter:
			g.takeFilter(&scope, i, keyed, n)
		}
	}
	g.demote(&scope)
	return g
}

// scanGather is the state of one [rowLayers.gatherAtScan] walk: what it
// has moved into the scan's scope and folded into its filter so far, and
// what it leaves above. The scope's sizes are a [scanScope] each method
// is passed.
type scanGather struct {
	reads stageMaps
	// keyedThrough is the place in the stack up to which a value or a
	// conjunct may move although it reads a map column the stage reads as
	// a whole, by key or whole ([orderedScanPrefix]); -1 when none may.
	keyedThrough int
	// first is the conjunct [orderedScanPrefix] names first. It joins the
	// scope whatever the scope's expansion when it reads only values in
	// the scope, and once it has moved, so does a conjunct up to
	// keyedThrough that does, so the scan reads the stage up to the line
	// filter in pipeline order.
	first chplan.Expr
	// wholeAtScan are the filter conjuncts reading a map column as a whole
	// that [wholeMapFiltersAhead] returns, which run where the table is read.
	wholeAtScan []chplan.Expr
	// admitted are the filter conjuncts [scanGather.overtaken] returned for
	// the gather without them. Each joins the scope whatever the scope's
	// expansion when it reads only values in the scope, and is left out of
	// the scope's sizes, so the gather moves every value and conjunct the
	// one without them moved.
	admitted []chplan.Expr
	// levelBesideSource reports that a filter conjunct on the
	// detected_level source joins the scope whatever its expansion, and
	// the normalised level with it, when each reads only values in the
	// scope.
	levelBesideSource bool
	// base is the stream scan with the conjuncts folded into its filter.
	base chplan.Node
	// layers are the moved layers, bottom first, and layerAt each one's
	// place in the stack; filtered are the moved filter conjuncts.
	layers   []*chplan.Project
	layerAt  []int
	filtered []chplan.Expr
	above    []scanRest
}

// scanRest is a layer, or a filter's remaining conjuncts, left above the
// scan's scope, at its place in the stack.
type scanRest struct {
	at        int
	layer     *chplan.Project
	conjuncts []chplan.Expr
}

// Every method below that decides a value or a conjunct by its place in the
// stack takes keyed, whether that place is up to keyedThrough, which
// [rowLayers.gather] computes once per place.

// joinsFirst reports whether a conjunct at a place up to keyedThrough
// (keyed) follows first, moved.
func (g *scanGather) joinsFirst(keyed bool) bool {
	return keyed && g.first != nil && slices.Contains(g.filtered, g.first)
}

// movable reports whether e, at a place keyed or not, may join scope.
func (g *scanGather) movable(scope *scanScope, keyed bool, e chplan.Expr) bool {
	return g.mapsAllow(keyed, e) && scope.admits(e)
}

// mapsAllow reports whether e may move as far as the map columns the stage
// reads as a whole go: it sits up to keyedThrough (keyed), or it reads no
// key of one.
func (g *scanGather) mapsAllow(keyed bool, e chplan.Expr) bool {
	return keyed || !g.reads.readsWholeKey(e)
}

// takeLayer moves the layer n, at place i, into the scope or leaves it
// above.
func (g *scanGather) takeLayer(scope *scanScope, i int, keyed bool, n *chplan.Project) {
	value := n.Projections[0]
	if g.levelBesideSource && value.Alias == detectedLevelAlias && scope.readsOnlyScope(value.Expr) {
		// Counted out of the scope's sizes: it stays only beside a moved
		// filter on its source ([scanGather.demote]), and a filter on the
		// level itself still pays for its expansion.
		g.place(scope, i, n)
		return
	}
	if !g.movable(scope, keyed, value.Expr) {
		g.above = append(g.above, scanRest{at: i, layer: n})
		return
	}
	scope.add(value.Expr)
	g.place(scope, i, n)
}

// place moves the layer n, at place i, into the scope.
func (g *scanGather) place(scope *scanScope, i int, n *chplan.Project) {
	value := n.Projections[0]
	scope.defs[value.Alias] = value.Expr
	g.layers = append(g.layers, n)
	g.layerAt = append(g.layerAt, i)
}

// takeFilter folds, moves or leaves above each conjunct of the filter n,
// at place i.
func (g *scanGather) takeFilter(scope *scanScope, i int, keyed bool, n *chplan.Filter) {
	var kept []chplan.Expr
	for _, conjunct := range conjuncts(n.Predicate) {
		switch {
		case g.reads.readsWhole(conjunct) && !keyed && !slices.Contains(g.wholeAtScan, conjunct):
			kept = append(kept, conjunct)
		case !scope.readsLayer(conjunct) && (len(g.filtered) == 0 || g.reads.readsWholeKey(conjunct) && !g.joinsFirst(keyed)):
			g.base = andFilter(g.base, conjunct)
		case !scope.readsLayer(conjunct):
			// Behind a moved filter it joins the moved ones in order; it
			// reads no value, so it adds nothing to expand.
			g.filtered = append(g.filtered, conjunct)
		case slices.Contains(g.admitted, conjunct) && g.mapsAllow(keyed, conjunct) && scope.readsOnlyScope(conjunct):
			// Left out of the scope's sizes, it leaves every value and
			// conjunct after it to move as it would without it.
			g.filtered = append(g.filtered, conjunct)
		case (g.joinsFirst(keyed) || conjunct == g.first) && scope.readsOnlyScope(conjunct):
			scope.add(conjunct)
			g.filtered = append(g.filtered, conjunct)
		case g.levelBesideSource && chplan.ReadsAnyColumn(conjunct, levelSourceAliases) && scope.readsOnlyScope(conjunct):
			scope.add(conjunct)
			g.filtered = append(g.filtered, conjunct)
		case g.movable(scope, keyed, conjunct):
			scope.add(conjunct)
			g.filtered = append(g.filtered, conjunct)
		default:
			kept = append(kept, conjunct)
		}
	}
	if len(kept) > 0 {
		g.above = append(g.above, scanRest{at: i, conjuncts: kept})
	}
}

// orderedScanPrefix finds, in items, the first filter conjunct that reads
// a layer and no map column as a whole, when a conjunct the pipeline runs
// after it reads no layer, no map column as a whole, and a table column that
// base's filter, the conjuncts ahead of the first one and the first one
// through the layers it reads do not already read. It returns the place of
// the filter holding that later conjunct and the first one, or a nil
// conjunct, and a place no caller reads, when there is none.
//
// On a server that runs a multi-step PREWHERE in the order of the WHERE
// conjuncts, ClickHouse reads each column at the first step that needs it,
// for the rows the steps ahead of it keep. Folded ahead of the first one,
// the later conjunct reads its column for the rows the first one drops;
// left above the scan, that column is read for every row the scan passes
// up. Up to the later conjunct, values and conjuncts then move into the
// scan's scope even when they read a map column the stage reads as a whole,
// so the stage reads as one scope in pipeline order there, as long as the
// first one moves.
func orderedScanPrefix(base chplan.Node, items []chplan.Node, values layerValues, reads stageMaps) (int, chplan.Expr) {
	early := tableReads{}
	if f, ok := base.(*chplan.Filter); ok {
		values.addTableReads(early, f.Predicate)
	}
	var first chplan.Expr
	for i, item := range items {
		f, ok := item.(*chplan.Filter)
		if !ok {
			continue
		}
		for _, conjunct := range conjuncts(f.Predicate) {
			switch {
			case reads.readsWhole(conjunct):
			case values.reads(conjunct):
				if first == nil {
					values.addTableReads(early, conjunct)
					first = conjunct
				}
			case first == nil:
				values.addTableReads(early, conjunct)
			case !early.covers(values.tableReads(conjunct)):
				return i, first
			}
		}
	}
	return 0, nil
}

// wholeMapFiltersAhead returns, when some filter conjunct of items reads
// no layer and no map column as a whole, each filter conjunct that reads a
// map column as a whole and no layer: a label filter on a stored label
// beside a line filter, for one, on either side of it. The conjunct that
// reads no whole map runs in the scan's filter, and on a server that orders
// a multi-step PREWHERE itself the conjunct found then runs in PREWHERE with
// it, so the columns the stage reads past the scan's filter — the series
// key's whole ResourceAttributes, for one — are read only for the granules
// both keep; left above the scan, the conjunct runs after those columns are
// read for every granule the scan's filter keeps. The server chooses the
// order of the two by its own measure, so it may read the whole map for
// rows the other conjunct drops, as the scan's WHERE of every release up to
// the per-row stage did. With no conjunct that reads no whole map, the
// scan's filter holds the stream selector alone, the server runs a filter
// left directly above the scan in PREWHERE itself, and the conjunct stays
// there.
func wholeMapFiltersAhead(items []chplan.Node, values layerValues, reads stageMaps) []chplan.Expr {
	var whole []chplan.Expr
	trigger := false
	for _, item := range items {
		f, ok := item.(*chplan.Filter)
		if !ok {
			continue
		}
		for _, conjunct := range conjuncts(f.Predicate) {
			switch {
			case values.reads(conjunct):
			case reads.readsWhole(conjunct):
				whole = append(whole, conjunct)
			default:
				trigger = true
			}
		}
	}
	if !trigger {
		return nil
	}
	return whole
}

// demote sends back to its place a moved layer that reads another value
// when no moved filter reads it: without one, the scope would read an
// alias where it is defined at no gain.
func (g *scanGather) demote(scope *scanScope) {
	needed := map[string]bool{}
	for _, conjunct := range g.filtered {
		addColumnsRead(needed, conjunct)
	}
	kept := g.layers[:0:0]
	for i := len(g.layers) - 1; i >= 0; i-- {
		value := g.layers[i].Projections[0]
		if g.keeps(scope, value, needed) {
			addColumnsRead(needed, value.Expr)
			kept = append(kept, g.layers[i])
			continue
		}
		g.above = append(g.above, scanRest{at: g.layerAt[i], layer: g.layers[i]})
	}
	slices.Reverse(kept)
	g.layers = kept
	slices.SortFunc(g.above, func(a, b scanRest) int { return a.at - b.at })
}

// rebuildAtScan stacks layers and the filter of filtered over base, then
// above in its order, records the nodes of the part over base in atScan,
// and returns the top of the stack.
func rebuildAtScan(base chplan.Node, layers []*chplan.Project, filtered []chplan.Expr, above []scanRest, atScan *[]chplan.Node) chplan.Node {
	node := base
	*atScan = (*atScan)[:0]
	for _, layer := range layers {
		layer.Input = node
		node = layer
		*atScan = append(*atScan, layer)
	}
	if len(filtered) > 0 {
		node = &chplan.Filter{Input: node, Predicate: conjunction(filtered)}
		*atScan = append(*atScan, node)
	}
	for _, item := range above {
		if item.layer != nil {
			item.layer.Input = node
			node = item.layer
			continue
		}
		node = &chplan.Filter{Input: node, Predicate: conjunction(item.conjuncts)}
	}
	return node
}

// stageMaps is what a stack reads of the table's map columns: their
// names, and those some expression of the stage, or of its consumer,
// reads as a whole in its own text.
type stageMaps struct {
	maps, whole []string
}

// stageMapReads collects the map columns of maps that consumer or an item
// of the stack reads as a whole.
func stageMapReads(maps []string, consumer []chplan.Projection, items []chplan.Node) stageMaps {
	m := stageMaps{maps: maps}
	for _, p := range consumer {
		m.noteWhole(p.Expr)
	}
	for _, item := range items {
		switch n := item.(type) {
		case *chplan.Project:
			m.noteWhole(n.Projections[0].Expr)
		case *chplan.Filter:
			m.noteWhole(n.Predicate)
		}
	}
	return m
}

// noteWhole records the map columns e reads as a whole.
func (m *stageMaps) noteWhole(e chplan.Expr) {
	forEachMapRead(e, m.maps, func(read tableRead) {
		if read.whole() && !slices.Contains(m.whole, read.column) {
			m.whole = append(m.whole, read.column)
		}
	})
}

// readsWhole reports whether e reads a map column as a whole.
func (m stageMaps) readsWhole(e chplan.Expr) bool {
	found := false
	forEachMapRead(e, m.maps, func(read tableRead) { found = found || read.whole() })
	return found
}

// readsWholeKey reports whether e reads a key of a map column the stage
// reads as a whole.
func (m stageMaps) readsWholeKey(e chplan.Expr) bool {
	found := false
	forEachMapRead(e, m.maps, func(read tableRead) {
		found = found || !read.whole() && slices.Contains(m.whole, read.column)
	})
	return found
}

// markAtScan marks [chplan.Project.OneScopeRows] on the Project directly
// above the part of the sealed stack [rowLayers.gatherAtScan] moved into
// the stream scan's scope, starting the walk at consumer. A part seal
// removed entirely, or one a filter sits directly above, marks nothing.
func (r *rowLayers) markAtScan(consumer *chplan.Project) {
	if len(r.atScan) == 0 {
		return
	}
	var parent chplan.Node = consumer
	for child := inputOf(parent); r.stackNode(child); child = inputOf(child) {
		if slices.Contains(r.atScan, child) {
			if p, ok := parent.(*chplan.Project); ok {
				p.OneScopeRows = true
			}
			return
		}
		parent = child
	}
}

// levelSourceAliases names the detected_level source, for
// [scanGather.levelBesideSource].
var levelSourceAliases = map[string]bool{levelSourceAlias: true}

// filtersLevelSource reports whether a filter conjunct of items reads the
// detected_level source.
func filtersLevelSource(items []chplan.Node) bool {
	for _, item := range items {
		if f, ok := item.(*chplan.Filter); ok && chplan.ReadsAnyColumn(f.Predicate, levelSourceAliases) {
			return true
		}
	}
	return false
}

// keeps reports whether the moved layer value stays in the scope, given
// needed, the columns the moved filters and the layers kept above it
// read: a value something there reads, one that reads no other value but the
// stream's keys ([streamKeysAlias]), and with levelBesideSource the normalised detected_level when a moved filter
// reads its source.
func (g *scanGather) keeps(scope *scanScope, value chplan.Projection, needed map[string]bool) bool {
	if needed[value.Alias] {
		return true
	}
	if g.levelBesideSource && value.Alias == detectedLevelAlias {
		return slices.ContainsFunc(g.filtered, func(conjunct chplan.Expr) bool {
			return chplan.ReadsAnyColumn(conjunct, levelSourceAliases)
		})
	}
	if !scope.readsLayer(value.Expr) {
		return true
	}
	read := map[string]bool{}
	addColumnsRead(read, value.Expr)
	delete(read, streamKeysAlias)
	for name := range read {
		if scope.aliases[name] {
			return false
		}
	}
	return true
}

// scanScope is the part of a stack [rowLayers.gatherAtScan] has moved into
// the stream scan's scope so far, and its size in expression nodes: the
// size of its text and its expanded size.
type scanScope struct {
	// aliases are every alias the stack defines; defs those of the
	// values in the scope.
	aliases map[string]bool
	defs    map[string]chplan.Expr
	// expanded memoises each scope alias's expanded size.
	expanded            map[string]int
	text, expandedTotal int
}

// readsLayer reports whether e reads an alias the stack defines.
func (s *scanScope) readsLayer(e chplan.Expr) bool {
	return chplan.ReadsAnyColumn(e, s.aliases)
}

// admits reports whether e — a layer's value or a filter conjunct — reads
// no alias outside the scope and keeps the scope within
// [maxScanScopeExpansion] once added.
func (s *scanScope) admits(e chplan.Expr) bool {
	return s.readsOnlyScope(e) && s.expandedTotal+s.expandedSize(e) <= maxScanScopeExpansion*(s.text+exprSize(e))
}

// readsOnlyScope reports whether e reads no alias outside the scope.
func (s *scanScope) readsOnlyScope(e chplan.Expr) bool {
	outside := false
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		if ref, ok := sub.(*chplan.ColumnRef); ok && s.aliases[ref.Name] {
			if _, in := s.defs[ref.Name]; !in {
				outside = true
			}
		}
		return !outside
	})
	return !outside
}

// add counts e into the scope's sizes.
func (s *scanScope) add(e chplan.Expr) {
	s.text += exprSize(e)
	s.expandedTotal += s.expandedSize(e)
}

// maxExpandedSize is what [scanScope.expandedSize] answers for any larger
// size: a stage that reads the labels before it several times multiplies the
// size, so a few dozen stages pass every integer's range. It is far past
// each bound a size is held against, and a sum of them stays in range.
const maxExpandedSize = 1 << 30

// expandedSize is e's size with every read of a scope alias replaced by
// the alias's own expanded size, at most [maxExpandedSize].
func (s *scanScope) expandedSize(e chplan.Expr) int {
	n := 0
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		ref, ok := sub.(*chplan.ColumnRef)
		if !ok {
			n++
			return true
		}
		def, isScope := s.defs[ref.Name]
		if !isScope {
			n++
			return true
		}
		if _, done := s.expanded[ref.Name]; !done {
			s.expanded[ref.Name] = s.expandedSize(def)
		}
		n = min(n+s.expanded[ref.Name], maxExpandedSize)
		return true
	})
	return n
}

// exprSize is the number of nodes of e.
func exprSize(e chplan.Expr) int {
	n := 0
	chplan.InspectExpr(e, func(chplan.Expr) bool {
		n++
		return true
	})
	return n
}

// conjunction ANDs preds left to right.
func conjunction(preds []chplan.Expr) chplan.Expr {
	return joinOperands(chplan.OpAnd, preds)
}

// joinOperands folds operands, of which there is at least one, with op.
func joinOperands(op chplan.BinaryOp, operands []chplan.Expr) chplan.Expr {
	out := operands[0]
	for _, operand := range operands[1:] {
		out = &chplan.Binary{Op: op, Left: out, Right: operand}
	}
	return out
}

// forEachMapRead calls visit for each read e makes of a column of maps:
// keyed, with the key, for a read through a constant key; keys for the
// presence of a constant key read through [chplan.FnMapKeysContain]; and
// whole for any other read.
func forEachMapRead(e chplan.Expr, maps []string, visit func(read tableRead)) {
	chplan.InspectExpr(e, func(sub chplan.Expr) bool {
		switch v := sub.(type) {
		case *chplan.MapAccess:
			if name, key, ok := constantKeyOf(v.Map, v.Key, maps); ok {
				visit(tableRead{column: name, key: key, keyed: true})
				return false
			}
		case *chplan.FuncCall:
			if v.Fn == chplan.FnMapKeysContain && len(v.Args) == 2 {
				if name, _, ok := constantKeyOf(v.Args[0], v.Args[1], maps); ok {
					visit(tableRead{column: name, keys: true})
					return false
				}
			}
		case *chplan.ColumnRef:
			if slices.Contains(maps, v.Name) {
				visit(tableRead{column: v.Name})
			}
		}
		return true
	})
}

// constantKeyOf reports whether m is a column of maps and key a constant,
// and returns the column's name and the key.
func constantKeyOf(m, key chplan.Expr, maps []string) (string, string, bool) {
	ref, isColumn := m.(*chplan.ColumnRef)
	lit, constant := key.(*chplan.LitString)
	if !isColumn || !constant || !slices.Contains(maps, ref.Name) {
		return "", "", false
	}
	return ref.Name, lit.V, true
}

// logMapColumns names the map columns of the logs table s.
func logMapColumns(s schema.Logs) []string {
	columns := [...]string{s.ResourceAttributesColumn, s.AttributesColumn, s.ScopeAttributesColumn}
	maps := make([]string, 0, len(columns))
	for _, name := range columns {
		if name != "" {
			maps = append(maps, name)
		}
	}
	return maps
}
