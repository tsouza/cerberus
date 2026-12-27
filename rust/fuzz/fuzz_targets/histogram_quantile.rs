//! The kernel's entry over arbitrary bytes and row counts: it answers or
//! refuses, and never panics.
#![forbid(unsafe_code)]
#![no_main]

use libfuzzer_sys::fuzz_target;
use xcerb_module::HistogramQuantile;

fuzz_target!(|input: (u8, &[u8])| {
    let (rows, bytes) = input;
    let answer = xcerb_abi::answer::<HistogramQuantile>(bytes, u32::from(rows));
    assert!(answer.is_none() || rows > 0 || bytes.is_empty());
});
