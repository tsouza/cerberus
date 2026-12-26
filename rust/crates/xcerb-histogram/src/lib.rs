//! Prometheus's `histogram_quantile` (promql/quantile.go of the
//! `tsouza/prometheus` fork cerberus pins, Apache-2.0), ported operation for
//! operation, so every answer has the reference's bits. Pure logic: no ABI
//! code, `no_std` with `alloc`.
#![no_std]
#![forbid(unsafe_code)]

extern crate alloc;

pub mod classic;

/// The NaN Go's `math.NaN()` returns.
pub const GO_NAN: f64 = f64::from_bits(0x7ff8_0000_0000_0001);
