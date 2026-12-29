package chsql

import (
	"hash/maphash"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/tsouza/cerberus/internal/chplan"
)

// literal_tables.go renders a statement past the emitted-statement bound in
// a compact form, whose size grows by each comparison's literal rather than
// by its text.
//
// A TraceQL filter of thousands of distinct comparisons, `{ name > "a0" &&
// name > "a1" && … }`, and a tall chain of distinct spanset filters,
// `{ .a = 0 } >> { .a = 1 } >> …`, lower to comparisons that differ only in
// their literal. Written whole, each costs the statement its value's text,
// its operator and its literal at every place the statement reads it: an
// /api/search statement reads a filter's comparisons in the PREWHERE of its
// span read, in the PREWHERE of its trace-limit subquery, and in the column
// of each field whose matched value the response carries, and an unscoped
// attribute's value is about 100 bytes of SQL. Such a statement outgrows
// ClickHouse's max_query_size long before its query outgrows the query size
// cap.
//
// A statement whose rendering is past the bound once its arguments are
// written in renders again in the compact form (EmitCounted), and, if that
// is past the bound too, in the compact form whose folds leave out the
// disjunction of their operands' filters that ClickHouse prunes their reads
// by. In the compact form:
//
//   - a long chain of AND or OR (logical_chain.go), or a long list of
//     conjuncts, writes the comparisons of one template, those of one value
//     with one operator and literals of one kind, as one array predicate
//     over their literals: `arrayAll(_lit_k -> (_lit_v > _lit_k), <list>)`
//     for AND and arrayExists for OR, with the value bound once per row as
//     _lit_v, so an attribute's lookup and conversion are computed once per
//     row and not once per comparison. An event or link comparison's
//     template reads its elements' values once into an array, which an
//     arrayExists compares each literal with;
//   - a membership test of more than maxNestedLogicalOperands literals of
//     one kind, `x IN (…)`, tests membership in their list;
//   - the fold's marks (spanset_chain_fold.go) write a run of operands whose
//     own conjuncts are comparisons of one template as one arrayMap over
//     their literals, and its pruning disjunction of more than
//     maxNestedLogicalOperands operands writes their comparisons of one
//     template as one arrayExists over their literals;
//   - each distinct list of literals is a WITH alias of the statement,
//     written once however many places read it (emitBound);
//   - so is each distinct lambda of at least minNamedLambdaBytes: a PromQL
//     query of several native-histogram functions computes each over its own
//     relation with the same lambdas, which are most of its statement.
//     ClickHouse resolves the names a lambda's body reads where the alias is
//     used, as it does where the lambda is written. A plan stacking more than
//     maxNamedLambdaLevels range-vector levels writes its lambdas out.
//
// The compact form computes what the comparisons compute. A binary
// comparison of a NULL value is NULL, and so is a chain of them under
// ClickHouse's three-valued and/or, so the array predicate of a binary
// template is NULL where its bound value is NULL; elsewhere each comparison
// is 0 or 1. An event or link comparison is an arrayExists, never NULL.
//
// A lambda predicate prunes nothing by the table's indexes, so only a
// statement ClickHouse would refuse to parse renders in the compact form;
// every other statement renders as it did, but for a fold over more than
// maxNestedLogicalOperands operands (emitter.listedOperands). Its marks and
// its pruning disjunction write their comparisons of one template over
// their literals in the full form too, each list written where it is read,
// and the disjunction's equalities of a column as the column's membership
// in their list, which prunes as the equalities do: ClickHouse's cost grows
// with every comparison the statement writes, however short.

// The lambda parameters of the compact form: the bound value, a literal of
// the list, and an element of an event or link value array.
const (
	literalValueParam   = "_lit_v"
	literalParam        = "_lit_k"
	literalElementParam = "_lit_e"
)

// literalTablePrefix starts the alias of a list of literals, suffixed by its
// position in the statement's lists; no column of a spans table starts with
// it.
const literalTablePrefix = "_cerberus_literals_"

// namedLambdaPrefix starts the alias of a lambda, suffixed by its position
// in the statement's lambdas.
const namedLambdaPrefix = "_fn_"

// minNamedLambdaBytes is the shortest lambda the compact form names, its
// arguments written in: past the bytes its declaration and one use of its name
// add, so that naming one pays from about its second use.
const minNamedLambdaBytes = 24

// maxNamedLambdaLevels is the most range-vector levels ([gridCarrierNesting])
// a plan whose lambdas are named may stack. Each level reads the relation under
// it at least twice, so past it what the emitted-statement bound refuses is a
// query whose reads, and not only its text, have multiplied: a fourth level
// over a mixed relation runs past any query timeout.
const maxNamedLambdaLevels = 3

// literalTables are the lists of literals a statement in the compact form
// reads, each declared once on the statement. byHash finds a list by the
// hash of its literals, compared with Equal only where the hashes agree.
// unprunedFolds renders each fold without the disjunction of its operands'
// filters (spanset_chain_fold.go), which writes each filter whole.
type literalTables struct {
	lists         [][]chplan.Expr
	byHash        map[uint64][]int
	seed          maphash.Seed
	unprunedFolds bool

	// nameLambdas makes the statement declare its lambdas. lambdas are the lambdas the statement names, each after the ones its
	// body reads; lambdaAt is each one's position by its rendering.
	nameLambdas bool
	lambdas     []PreRenderedSQL
	lambdaAt    map[renderedKey]int
}

// newLiteralTables returns the empty tables of a statement for n.
func newLiteralTables(n chplan.Node, unprunedFolds bool) *literalTables {
	levels, _ := gridCarrierNesting(n)
	return &literalTables{
		byHash: map[uint64][]int{}, seed: maphash.MakeSeed(), unprunedFolds: unprunedFolds,
		nameLambdas: levels <= maxNamedLambdaLevels, lambdaAt: map[renderedKey]int{},
	}
}

// lambdaAlias returns the alias of the rendered lambda r, adding it, or
// ok=false when r is written where it is read: a short one, or one that holds
// a subquery, which may read a CTE of the scope it is written in.
func (t *literalTables) lambdaAlias(r PreRenderedSQL) (name string, ok bool) {
	if !t.nameLambdas || inlinedLength(len(r.SQL), r.Args) < minNamedLambdaBytes || strings.Contains(r.SQL, "SELECT ") {
		return "", false
	}
	key := keyOfRendering(r)
	at, seen := t.lambdaAt[key]
	if !seen {
		at = len(t.lambdas)
		t.lambdas = append(t.lambdas, r)
		t.lambdaAt[key] = at
	}
	return namedLambdaPrefix + strconv.Itoa(at+1), true
}

// alias returns the alias of the list lits, adding it.
func (t *literalTables) alias(lits []chplan.Expr) string {
	h := literalListHash(t.seed, lits)
	for _, i := range t.byHash[h] {
		if slices.EqualFunc(t.lists[i], lits, func(a, b chplan.Expr) bool { return a.Equal(b) }) {
			return literalTableAlias(i)
		}
	}
	t.lists = append(t.lists, lits)
	t.byHash[h] = append(t.byHash[h], len(t.lists)-1)
	return literalTableAlias(len(t.lists) - 1)
}

// literalTableAlias is the alias of the i-th list.
func literalTableAlias(i int) string {
	return literalTablePrefix + strconv.Itoa(i+1)
}

// declare declares each list and then each lambda, which may read the lists,
// on q. A list is an array literal of its literals, each rendered as the
// comparison it came from renders it, but for a list of floats: their decimal texts (InlineLit) in an array cast to Array(Float64)
// once, which types each a Float64 as a comparison's `toFloat64(?)` does,
// where a bound float costs the cast clickhouse-go writes around it.
func (t *literalTables) declare(q *QueryBuilder) {
	for i, lits := range t.lists {
		q.WithValue(literalTableAlias(i), literalListFrag(lits))
	}
	for i, lambda := range t.lambdas {
		q.WithValue(namedLambdaPrefix+strconv.Itoa(i+1), Spliced(lambda))
	}
}

// literalListFrag renders lits as the array literal a list of literals
// declares (literalTables.declare).
func literalListFrag(lits []chplan.Expr) Frag {
	elems := make([]Frag, len(lits))
	floats := true
	for j, l := range lits {
		elems[j] = exprFrag(l)
		if f, ok := l.(*chplan.LitFloat); ok {
			elems[j] = InlineLit(f.V)
		} else {
			floats = false
		}
	}
	list := Array(elems...)
	if floats {
		list = Cast(list, "Array(Float64)")
	}
	return list
}

// literalList renders the list of literals lits: the alias of its
// declaration in t, the compact form's lists, or, in the full form, t nil,
// the array literal itself, which the statement writes where it reads it.
func literalList(t *literalTables, lits []chplan.Expr) Frag {
	if t == nil {
		return literalListFrag(lits)
	}
	return BareIdent(t.alias(lits))
}

// checkpoint returns a function that puts t back as it is now.
func (t *literalTables) checkpoint() func() {
	n, lambdas := len(t.lists), len(t.lambdas)
	return func() {
		for _, lambda := range t.lambdas[lambdas:] {
			delete(t.lambdaAt, keyOfRendering(lambda))
		}
		t.lambdas = t.lambdas[:lambdas]
		for i := n; i < len(t.lists); i++ {
			h := literalListHash(t.seed, t.lists[i])
			t.byHash[h] = slices.DeleteFunc(t.byHash[h], func(j int) bool { return j == i })
		}
		t.lists = t.lists[:n]
	}
}

// literalListHash hashes the kinds and values of lits.
func literalListHash(seed maphash.Seed, lits []chplan.Expr) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	for _, l := range lits {
		switch v := l.(type) {
		case *chplan.LitString:
			_ = h.WriteByte('s')
			writeKeyWord(&h, uint64(len(v.V)))
			_, _ = h.WriteString(v.V)
		case *chplan.LitInt:
			_ = h.WriteByte('i')
			writeKeyWord(&h, uint64(v.V)) //nolint:gosec // G115: the hash reads the integer's bits.
		case *chplan.LitFloat:
			_ = h.WriteByte('f')
			writeKeyWord(&h, math.Float64bits(v.V))
		}
	}
	return h.Sum64()
}

// literalComparison is a comparison of a value with a literal: a binary
// comparison of value with lit, or an event or link comparison, nested,
// whose elements' values are compared with lit.
type literalComparison struct {
	value  chplan.Expr
	nested *chplan.NestedArrayExists
	op     chplan.BinaryOp
	lit    chplan.Expr
}

// literalComparisonOps are the operators a literal comparison compares
// with.
var literalComparisonOps = map[chplan.BinaryOp]bool{
	chplan.OpEq: true, chplan.OpNe: true,
	chplan.OpLt: true, chplan.OpLe: true,
	chplan.OpGt: true, chplan.OpGe: true,
}

// literalComparisonOf reads x as a comparison of a value with a string, an
// integer or a float literal.
func literalComparisonOf(x chplan.Expr) (literalComparison, bool) {
	switch v := x.(type) {
	case *chplan.Binary:
		if c, ok := regexComparisonOf(v); ok {
			return c, true
		}
		if literalComparisonOps[v.Op] && listedLiteral(v.Right) && !listedLiteral(v.Left) {
			return literalComparison{value: v.Left, op: v.Op, lit: v.Right}, true
		}
	case *chplan.NestedArrayExists:
		if v.Presence == chplan.PresenceCompare && literalComparisonOps[v.Op] && listedLiteral(v.Value) {
			return literalComparison{nested: v, op: v.Op, lit: v.Value}, true
		}
	}
	return literalComparison{}, false
}

// regexComparisonOf reads a regex test of a value with a string pattern as
// the comparison the Builder renders it as (Builder.regexMatcher): a pattern
// whose anchored form matches one literal alone as `=` (`!=` for `!~`) with
// that literal, any other as a match (or non-match) of its anchored form.
func regexComparisonOf(v *chplan.Binary) (literalComparison, bool) {
	pattern, ok := v.Right.(*chplan.LitString)
	if (v.Op != chplan.OpMatch && v.Op != chplan.OpNotMatch) || !ok || listedLiteral(v.Left) {
		return literalComparison{}, false
	}
	anchored := anchoredRegexPattern(pattern).(*chplan.LitString)
	if set, ok := anchoredRegexLiteralSet(anchored.V); ok && len(set) == 1 {
		op := chplan.OpEq
		if v.Op == chplan.OpNotMatch {
			op = chplan.OpNe
		}
		return literalComparison{value: v.Left, op: op, lit: &chplan.LitString{V: set[0]}}, true
	}
	return literalComparison{value: v.Left, op: v.Op, lit: anchored}, true
}

// listedLiteral reports whether x is a literal a list of literals holds: a
// string, an integer, or a float that is finite and not a negative zero,
// which the Builder writes in SQL syntax of its own.
func listedLiteral(x chplan.Expr) bool {
	switch v := x.(type) {
	case *chplan.LitString, *chplan.LitInt:
		return true
	case *chplan.LitFloat:
		return listedFloat(v.V)
	}
	return false
}

// listedFloat reports whether a list of literals holds the float v.
func listedFloat(v float64) bool {
	return !math.IsInf(v, 0) && !math.IsNaN(v) && !(v == 0 && math.Signbit(v))
}

// sameLiteralKind reports whether a and b are literals of one kind.
func sameLiteralKind(a, b chplan.Expr) bool {
	switch a.(type) {
	case *chplan.LitString:
		_, ok := b.(*chplan.LitString)
		return ok
	case *chplan.LitInt:
		_, ok := b.(*chplan.LitInt)
		return ok
	case *chplan.LitFloat:
		_, ok := b.(*chplan.LitFloat)
		return ok
	}
	return false
}

// listedInList returns, in the compact form, the alias of the list of v's
// elements, for a membership test of more than maxNestedLogicalOperands
// literals of one kind; `x IN <alias>` tests membership in the aliased
// array as `x IN (<elements>)` does.
func (b *Builder) listedInList(v *chplan.InList) (string, bool) {
	t := b.literalTables()
	if t == nil || len(v.List) <= maxNestedLogicalOperands {
		return "", false
	}
	for _, e := range v.List {
		if !listedLiteral(e) || !sameLiteralKind(v.List[0], e) {
			return "", false
		}
	}
	return t.alias(v.List), true
}

// templateHash hashes what c's template is: its kind, its operator, its
// literal's kind and its value, or the fields of its nested comparison
// other than the literal. exact is false when the hash does not read the
// value whole (exprKeys), and c then takes a template of its own.
func (c literalComparison) templateHash(keys *exprKeys) (hash uint64, exact bool) {
	var h maphash.Hash
	h.SetSeed(keys.seed)
	field := func(s string) {
		writeKeyWord(&h, uint64(len(s)))
		_, _ = h.WriteString(s)
	}
	field(string(c.op))
	switch c.lit.(type) {
	case *chplan.LitString:
		field("string")
	case *chplan.LitInt:
		field("int")
	case *chplan.LitFloat:
		field("float")
	}
	if c.nested != nil {
		field(c.nested.Column)
		field(c.nested.SubField)
		field(c.nested.Key)
		field(strconv.FormatBool(c.nested.Numeric))
		return h.Sum64(), true
	}
	key := keys.of(c.value)
	writeKeyWord(&h, key.hash)
	return h.Sum64(), key.exact
}

// sameTemplate reports whether c and o differ only in their literal, of one
// kind.
func (c literalComparison) sameTemplate(o literalComparison) bool {
	if c.op != o.op || (c.nested == nil) != (o.nested == nil) || !sameLiteralKind(c.lit, o.lit) {
		return false
	}
	if c.nested != nil {
		n, m := c.nested, o.nested
		return n.Column == m.Column && n.SubField == m.SubField && n.Key == m.Key && n.Numeric == m.Numeric
	}
	return c.value.Equal(o.value)
}

// boundValue is what the comparisons of c's template read once per row:
// the value, or for an event or link comparison the array of its elements'
// values.
func (c literalComparison) boundValue() Frag {
	if c.nested == nil {
		return exprFrag(c.value)
	}
	elem := BareIdent(literalElementParam)
	return Call("arrayMap", Lambda1(literalElementParam, nestedElementValue(c.nested, elem)), Qual(c.nested.Column, c.nested.SubField))
}

// holds renders the comparison of c's template of the bound value
// (literalValueParam) with a literal (literalParam).
func (c literalComparison) holds() Frag {
	if c.op == chplan.OpMatch || c.op == chplan.OpNotMatch {
		return c.matches(true)
	}
	if c.nested == nil {
		return exprFrag(&chplan.Binary{Op: c.op, Left: &chplan.BareIdent{Name: literalValueParam}, Right: &chplan.BareIdent{Name: literalParam}})
	}
	elem := exprFrag(&chplan.Binary{Op: c.op, Left: &chplan.BareIdent{Name: literalElementParam}, Right: &chplan.BareIdent{Name: literalParam}})
	return Call("arrayExists", Lambda1(literalElementParam, elem), BareIdent(literalValueParam))
}

// matches renders the match of the bound value with an anchored pattern of
// the list (literalParam), negated for OpNotMatch, guarded as goRegexMatch
// guards a subject that may hold invalid UTF-8 when readsInvalid: a pattern
// that reads no invalid byte matches the same either way.
func (c literalComparison) matches(readsInvalid bool) Frag {
	reading := subjectPlain
	if readingOf(c.value) == subjectValid {
		reading = subjectValid
	}
	m := goRegexMatch(BareIdent(literalValueParam), BareIdent(literalParam), readsInvalid, reading)
	if c.op == chplan.OpNotMatch {
		m = Not(m)
	}
	return m
}

// literalGroup is the positions, among the expressions literalGroupsOf
// read, of comparisons of one template, and their comparisons; an
// expression that is no such comparison is a group of its own, without
// comparisons.
type literalGroup struct {
	at    []int
	comps []literalComparison
}

// literalGroupsOf groups exprs by template, in the order of each group's
// first expression. With runs, a group is a run of consecutive expressions.
func literalGroupsOf(exprs []chplan.Expr, keys *exprKeys, runs bool) []literalGroup {
	var groups []literalGroup
	byHash := map[uint64][]int{}
	for i, x := range exprs {
		c, ok := literalComparisonOf(x)
		if !ok {
			groups = append(groups, literalGroup{at: []int{i}})
			continue
		}
		h, exact := c.templateHash(keys)
		if exact {
			candidates := byHash[h]
			if runs && len(groups) > 0 {
				candidates = []int{len(groups) - 1}
			}
			joined := false
			for _, g := range candidates {
				if gr := &groups[g]; len(gr.comps) > 0 && gr.comps[0].sameTemplate(c) {
					gr.at, gr.comps = append(gr.at, i), append(gr.comps, c)
					joined = true
					break
				}
			}
			if joined {
				continue
			}
			byHash[h] = append(byHash[h], len(groups))
		}
		groups = append(groups, literalGroup{at: []int{i}, comps: []literalComparison{c}})
	}
	return groups
}

// holds renders the comparison of g's template of the bound value with a
// literal: for a regex template, guarded against invalid UTF-8 when one of
// g's patterns reads an invalid byte.
func (g literalGroup) holds() Frag {
	c := g.comps[0]
	if c.op != chplan.OpMatch && c.op != chplan.OpNotMatch {
		return c.holds()
	}
	return c.matches(slices.ContainsFunc(g.comps, func(o literalComparison) bool {
		return regexReadsInvalidUTF8(o.lit.(*chplan.LitString).V)
	}))
}

// literals is the list of g's literals.
func (g literalGroup) literals() []chplan.Expr {
	lits := make([]chplan.Expr, len(g.comps))
	for i, c := range g.comps {
		lits[i] = c.lit
	}
	return lits
}

// listed reports whether g renders over a list of literals: it holds
// comparisons of one template, more than one.
func (g literalGroup) listed() bool {
	return len(g.comps) > 1
}

// literalTables returns the lists of literals of the statement b renders
// in the compact form, nil when it renders in the full form.
func (b *Builder) literalTables() *literalTables {
	if b.env == nil {
		return nil
	}
	return b.env.literals
}

// exprKeys returns the hashes of the expressions b renders, made on first
// use.
func (b *Builder) exprKeys() *exprKeys {
	if b.chainKeys == nil {
		b.chainKeys = newExprKeys()
	}
	return b.chainKeys
}

// chainParts renders the operands of a chain of op, AND or OR, as the parts
// the chain joins: each operand, or, in the compact form and for a chain
// longer than maxNestedLogicalOperands, the parts listedParts renders.
func (b *Builder) chainParts(op chplan.BinaryOp, operands []chplan.Expr) []Frag {
	if b.literalTables() == nil || len(operands) <= maxNestedLogicalOperands {
		parts := make([]Frag, len(operands))
		for i, x := range operands {
			parts[i] = exprFrag(x)
		}
		return parts
	}
	return b.listedParts(op, operands)
}

// listedParts renders the operands of a chain of op, AND or OR, as the parts
// the chain joins, each group of comparisons of one template as one
// predicate over its literals, in place of its first comparison. A group of
// equalities of a column joined by OR, in the full form, is the column's
// membership in the list, which ClickHouse prunes its reads by through the
// column's sorting key or skip index as it does by each equality; any other
// group is an array predicate over the list (literalGroup.listPredicate).
func (b *Builder) listedParts(op chplan.BinaryOp, operands []chplan.Expr) []Frag {
	t := b.literalTables()
	groups := literalGroupsOf(operands, b.exprKeys(), false)
	parts := make([]Frag, len(groups))
	for i, g := range groups {
		if !g.listed() {
			parts[i] = exprFrag(operands[g.at[0]])
			continue
		}
		c := g.comps[0]
		if _, column := c.value.(*chplan.ColumnRef); t == nil && op == chplan.OpOr && column && c.op == chplan.OpEq {
			parts[i] = exprFrag(&chplan.InList{Left: c.value, List: g.literals()})
			continue
		}
		parts[i] = g.listPredicate(op, literalList(t, g.literals()))
	}
	return parts
}

// listPredicate renders g's comparisons joined by op, AND or OR, as one
// array predicate over list, the list of g's literals: arrayAll for AND and
// arrayExists for OR, NULL where the bound value is NULL for a binary
// template.
func (g literalGroup) listPredicate(op chplan.BinaryOp, list Frag) Frag {
	fn := "arrayExists"
	if op == chplan.OpAnd {
		fn = "arrayAll"
	}
	c := g.comps[0]
	pred := Call(fn, Lambda1(literalParam, g.holds()), list)
	if c.nested == nil {
		pred = If(Call("isNull", BareIdent(literalValueParam)), InlineLit(nil), pred)
	}
	return foldBind(literalValueParam, c.boundValue(), pred)
}

// ownMarks renders the array of the fold's operands' own conjuncts, own,
// 1 for an operand without one: in the compact form, or for more than
// maxNestedLogicalOperands operands (listedOperands), each run of operands
// whose own conjuncts are comparisons of one template as one arrayMap over
// its literals, and the array as the concatenation of the runs and of the
// arrays of the operands between them.
func (e *emitter) ownMarks(own []chplan.Expr) Frag {
	mark := func(p chplan.Expr) Frag {
		if p == nil {
			return InlineLit(1)
		}
		return exprFrag(p)
	}
	if !e.listedOperands(len(own)) {
		marks := make([]Frag, len(own))
		for i, p := range own {
			marks[i] = mark(p)
		}
		return Array(marks...)
	}
	var parts, between []Frag
	flush := func() {
		if len(between) > 0 {
			parts = append(parts, Array(between...))
			between = nil
		}
	}
	for _, g := range literalGroupsOf(own, newExprKeys(), true) {
		if !g.listed() {
			for _, i := range g.at {
				between = append(between, mark(own[i]))
			}
			continue
		}
		flush()
		c := g.comps[0]
		parts = append(parts, foldBind(literalValueParam, c.boundValue(),
			Call("arrayMap", Lambda1(literalParam, g.holds()), literalList(e.literals, g.literals()))))
	}
	flush()
	if len(parts) == 1 {
		return parts[0]
	}
	return Call("arrayConcat", parts...)
}

// listedOperands reports whether the fold's marks, and the disjunction it
// prunes its reads by (operandMarks.pruning), write the comparisons of one
// template among its n operands as one predicate over their literals: in
// the compact form, and for more than maxNestedLogicalOperands operands in
// the full form too. ClickHouse's cost for a statement grows with every
// comparison it writes, at each place the statement reads it, however
// short: a fold over thousands of `SpanName = ?` keeps within the
// emitted-statement bound written whole and costs ClickHouse minutes where
// the same fold over their literals costs seconds.
func (e *emitter) listedOperands(n int) bool {
	return e.literals != nil || n > maxNestedLogicalOperands
}
