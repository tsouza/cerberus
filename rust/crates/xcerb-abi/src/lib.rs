//! ClickHouse's WebAssembly UDF ABI `BUFFERED_V1` with
//! `serialization_format = 'RowBinary'`.
//!
//! ClickHouse writes a block's rows into a buffer the module allocated,
//! calls the UDF with that buffer and the row count, and reads the answers
//! from the buffer the UDF returns. A UDF is a [`Kernel`]: it answers one row
//! at a time, and [`export_kernel!`] exports it. A malformed input answers a
//! null buffer, which fails the query; nothing here panics.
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
    ($(#[$doc:meta])* $symbol:ident, $kernel:ty) => {
        $(#[$doc])*
        ///
        /// # Safety
        /// `input` is null or a live buffer ClickHouse created through
        /// `clickhouse_create_buffer`.
        #[unsafe(no_mangle)]
        pub unsafe extern "C" fn $symbol(input: *const $crate::Buffer, rows: u32) -> *mut $crate::Buffer {
            // SAFETY: the caller passes null or a live buffer.
            unsafe { $crate::call::<$kernel>(input, rows) }
        }
    };
}
