package chsql

// NOT KILLABLE — documented, not defended by a test.
//
// histogram_vector_join.go:`outerProjs := make([]Frag, 0, len(cols)+1)`
// (ARITHMETIC_BASE, `+` -> `-`) is EQUIVALENT. The expression is only the
// capacity hint of `outerProjs`, which is appended to and handed to
// QueryBuilder.Select, which appends its elements onto the builder's own
// select list; the slice itself never reaches the SQL. A capacity changes
// no element and no length, so the SQL is the same under any capacity make
// accepts. The mutant's capacity is never negative: every caller passes a
// fixed list of at least a native histogram's twelve columns
// (histogramVectorJoinFieldCols, histogramFloatVectorJoinHistCols,
// mixedVectorJoinFieldCols).
