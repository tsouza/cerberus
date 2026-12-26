//! Answers of Prometheus's `BucketQuantile`, checked bit for bit. The sweep of
//! the built module against the reference itself is test/xcerb.
#![forbid(unsafe_code)]

use xcerb_histogram::GO_NAN;
use xcerb_histogram::classic::Ladder;

#[track_caller]
fn check(counts: &[f64], bounds: &[f64], phi: f64, want: f64) {
    let mut ladder = Ladder::default();
    ladder.load(counts, bounds);
    let got = ladder.quantile(phi);
    assert_eq!(got.to_bits(), want.to_bits(), "quantile({phi}) = {got}, want {want}");
}

#[test]
fn a_quantile_interpolates_inside_its_rung() {
    let (counts, bounds) = ([1.0, 2.0, 4.0, 10.0], [1.0, 2.0, 5.0]);
    check(&counts, &bounds, 0.0, 0.0);
    check(&counts, &bounds, 0.05, 0.5);
    check(&counts, &bounds, 0.3, 3.5);
    check(&counts, &bounds, 0.4, 5.0);
}

#[test]
fn the_overflow_rung_answers_the_highest_bound() {
    check(&[1.0, 2.0, 4.0, 10.0], &[1.0, 2.0, 5.0], 0.5, 5.0);
    check(&[1.0, 2.0, 4.0, 10.0], &[1.0, 2.0, 5.0], 1.0, 5.0);
}

#[test]
fn a_first_rung_at_or_below_zero_answers_its_bound() {
    check(&[3.0, 4.0], &[-2.0], 0.5, -2.0);
    check(&[3.0, 4.0], &[0.0], 0.5, 0.0);
}

#[test]
fn a_phi_outside_the_unit_interval_is_infinite() {
    for ladder in [&[1.0, 2.0][..], &[]] {
        check(ladder, &[1.0], -0.1, f64::NEG_INFINITY);
        check(ladder, &[1.0], 1.1, f64::INFINITY);
        check(ladder, &[1.0], f64::NAN, GO_NAN);
    }
}

#[test]
fn a_ladder_without_an_answer_is_nan() {
    // No rungs, only the +Inf rung, no observations.
    check(&[], &[], 0.5, GO_NAN);
    check(&[4.0], &[], 0.5, GO_NAN);
    check(&[0.0, 0.0], &[1.0], 0.5, GO_NAN);
    // No +Inf rung.
    check(&[1.0, 2.0], &[1.0, 2.0], 0.5, GO_NAN);
}

#[test]
fn equal_bounds_coalesce() {
    check(&[1.0, 1.0, 4.0, 4.0], &[1.0, 1.0, 2.0], 0.25, 0.5);
}

#[test]
fn a_decrease_is_flattened() {
    check(&[4.0, 2.0, 8.0, 8.0], &[1.0, 2.0, 3.0], 0.75, 2.5);
}

#[test]
fn a_small_delta_is_ignored_in_either_direction() {
    let near = 4.0 * (1.0 + 1e-13);
    check(&[4.0, near, 8.0], &[1.0, 2.0], 0.5, 1.0);
    check(&[near, 4.0, 8.0], &[1.0, 2.0], 0.5, 4.0 / near);
}

#[test]
fn a_small_delta_from_zero_is_absolute() {
    check(&[0.0, 1e-320, 1e-320], &[1.0, 2.0], 0.5, GO_NAN);
    check(&[0.0, 1e-319, 1e-319], &[1.0, 2.0], 0.5, 1.5);
}

#[test]
fn a_nan_count_is_searched_as_go_searches_it() {
    // sort.Search probes the middle rung first and moves right of a NaN.
    check(&[5.0, f64::NAN, f64::NAN, 5.0], &[1.0, 2.0, 3.0], 0.5, 3.0);
}

#[test]
fn a_ladder_is_reusable() {
    let mut ladder = Ladder::default();
    ladder.load(&[1.0, 2.0, 4.0, 10.0], &[1.0, 2.0, 5.0]);
    ladder.load(&[2.0, 2.0], &[8.0]);
    assert_eq!(ladder.quantile(0.5).to_bits(), 4.0f64.to_bits());
}
