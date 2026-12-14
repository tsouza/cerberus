package promql

// NOT KILLABLE — documented, not defended by a test.
//
// histogram_exponential_bounds.go:ExponentialBucketBound:`schema < 0`
// (CONDITIONALS_BOUNDARY, `schema < 0` -> `schema <= 0`) is EQUIVALENT. The
// two guards disagree only at schema 0, which the original sends down the
// fraction-table branch and the mutant down the coarse branch:
//
//   - original: exponentialBounds[0] holds the one fraction 0.5, so the bound
//     is Ldexp(0.5, (idx >> 0) + 1) = Ldexp(0.5, idx+1), and MaxFloat64 where
//     idx+1 is overflowBoundExponent+1;
//   - mutant: the bound is Ldexp(1, idx << 0) = Ldexp(1, idx), and MaxFloat64
//     where idx is overflowBoundExponent.
//
// Ldexp(0.5, idx+1) and Ldexp(1, idx) are the same float64 for every idx —
// both are the power of two 2^idx, rounded the same way where it is subnormal
// or 0 — and both branches answer MaxFloat64 at the same index. The answer is
// the same at every index, so no test can tell the two apart.
