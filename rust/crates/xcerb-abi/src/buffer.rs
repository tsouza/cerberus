//! The buffers ClickHouse and the module pass each other by address.
#![expect(unsafe_code, reason = "the ABI passes buffers by address across the module boundary")]

/// A buffer, as `BUFFERED_V1` lays it out: the data's address and length. On
/// wasm32 both are 4-byte little-endian integers.
#[repr(C)]
#[derive(Debug)]
pub struct Buffer {
    data: *mut u8,
    len: usize,
}

#[cfg(target_arch = "wasm32")]
const _: () = assert!(size_of::<Buffer>() == 8, "BUFFERED_V1's buffer is two 4-byte fields");

/// Hands `data` over as a buffer that [`destroy`] frees.
fn into_raw(data: Box<[u8]>) -> *mut Buffer {
    let len = data.len();
    let data = Box::into_raw(data).cast::<u8>();
    Box::into_raw(Box::new(Buffer { data, len }))
}

/// A buffer holding a copy of `bytes`.
pub(crate) fn from_bytes(bytes: &[u8]) -> *mut Buffer {
    into_raw(bytes.into())
}

/// The bytes of `buffer`; empty when it is null.
///
/// # Safety
/// `buffer` is null or a live buffer from [`into_raw`] that outlives the
/// returned slice.
pub(crate) unsafe fn bytes<'a>(buffer: *const Buffer) -> &'a [u8] {
    // SAFETY: the caller guarantees null or a live buffer.
    unsafe { buffer.as_ref() }.map_or(&[], |b| {
        // SAFETY: into_raw set data and len from one boxed slice.
        unsafe { std::slice::from_raw_parts(b.data, b.len) }
    })
}

/// Frees `buffer`.
///
/// # Safety
/// `buffer` is null or came from [`into_raw`] and was not destroyed.
unsafe fn destroy(buffer: *mut Buffer) {
    if buffer.is_null() {
        return;
    }
    // SAFETY: into_raw leaked the box, and it is reclaimed once.
    let b = unsafe { Box::from_raw(buffer) };
    // SAFETY: into_raw leaked the boxed slice these two fields describe.
    drop(unsafe { Box::from_raw(std::ptr::slice_from_raw_parts_mut(b.data, b.len)) });
}

/// ClickHouse's request for a zeroed buffer of `size` bytes to write a
/// block's rows into; null when `size` does not fit the address space.
#[unsafe(no_mangle)]
pub(crate) extern "C" fn clickhouse_create_buffer(size: u32) -> *mut Buffer {
    usize::try_from(size).map_or(std::ptr::null_mut(), |size| into_raw(vec![0; size].into()))
}

/// ClickHouse's release of a buffer it is done with.
///
/// # Safety
/// `buffer` is null or a buffer this module returned, destroyed once.
#[unsafe(no_mangle)]
pub(crate) unsafe extern "C" fn clickhouse_destroy_buffer(buffer: *mut Buffer) {
    // SAFETY: the caller guarantees a buffer of this module, destroyed once.
    unsafe { destroy(buffer) }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_created_buffer_is_zeroed_and_freed() {
        let buffer = clickhouse_create_buffer(3);
        // SAFETY: the buffer is live until it is destroyed below, once.
        unsafe {
            assert_eq!(bytes(buffer), [0, 0, 0]);
            clickhouse_destroy_buffer(buffer);
        }
    }

    #[test]
    fn an_empty_buffer_is_not_null() {
        let buffer = clickhouse_create_buffer(0);
        assert!(!buffer.is_null());
        // SAFETY: the buffer is live until it is destroyed below, once.
        unsafe {
            assert!(bytes(buffer).is_empty());
            clickhouse_destroy_buffer(buffer);
        }
    }

    #[test]
    fn a_null_buffer_is_empty_and_destroying_it_does_nothing() {
        // SAFETY: null is allowed.
        unsafe {
            assert!(bytes(std::ptr::null()).is_empty());
            clickhouse_destroy_buffer(std::ptr::null_mut());
        }
    }
}
