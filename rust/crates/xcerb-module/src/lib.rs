//! The xcerb WebAssembly module: cerberus's kernels as ClickHouse UDFs, ABI
//! `BUFFERED_V1` with `serialization_format = 'RowBinary'`. Each export is one
//! UDF; `internal/xcerb` declares its ClickHouse name and signature.
#![forbid(unsafe_code)]

use xcerb_abi::{Kernel, Reader, Writer, export_kernel};
use xcerb_histogram::classic::Ladder;

export_kernel!(
    /// `xCerbHistogramQuantile(phis Array(Float64), counts Array(Float64),
    /// bounds Array(Float64)) -> Array(Float64)`: one quantile for each phi
    /// over the classic histogram whose ascending finite bounds are `bounds`
    /// and whose cumulative counts, the +Inf rung's last, are `counts`.
    pub xcerb_histogram_quantile,
    HistogramQuantile
);

/// `xCerbHistogramQuantile`'s working memory.
#[derive(Debug, Default)]
pub struct HistogramQuantile {
    phis: Vec<f64>,
    counts: Vec<f64>,
    bounds: Vec<f64>,
    ladder: Ladder,
}

impl Kernel for HistogramQuantile {
    fn row(&mut self, input: &mut Reader<'_>, out: &mut Writer) -> Option<()> {
        input.float64_array(&mut self.phis)?;
        input.float64_array(&mut self.counts)?;
        input.float64_array(&mut self.bounds)?;
        self.ladder.load(&self.counts, &self.bounds);
        out.float64_array(self.phis.iter().map(|&phi| self.ladder.quantile(phi)));
        Some(())
    }
}
