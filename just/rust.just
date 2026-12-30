# === Rust: the xcerb WebAssembly module (rust/) ===
#
# The stable toolchain comes from rust/rust-toolchain.toml. `.github/workflows/rust.yml`
# runs these recipes: the first group on every pull request, the second on a
# schedule. docs/toolchain.md § "Rust" describes them.

# Format the Rust sources.
rust-fmt:
    cd rust && cargo fmt --all

# The fuzz targets do not build for wasm32, so only the host's clippy reads them.

# Check formatting, the crate rules and clippy, for the host and for wasm32.
rust-lint:
    cd rust && cargo fmt --all --check
    node .github/scripts/rust-discipline.mjs
    cd rust && cargo clippy --workspace --all-targets --locked -- -D warnings
    cd rust && cargo clippy --target wasm32-unknown-unknown --all-targets --locked -- -D warnings

# Run the Rust tests; every line of every crate must be covered.
rust-test:
    node .github/scripts/rust-coverage.mjs
    cd rust && cargo test --doc --locked

# Check the workspace's dependencies: licences, sources, duplicates, advisories.
rust-deny:
    cd rust && cargo deny --locked check
    cd rust && cargo audit --deny warnings

# Rebuild internal/xcerb/xcerb.wasm and its SHA-256 manifest from rust/.
rust-build:
    MODE=write node .github/scripts/rust-module.mjs

# Fail unless the committed module is what rust/ builds.
rust-build-check:
    MODE=check node .github/scripts/rust-module.mjs

# Compare the committed module's answers with Prometheus's, bit for bit.
rust-reference:
    cd test/xcerb && go vet ./... && go test -count=1 -timeout 10m ./... -rapid.checks=20000

# Run the Rust tests under Miri.
rust-miri:
    cd rust && cargo +{{RUST_NIGHTLY}} miri nextest run --locked

# `cargo fuzz` takes no --locked; the fetch fails on a lockfile it would change.

# Fuzz the decoder and the kernels, SECONDS each, from the committed seeds.
rust-fuzz SECONDS="60":
    cd rust && cargo fetch --locked
    cd rust && cargo +{{RUST_NIGHTLY}} fuzz run reader -- -max_total_time={{SECONDS}}
    cd rust && cargo +{{RUST_NIGHTLY}} fuzz run histogram_quantile -- -max_total_time={{SECONDS}}

# Exit code 3 says that some mutants only hung, which is how a mutant that
# breaks a loop's exit is caught; an uncaught mutant exits 2.

# Mutate the Rust crates; every mutant must be caught.
rust-mutants:
    cd rust && { cargo mutants --test-tool nextest || [ $? -eq 3 ]; }
