// longest-first.mjs — longest-processing-time-first placement of measured
// work onto parallel bins, shared by the fan-outs that balance tests by their
// measured time: chdb-roundtrip.mjs (assignLegs) and go-test-fanout.mjs
// (partitionByCost).
//
// No env inputs; it is a library, not a step.

/**
 * Places every `{ key, seconds }` item, longest first (ties by key, in code
 * unit order), onto the bin of `loads` with the least load so far (ties to
 * the lowest index), adding its seconds to that bin. `loads` is updated in
 * place, so a caller can start bins from a load they already carry. Returns
 * Map key → 0-based bin index.
 */
export function placeLongestFirst(items, loads) {
  const order = items.slice().sort((a, b) => b.seconds - a.seconds || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
  const binOf = new Map();
  for (const { key, seconds } of order) {
    let lightest = 0;
    for (let bin = 1; bin < loads.length; bin++) if (loads[bin] < loads[lightest]) lightest = bin;
    loads[lightest] += seconds;
    binOf.set(key, lightest);
  }
  return binOf;
}
