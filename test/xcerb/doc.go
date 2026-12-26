// Package xcerb holds the differential harness of the xcerb WebAssembly module
// (rust/, internal/xcerb). Its tests call the committed module through
// ClickHouse's BUFFERED_V1 ABI and hold every answer to the bits the reference
// function returns.
package xcerb
