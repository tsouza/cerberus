//! Prometheus's `BucketQuantile` over a classic histogram's ladder.

use alloc::vec::Vec;
use core::cmp::Ordering;

use crate::GO_NAN;

/// promql/quantile.go's `smallDeltaTolerance`.
const SMALL_DELTA_TOLERANCE: f64 = 1e-12;
/// util/almost's `minNormal`: the smallest positive normal float64.
const MIN_NORMAL: f64 = f64::MIN_POSITIVE;

/// Go's `a == b`.
#[expect(clippy::float_cmp, reason = "the reference compares these floats exactly")]
fn equal(a: f64, b: f64) -> bool {
    a == b
}

/// util/almost's `Equal`, for values that are not one infinity and are never
/// the staleness marker: a ladder holds counts, and a stale series has none.
fn almost_equal(a: f64, b: f64, epsilon: f64) -> bool {
    if a.is_nan() && b.is_nan() {
        return true;
    }
    let abs_sum = a.abs() + b.abs();
    let diff = (a - b).abs();
    // The reference takes this branch for a zero too, where both answer alike:
    // the difference is the sum, so its ratio is 1.
    if abs_sum < MIN_NORMAL {
        return diff < epsilon * MIN_NORMAL;
    }
    diff / abs_sum.min(f64::MAX) < epsilon
}

/// One rung of the ladder below the +Inf rung.
#[derive(Clone, Copy, Debug)]
struct Rung {
    upper_bound: f64,
    count: f64,
}

/// A histogram's cumulative ladder, coalesced and made monotonic, ready to
/// answer any number of quantiles.
#[derive(Debug, Default)]
pub struct Ladder {
    finite: Vec<Rung>,
    observations: Option<f64>,
}

impl Ladder {
    /// Replaces the ladder with the one whose finite rungs are `bounds`,
    /// ascending, and whose cumulative counts are `counts`: one for each
    /// bound, then the +Inf rung's. A ladder whose counts are not one longer
    /// than its bounds has no +Inf rung, and answers what the reference
    /// answers such a histogram.
    pub fn load(&mut self, counts: &[f64], bounds: &[f64]) {
        self.finite.clear();
        self.observations = None;
        let Some((&overflow, finite)) = counts.split_last() else {
            return;
        };
        if finite.len() != bounds.len() {
            return;
        }
        for (&upper_bound, &count) in bounds.iter().zip(finite) {
            match self.finite.last_mut() {
                Some(last) if equal(last.upper_bound, upper_bound) => last.count += count,
                _ => self.finite.push(Rung { upper_bound, count }),
            }
        }
        self.observations = Some(ensure_monotonic(&mut self.finite, overflow));
    }

    /// `BucketQuantile(phi, ladder)`.
    #[must_use]
    pub fn quantile(&self, phi: f64) -> f64 {
        if phi.is_nan() {
            return GO_NAN;
        }
        if phi < 0.0 {
            return f64::NEG_INFINITY;
        }
        if phi > 1.0 {
            return f64::INFINITY;
        }
        // No +Inf rung, no finite rung, or no observations.
        let (Some(observations), Some(first), Some(highest)) =
            (self.observations, self.finite.first(), self.finite.last())
        else {
            return GO_NAN;
        };
        if equal(observations, 0.0) {
            return GO_NAN;
        }
        let rank = phi * observations;
        // Go's sort.Search and partition_point bisect alike only over a sorted
        // ladder, and a NaN count leaves it unsorted.
        let index = go_sort_search(&self.finite, |rung| rung.count >= rank);
        let Some(rung) = self.finite.get(index) else {
            return highest.upper_bound;
        };
        match index.checked_sub(1).and_then(|below| self.finite.get(below)) {
            Some(below) => {
                let count = rung.count - below.count;
                let rank = rank - below.count;
                below.upper_bound + (rung.upper_bound - below.upper_bound) * (rank / count)
            }
            None if first.upper_bound <= 0.0 => first.upper_bound,
            None => 0.0 + rung.upper_bound * (rank / rung.count),
        }
    }
}

/// `ensureMonotonicAndIgnoreSmallDeltas` over the finite rungs and then the
/// +Inf rung's count `overflow`, which it returns repaired.
fn ensure_monotonic(finite: &mut [Rung], mut overflow: f64) -> f64 {
    let counts = finite
        .iter_mut()
        .map(|rung| &mut rung.count)
        .chain(core::iter::once(&mut overflow));
    // The first count is the reference's first `previous`: nothing is below
    // or almost equal to -Inf.
    let mut previous = f64::NEG_INFINITY;
    for count in counts {
        match (*count).partial_cmp(&previous) {
            Some(Ordering::Less) => *count = previous,
            _ if almost_equal(previous, *count, SMALL_DELTA_TOLERANCE) => *count = previous,
            _ => previous = *count,
        }
    }
    overflow
}

/// Go's `sort.Search`: the index of the first rung `found` holds for, or the
/// ladder's length.
fn go_sort_search(finite: &[Rung], found: impl Fn(&Rung) -> bool) -> usize {
    let (mut low, mut high) = (0, finite.len());
    while low < high {
        let middle = low.midpoint(high);
        if finite.get(middle).is_some_and(&found) {
            high = middle;
        } else {
            low = middle.saturating_add(1);
        }
    }
    low
}

#[cfg(test)]
mod tests {
    use super::*;

    /// `count` units in the last place of a subnormal.
    fn subnormal(count: u64) -> f64 {
        f64::from_bits(count)
    }

    #[test]
    fn almost_equal_is_the_references() {
        for (a, b, want) in [
            (f64::NAN, f64::NAN, true),
            (1.0, f64::NAN, false),
            (1.0, 3.0, false),
            (4.0, 4.0 * (1.0 + 1.9e-12), true),
            (4.0, 4.0 * (1.0 + 2.1e-12), false),
            // Exactly the tolerance.
            (499_999_999_999.5, 500_000_000_000.5, false),
            (f64::MAX, f64::INFINITY, false),
            // Below the smallest normal, the tolerance is 4504 units.
            (0.0, subnormal(4503), true),
            (0.0, subnormal(4504), false),
            (1e-310, 1e-310 + subnormal(100), true),
            (1e-310, 2e-310, false),
        ] {
            assert_eq!(almost_equal(a, b, SMALL_DELTA_TOLERANCE), want, "{a:e}, {b:e}");
            assert_eq!(almost_equal(b, a, SMALL_DELTA_TOLERANCE), want, "{b:e}, {a:e}");
        }
    }
}
