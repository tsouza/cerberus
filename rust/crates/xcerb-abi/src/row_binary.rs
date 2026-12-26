//! `RowBinary` decoding and encoding of the types the kernels take and answer.

/// The payload bits in each byte of a varint.
const VARINT_PAYLOAD_BITS: u32 = 7;
/// The payload mask of a varint byte.
const VARINT_PAYLOAD: u8 = 0x7f;
/// The bit set on every varint byte but the last.
const VARINT_MORE: u8 = 0x80;
/// The bytes of a `Float64`.
const FLOAT64_BYTES: usize = size_of::<f64>();

/// Reads values off the front of a byte slice. Every read answers `None`, and
/// the caller stops, when the bytes left do not hold the value.
#[derive(Debug)]
pub struct Reader<'a> {
    rest: &'a [u8],
}

impl<'a> Reader<'a> {
    /// A reader over `bytes`.
    #[must_use]
    pub fn new(bytes: &'a [u8]) -> Self {
        Self { rest: bytes }
    }

    /// Whether every byte was read.
    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.rest.is_empty()
    }

    /// An unsigned LEB128 length.
    fn varint(&mut self) -> Option<usize> {
        let mut value = 0u64;
        for shift in (0..u64::BITS).step_by(VARINT_PAYLOAD_BITS as usize) {
            let (&byte, rest) = self.rest.split_first()?;
            self.rest = rest;
            let payload = u64::from(byte & VARINT_PAYLOAD);
            let placed = payload << shift;
            if placed >> shift != payload {
                return None;
            }
            value |= placed;
            if byte & VARINT_MORE == 0 {
                return usize::try_from(value).ok();
            }
        }
        None
    }

    /// An `Array(Float64)`, replacing what `out` holds.
    pub fn float64_array(&mut self, out: &mut Vec<f64>) -> Option<()> {
        let bytes = self.varint()?.checked_mul(FLOAT64_BYTES)?;
        let (elements, rest) = self.rest.split_at_checked(bytes)?;
        self.rest = rest;
        out.clear();
        let (elements, _) = elements.as_chunks::<FLOAT64_BYTES>();
        out.extend(elements.iter().map(|&element| f64::from_le_bytes(element)));
        Some(())
    }
}

/// Appends values to the bytes of an answer.
#[derive(Debug, Default)]
pub struct Writer {
    bytes: Vec<u8>,
}

impl Writer {
    /// The bytes written.
    #[must_use]
    pub fn into_bytes(self) -> Vec<u8> {
        self.bytes
    }

    fn varint(&mut self, value: usize) {
        let mut left = value;
        loop {
            let [low, ..] = left.to_le_bytes();
            left >>= VARINT_PAYLOAD_BITS;
            if left == 0 {
                self.bytes.push(low & VARINT_PAYLOAD);
                return;
            }
            self.bytes.push(low | VARINT_MORE);
        }
    }

    /// An `Array(Float64)`.
    pub fn float64_array(&mut self, elements: impl ExactSizeIterator<Item = f64>) {
        self.varint(elements.len());
        for element in elements {
            self.bytes.extend_from_slice(&element.to_le_bytes());
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn encoded(elements: &[f64]) -> Vec<u8> {
        let mut out = Writer::default();
        out.float64_array(elements.iter().copied());
        out.into_bytes()
    }

    #[test]
    fn an_array_reads_back_bit_for_bit() {
        let long = vec![0.5; 300];
        let specials = [f64::from_bits(0x7ff8_0000_0000_0001), -0.0, f64::NEG_INFINITY, 1.5];
        for elements in [&[][..], &specials[..], &long[..]] {
            let bytes = encoded(elements);
            let mut reader = Reader::new(&bytes);
            let mut out = vec![9.0];
            assert_eq!(reader.float64_array(&mut out), Some(()));
            assert!(reader.is_empty());
            let bits = |values: &[f64]| values.iter().map(|v| v.to_bits()).collect::<Vec<_>>();
            assert_eq!(bits(&out), bits(elements));
        }
    }

    #[test]
    fn a_length_is_unsigned_leb128() {
        assert_eq!(encoded(&[]), [0]);
        assert_eq!(encoded(&vec![0.0; 300]).first_chunk(), Some(&[0xac, 0x02]));
    }

    #[test]
    fn a_truncated_array_is_malformed() {
        let bytes = encoded(&[1.0, 2.0]);
        for len in 0..bytes.len() {
            let truncated = bytes.get(..len).unwrap_or_default();
            assert_eq!(
                Reader::new(truncated).float64_array(&mut Vec::new()),
                None,
                "{len} bytes"
            );
        }
    }

    #[test]
    fn a_length_past_64_bits_is_malformed() {
        let largest = [[0xff; 9].as_slice(), &[0x01]].concat();
        assert_eq!(Reader::new(&largest).varint(), Some(usize::MAX));
        let too_wide = [[0xff; 9].as_slice(), &[0x02]].concat();
        assert_eq!(Reader::new(&too_wide).varint(), None);
        let too_long = [[0x80; 10].as_slice(), &[0x00]].concat();
        assert_eq!(Reader::new(&too_long).varint(), None);
    }

    #[test]
    fn a_length_whose_byte_count_overflows_is_malformed() {
        let largest = [[0xff; 9].as_slice(), &[0x01]].concat();
        assert_eq!(Reader::new(&largest).float64_array(&mut Vec::new()), None);
    }
}
