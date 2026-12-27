//! The RowBinary decoder over arbitrary bytes: it never panics, and what it
//! decodes, it decodes again from its own encoding.
#![forbid(unsafe_code)]
#![no_main]

use libfuzzer_sys::fuzz_target;
use xcerb_abi::{Reader, Writer};

fuzz_target!(|bytes: &[u8]| {
    let bits = |values: &[f64]| values.iter().map(|v| v.to_bits()).collect::<Vec<_>>();
    let mut reader = Reader::new(bytes);
    let (mut values, mut again) = (Vec::new(), Vec::new());
    while !reader.is_empty() && reader.float64_array(&mut values).is_some() {
        let mut writer = Writer::default();
        writer.float64_array(values.iter().copied());
        let encoded = writer.into_bytes();
        let mut second = Reader::new(&encoded);
        assert!(second.float64_array(&mut again).is_some() && second.is_empty());
        assert_eq!(bits(&values), bits(&again));
    }
});
