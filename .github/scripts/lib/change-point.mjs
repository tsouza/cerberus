// change-point.mjs — E-Divisive means change-point detection, as Apache Otava
// (formerly DataStax Hunter) runs it over a performance series.
//
// A series is split where the energy statistic of Matteson and James (2014,
// alpha = 1) peaks: the point that best separates the values before it from
// the values after it. A split counts when Welch's t-test between the two
// sides gives a p-value at most maxPvalue and the step between their means is
// at least minMagnitude; each side is then split again, until no split
// counts. Otava replaced E-Divisive's permutation test with this t-test,
// which is deterministic and needs no resampling.
//
// Exports:
//   changePoints(xs, { minSegment, maxPvalue, minMagnitude })
//     → [{ index, pvalue, before, after }], ascending by index: index is the
//       first value after the change; before and after are the means of the
//       two sides it was judged between.
//   welch(a, b) → the two-sided p-value of Welch's t-test.

// bestSplit is the best split of xs[lo, hi) with at least minSegment
// values on each side: the index where the energy statistic peaks, or -1.
function bestSplit(xs, lo, hi, minSegment) {
  const n = hi - lo;
  if (n < 2 * minSegment) return -1;
  // dist(i, j) summed over the pairs inside [lo, hi).
  let total = 0;
  for (let i = lo; i < hi; i++) for (let j = i + 1; j < hi; j++) total += Math.abs(xs[i] - xs[j]);
  // left is the pairs' sum inside [lo, t), right inside [t, hi).
  let left = 0;
  let right = total;
  let best = -1;
  let bestQ = -Infinity;
  for (let t = lo; t < hi - 1; t++) {
    // Move xs[t] from the right side to the left one.
    for (let i = lo; i < t; i++) left += Math.abs(xs[i] - xs[t]);
    for (let j = t + 1; j < hi; j++) right -= Math.abs(xs[t] - xs[j]);
    const split = t + 1;
    const m = split - lo;
    const r = hi - split;
    if (m < minSegment || r < minSegment) continue;
    const between = total - left - right;
    const q = ((m * r) / n) * ((2 * between) / (m * r) - (2 * left) / (m * (m - 1)) - (2 * right) / (r * (r - 1)));
    if (q > bestQ) {
      bestQ = q;
      best = split;
    }
  }
  return best;
}

function mean(xs) {
  return xs.reduce((a, b) => a + b, 0) / xs.length;
}

function variance(xs, m) {
  return xs.reduce((a, x) => a + (x - m) ** 2, 0) / (xs.length - 1);
}

// welch is the two-sided p-value of Welch's t-test between a and b. Two
// samples with no variance at all differ for certain when their means do.
export function welch(a, b) {
  const ma = mean(a);
  const mb = mean(b);
  const va = variance(a, ma) / a.length;
  const vb = variance(b, mb) / b.length;
  if (va + vb === 0) return ma === mb ? 1 : 0;
  const t = (ma - mb) / Math.sqrt(va + vb);
  const df = (va + vb) ** 2 / (va ** 2 / (a.length - 1) + vb ** 2 / (b.length - 1));
  return incompleteBeta(df / (df + t * t), df / 2, 1 / 2);
}

// changePoints finds the change points of xs (see the header).
export function changePoints(xs, { minSegment, maxPvalue, minMagnitude }) {
  const found = [];
  const pending = [[0, xs.length]];
  while (pending.length > 0) {
    const [lo, hi] = pending.pop();
    const split = bestSplit(xs, lo, hi, minSegment);
    if (split < 0) continue;
    const a = xs.slice(lo, split);
    const b = xs.slice(split, hi);
    const pvalue = welch(a, b);
    const before = mean(a);
    const after = mean(b);
    if (pvalue > maxPvalue || Math.abs(after - before) < minMagnitude) continue;
    found.push({ index: split, pvalue, before, after });
    pending.push([lo, split], [split, hi]);
  }
  return found.sort((x, y) => x.index - y.index);
}

// The regularized incomplete beta function I_x(a, b), by its continued
// fraction (Numerical Recipes, betacf), which converges fast for
// x < (a + 1) / (a + b + 2) and through the symmetry I_x(a, b) =
// 1 - I_{1-x}(b, a) otherwise.
const BETA_ITERATIONS = 300;
const BETA_EPSILON = 3e-14;
const BETA_TINY = 1e-300;

function incompleteBeta(x, a, b) {
  if (x <= 0) return 0;
  if (x >= 1) return 1;
  const front = Math.exp(logGamma(a + b) - logGamma(a) - logGamma(b) + a * Math.log(x) + b * Math.log(1 - x));
  if (x < (a + 1) / (a + b + 2)) return (front * betaFraction(x, a, b)) / a;
  return 1 - (front * betaFraction(1 - x, b, a)) / b;
}

function betaFraction(x, a, b) {
  let c = 1;
  let d = 1 - ((a + b) * x) / (a + 1);
  if (Math.abs(d) < BETA_TINY) d = BETA_TINY;
  d = 1 / d;
  let h = d;
  for (let m = 1; m <= BETA_ITERATIONS; m++) {
    const m2 = 2 * m;
    let aa = (m * (b - m) * x) / ((a + m2 - 1) * (a + m2));
    d = 1 + aa * d;
    if (Math.abs(d) < BETA_TINY) d = BETA_TINY;
    c = 1 + aa / c;
    if (Math.abs(c) < BETA_TINY) c = BETA_TINY;
    d = 1 / d;
    h *= d * c;
    aa = (-(a + m) * (a + b + m) * x) / ((a + m2) * (a + m2 + 1));
    d = 1 + aa * d;
    if (Math.abs(d) < BETA_TINY) d = BETA_TINY;
    c = 1 + aa / c;
    if (Math.abs(c) < BETA_TINY) c = BETA_TINY;
    d = 1 / d;
    const del = d * c;
    h *= del;
    if (Math.abs(del - 1) < BETA_EPSILON) break;
  }
  return h;
}

// logGamma is ln Γ(z) for z > 0, by the Lanczos approximation (g = 7, nine
// coefficients), accurate to about 15 digits.
const LANCZOS = [
  0.99999999999980993, 676.5203681218851, -1259.1392167224028, 771.32342877765313, -176.61502916214059, 12.507343278686905,
  -0.13857109526572012, 9.9843695780195716e-6, 1.5056327351493116e-7,
];
const LANCZOS_G = 7;

function logGamma(z) {
  if (z < 0.5) return Math.log(Math.PI / Math.sin(Math.PI * z)) - logGamma(1 - z);
  const zz = z - 1;
  let x = LANCZOS[0];
  for (let i = 1; i < LANCZOS.length; i++) x += LANCZOS[i] / (zz + i);
  const t = zz + LANCZOS_G + 0.5;
  return 0.5 * Math.log(2 * Math.PI) + (zz + 0.5) * Math.log(t) - t + Math.log(x);
}
