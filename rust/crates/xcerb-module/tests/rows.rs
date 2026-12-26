//! The kernels over encoded blocks of rows.
#![forbid(unsafe_code)]

use xcerb_abi::{Writer, answer};
use xcerb_module::HistogramQuantile;

fn rows(rows: &[[&[f64]; 3]]) -> Vec<u8> {
    let mut out = Writer::default();
    for argument in rows.iter().flatten() {
        out.float64_array(argument.iter().copied());
    }
    out.into_bytes()
}

#[test]
fn every_row_answers_one_quantile_for_each_phi() {
    let input = rows(&[
        [&[0.05, 0.5], &[1.0, 2.0, 4.0, 10.0], &[1.0, 2.0, 5.0]],
        [&[], &[], &[]],
        [&[0.5], &[2.0, 2.0], &[8.0]],
    ]);
    let mut want = Writer::default();
    want.float64_array([0.5, 5.0].into_iter());
    want.float64_array(std::iter::empty());
    want.float64_array([4.0].into_iter());
    assert_eq!(answer::<HistogramQuantile>(&input, 3), Some(want.into_bytes()));
}

#[test]
fn a_block_without_rows_answers_nothing() {
    assert_eq!(answer::<HistogramQuantile>(&[], 0), Some(Vec::new()));
}

#[test]
fn a_row_count_the_bytes_do_not_hold_is_malformed() {
    let input = rows(&[[&[0.5], &[2.0, 2.0], &[8.0]]]);
    assert_eq!(answer::<HistogramQuantile>(&input, 2), None);
    assert_eq!(answer::<HistogramQuantile>(&input, 0), None);
}
