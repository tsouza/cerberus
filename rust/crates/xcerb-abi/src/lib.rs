//! ClickHouse's WebAssembly UDF ABI `BUFFERED_V1` with
//! `serialization_format = 'RowBinary'`.
//!
//! ClickHouse writes a block's rows into a buffer the module allocated,
//! calls the UDF with that buffer and the row count, and reads the answers
//! from the buffer the UDF returns. A UDF is a [`Kernel`]: it answers one row
//! at a time, and [`export_kernel!`] exports it. A malformed input answers a
//! null buffer, which fails the query, and never panics. Memory the module
//! cannot allocate, a requested buffer of 2 GiB or more among it, traps, which
//! fails the query too.
//!
//! Every use of `unsafe` in the workspace is in this crate.

mod buffer;
mod row_binary;

pub use buffer::Buffer;
pub use row_binary::{Reader, Writer};

/// A UDF over one row's arguments. One value answers every row of a block, so
/// it can keep its working memory from one row to the next.
pub trait Kernel: Default {
    /// Decodes one row's arguments from `input` and appends its answer to
    /// `out`; `None` when the arguments are malformed.
    fn row(&mut self, input: &mut Reader<'_>, out: &mut Writer) -> Option<()>;
}

/// Answers the `rows` rows `input` holds; `None` when a row is malformed or
/// bytes are left over after the last one.
#[must_use]
pub fn answer<K: Kernel>(input: &[u8], rows: u32) -> Option<Vec<u8>> {
    let mut kernel = K::default();
    let mut reader = Reader::new(input);
    let mut out = Writer::default();
    for _ in 0..rows {
        kernel.row(&mut reader, &mut out)?;
    }
    reader.is_empty().then(|| out.into_bytes())
}

/// Runs a UDF call: [`answer`] over the buffer ClickHouse passed, into a
/// buffer ClickHouse destroys. [`export_kernel!`] is its caller.
///
/// # Safety
/// `input` is null or a live buffer ClickHouse created through
/// `clickhouse_create_buffer`.
#[expect(unsafe_code, reason = "reads the buffer ClickHouse passes by address")]
#[must_use]
pub unsafe fn call<K: Kernel>(input: *const Buffer, rows: u32) -> *mut Buffer {
    // SAFETY: the caller passes null or a live buffer.
    let bytes = unsafe { buffer::bytes(input) };
    answer::<K>(bytes, rows).map_or(std::ptr::null_mut(), |out| buffer::from_bytes(&out))
}

/// Exports a [`Kernel`] as the UDF entry point named `$symbol`.
#[macro_export]
macro_rules! export_kernel {
    ($(#[$doc:meta])* $visibility:vis $symbol:ident, $kernel:ty) => {
        $(#[$doc])*
        ///
        /// # Safety
        /// `input` is null or a live buffer ClickHouse created through
        /// `clickhouse_create_buffer`.
        #[unsafe(no_mangle)]
        $visibility unsafe extern "C" fn $symbol(input: *const $crate::Buffer, rows: u32) -> *mut $crate::Buffer {
            // SAFETY: the caller passes null or a live buffer.
            unsafe { $crate::call::<$kernel>(input, rows) }
        }
    };
}

#[cfg(test)]
#[expect(unsafe_code, reason = "calls the exported entry points as ClickHouse does")]
mod tests {
    use super::*;

    /// Doubles every element of its one argument.
    #[derive(Default)]
    struct Double(Vec<f64>);

    impl Kernel for Double {
        fn row(&mut self, input: &mut Reader<'_>, out: &mut Writer) -> Option<()> {
            input.float64_array(&mut self.0)?;
            out.float64_array(self.0.iter().map(|&v| v * 2.0));
            Some(())
        }
    }

    export_kernel!(double, Double);

    fn encoded(values: &[f64]) -> Vec<u8> {
        let mut out = Writer::default();
        out.float64_array(values.iter().copied());
        out.into_bytes()
    }

    #[test]
    fn an_exported_kernel_answers_into_a_buffer() {
        let input = buffer::from_bytes(&encoded(&[1.0, 2.5]));
        // SAFETY: both buffers are live until they are destroyed below, once.
        unsafe {
            let output = double(input, 1);
            assert_eq!(buffer::bytes(output), encoded(&[2.0, 5.0]));
            buffer::clickhouse_destroy_buffer(output);
            buffer::clickhouse_destroy_buffer(input);
        }
    }

    #[test]
    fn a_malformed_block_answers_a_null_buffer() {
        let input = buffer::from_bytes(&encoded(&[1.0]));
        // SAFETY: the buffer is live until it is destroyed below, once.
        unsafe {
            assert!(double(input, 2).is_null());
            assert!(double(input, 0).is_null());
            assert!(double(std::ptr::null(), 1).is_null());
            buffer::clickhouse_destroy_buffer(input);
        }
    }
}
