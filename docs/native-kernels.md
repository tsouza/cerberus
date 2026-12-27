# Native kernels

cerberus ships a WebAssembly module of native ClickHouse functions, the
**xcerb** module. An operator can register its functions on a ClickHouse
server as [WebAssembly UDFs](https://clickhouse.com/docs/sql-reference/functions/wasm_udf),
and cerberus detects them there, checks them, and calls them in place of the
SQL it generates. Both give the same answers, bit for bit.

| Function                 | Feature                      | Answers                                                        |
| ------------------------ | ---------------------------- | -------------------------------------------------------------- |
| `xCerbHistogramQuantile` | `xcerb_histogram_quantile`   | Prometheus's `BucketQuantile` over one classic histogram       |

## What the kernels answer

`xCerbHistogramQuantile` answers `histogram_quantile` and
`histogram_quantiles` over classic histograms, bare or aggregated, instant or
range, when the level is a constant. A computed level (`scalar(...)`),
`histogram_fraction`, and native histograms run the generated SQL.

With the feature in force, `quantile_prom_histogram` has no effect: its
aggregate differs from Prometheus in the last bits of some answers, so neither
the kernel's queries nor the ones that fall back use it.

A statement that calls the kernel is bounded:

- ClickHouse hands it at most 1,024 histograms per call
  (`webassembly_udf_max_input_block_size`), with 1,000,000 units of fuel per
  call (`webassembly_udf_max_fuel`). cerberus sets both on the self-check and on
  every such statement. For a user whose settings profile does not allow these
  values, the self-check fails and the generated SQL answers.
- It takes histograms of up to 2,000 buckets that hold one count more than
  bounds, or no count. The statement stops at any other row.

The memory of the WebAssembly sandbox is the server's, not the query's:
`max_memory_usage` does not count it. The longest histograms take up to 48 MiB
of it for each instance of the function, and ClickHouse runs up to
`webassembly_udf_max_instances` of them in parallel, 32 by default: about
1.5 GiB. Set it in the settings profile of the user cerberus queries as. A value
of 8 bounds the sandboxes at 384 MiB.

### When the kernel does not answer

cerberus then runs the query again as the generated SQL, once, and answers with
that. The client sees no error, and the log has a `WARN`, "a native kernel did
not answer; the query runs the generated SQL", with the cause:

| ClickHouse error                         | Cause                                                                    |
| ---------------------------------------- | ------------------------------------------------------------------------ |
| `UNKNOWN_FUNCTION` (46)                  | the server has no function of this version                               |
| 42, 43                                   | the function takes other arguments                                       |
| `RESOURCE_NOT_FOUND` (674)               | the server restarted with WebAssembly UDFs turned off                    |
| `SETTING_CONSTRAINT_VIOLATION` (452)     | the user's settings profile now refuses one of the two bounds            |
| `WASM_ERROR` (770)                       | the kernel trapped, or ran out of fuel or of WebAssembly memory          |
| `FUNCTION_THROW_IF_VALUE_IS_NON_ZERO`    | a histogram is outside what the kernel takes                             |

`UNKNOWN_FUNCTION` also starts a [re-probe](clickhouse-optimizations.md#re-probe)
at once, after which queries stop calling the function. The other causes keep
costing each query its first attempt until the periodic re-probe finds the
kernel unavailable; a metric whose histograms the kernel does not take keeps
costing its queries that attempt for as long as the feature is on. Any other
error, the query memory limit included, is the query's own.

ClickHouse does not store the result of a statement that calls a UDF in its
query cache, so `result_cache` has no effect on these queries.

## Requirements

- ClickHouse 26.6.4 or later on the 26.6 line, 26.7.4 or later on the 26.7
  line, or any later line. Earlier builds abort the server when a WebAssembly
  UDF answers an empty block
  ([ClickHouse#112182](https://github.com/ClickHouse/ClickHouse/pull/112182)).
- The experimental server setting `allow_experimental_webassembly_udf`, in the
  server configuration of every replica:

  ```xml
  <clickhouse>
      <allow_experimental_webassembly_udf>true</allow_experimental_webassembly_udf>
      <webassembly_udf_engine>wasmtime</webassembly_udf_engine>
  </clickhouse>
  ```

- The module installed and the function registered on every replica
  cerberus can reach. ClickHouse replicates neither.

A server that meets none of this needs no change: with the features off, which
is the default, cerberus sends it nothing about kernels.

## Installing the module

Install with a ClickHouse user of its own, never with the user cerberus
queries as. The query user needs no grant to call a function or to check one.

```sql
CREATE USER xcerb_installer IDENTIFIED BY '...';
GRANT INSERT, ALTER DELETE ON system.webassembly_modules TO xcerb_installer;
GRANT CREATE FUNCTION, DROP FUNCTION ON *.* TO xcerb_installer;
```

Take `internal/xcerb/xcerb.wasm` and `internal/xcerb/xcerb.wasm.sha256` from
the source tree of the cerberus release that is running, then run this against
each replica:

```bash
sha256sum --check xcerb.wasm.sha256
digest=$(cut -c1-64 xcerb.wasm.sha256)
hash=${digest:0:12}

clickhouse-client --host "$replica" --user xcerb_installer --password "$password" \
  --query "INSERT INTO system.webassembly_modules (name, code)
           SELECT 'xcerb_$hash', code FROM input('code String') FORMAT RawBlob" < xcerb.wasm

clickhouse-client --host "$replica" --user xcerb_installer --password "$password" \
  --query "CREATE FUNCTION xCerbHistogramQuantile_$hash LANGUAGE WASM
           FROM 'xcerb_$hash' :: 'xcerb_histogram_quantile'
           ARGUMENTS (phis Array(Float64), counts Array(Float64), bounds Array(Float64))
           RETURNS Array(Float64)
           ABI BUFFERED_V1 DETERMINISTIC SHA256_HASH '$digest'
           SETTINGS serialization_format = 'RowBinary'"
```

Then list the feature explicitly:

```yaml
CERBERUS_CH_OPTIMIZATIONS: auto,xcerb_histogram_quantile
```

ClickHouse stores the module and the function on disk and loads both when it
starts.

### Upgrading and removing

A function's name ends in the first 12 hex digits of its module's SHA-256, and
each cerberus build looks only for the module it embeds. Install the new
module before upgrading cerberus; the old and the new functions stand side by
side, and pods of both versions find their own. When no pod runs the old
version, remove its function, then its module:

```sql
DROP FUNCTION xCerbHistogramQuantile_<old hash>;
DELETE FROM system.webassembly_modules WHERE name = 'xcerb_<old hash>';
```

ClickHouse refuses to delete a module a function still uses.

Before downgrading a server to a build older than the ones above, drop the
functions on it: a query that reaches the old build before cerberus re-probes
can abort it.

## Detection and self-check

When the selection lists a kernel's feature, the fleet probe checks the kernel
on every server it reads through a configured address, at boot and on every
re-probe ([Capability canaries across servers](clickhouse-optimizations.md#capability-canaries-across-servers)).
Each check is two statements, run as the query user:

1. **Registration.** `system.functions` must list the versioned name, created
   with the module's SHA-256, the exported entry point, the argument and return
   types, and the ABI this build of cerberus expects. ClickHouse verified the
   digest against the module when it created the function, and does so again
   when it starts.
2. **Known answers.** The function runs over fixed histograms, and every result
   must have exactly the bits Prometheus gives, including NaN and signed zero.

The kernel's verdict is **available** only when both hold on every server of
the fleet and the build of each one is a supported one. Otherwise the feature
resolves out with a `WARN`, in `enforcing` as in `permissive`, and cerberus
starts normally. The reason is logged once per server:

```text
level=WARN msg="native kernel not usable; the generated SQL answers instead"
  feature=xcerb_histogram_quantile function=xCerbHistogramQuantile_<hash>
  reason="the server has no function xCerbHistogramQuantile_<hash>"
  server=<server UUID> server_version=26.8.36.3
```

`server_native_kernel_capabilities` in the boot log reports the verdicts in
force. Kernels are detected one by one: a server that registers one function
and not another gets a verdict for each.

## Security

The module is code that runs inside the ClickHouse server process:

- It imports nothing, so it can reach no file, socket, clock or table: it sees
  the arguments of its own call. ClickHouse bounds each call's instructions and
  memory (`webassembly_udf_max_fuel`, `webassembly_udf_max_memory`).
- ClickHouse runs WebAssembly with Wasmtime's Spectre mitigations off
  ([ClickHouse#141741](https://github.com/ClickHouse/ClickHouse/issues/141741)).
  The sandbox is therefore no boundary against a hostile module. Enabling the
  experimental setting lets every user with `CREATE FUNCTION` and `INSERT` on
  `system.webassembly_modules` run such a module: grant them to the installer
  only.
- The digest in the function's definition ties it to the module cerberus
  embeds. CI rebuilds that module from `rust/` and fails when a byte differs.
- ClickHouse does not cancel a UDF called inside a lambda
  ([ClickHouse#143720](https://github.com/ClickHouse/ClickHouse/issues/143720)).
  The self-check, which is a dozen rows, is the only call cerberus makes that
  way; queries call the kernel on whole columns.

[`toolchain.md`](toolchain.md#rust) describes how the module is built and
tested.
