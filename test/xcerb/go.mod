// The differential harness of the xcerb WebAssembly module: it runs
// internal/xcerb/xcerb.wasm under wasmtime, the engine ClickHouse runs it in,
// and compares every answer with the pinned Prometheus's own function.
//
// A nested go.mod keeps wasmtime-go, its prebuilt libraries and its CGO
// requirement out of the root module. The Prometheus version and its fork
// replace match the root go.mod's (test/regression's TestForkVersionSkew).
module github.com/tsouza/cerberus/test/xcerb

go 1.26.12

replace github.com/prometheus/prometheus => github.com/tsouza/prometheus v0.316.0-cerberus-parser.2

require (
	github.com/bytecodealliance/wasmtime-go/v48 v48.0.0
	github.com/prometheus/prometheus v0.316.0
	pgregory.net/rapid v1.3.0
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/dennwc/varint v1.0.0 // indirect
	github.com/edsrzf/mmap-go v1.2.1-0.20241212181136-fad1cd13edbd // indirect
	github.com/facette/natsort v0.0.0-20181210072756-2cd4dd1e2dcb // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/grafana/regexp v0.0.0-20250905093917-f7b3be9d1853 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.72.1 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0 // indirect
	go.opentelemetry.io/otel/trace v1.47.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.43.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)
