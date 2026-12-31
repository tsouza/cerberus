# === Common (shared E2E/Test constants + retry helpers) ===

# ClickHouse images the `-tags=integration` Go tests start through
# testcontainers. testcontainers does the pull itself, single-attempt, so a slow
# Docker Hub fails those lanes the same way it failed the compose lanes — the
# `schema-ddl` job died on a `clickhouse-server:25.8-alpine` manifest HEAD during
# the v1.13.0 release window. Acquiring the images up front makes that pull
# retryable: testcontainers reuses an image already in the daemon.
#
# CH_TEST_IMAGE_PRIOR is the older server the replicated-DDL test pins to prove
# the DDL still applies on the oldest line cerberus emits SQL for
# (versions.yaml probe_fallback_clickhouse), below the minimum supported version.
# TestIntegrationImagePinsMatchTheJustfile holds both against the literals in
# the test sources.
CH_TEST_IMAGE := "clickhouse/clickhouse-server:25.9-alpine"
CH_SCHEMA_TEXT_INDEX_IMAGE := "clickhouse/clickhouse-server:26.8-alpine"
CH_TEST_IMAGE_PRIOR := "clickhouse/clickhouse-server:24.8-alpine"

# CH_NESTED_TTL_PRE_FIX_IMAGE is a pinned build of a supported line without the
# Nested column TTL fix (ClickHouse#129438, first in 26.8.48.11 on this line).
# The column-TTL integration tests start it to prove the schema apply removes the
# traces Events/Links column TTL and refuses the knob on such a server.
CH_NESTED_TTL_PRE_FIX_IMAGE := "clickhouse/clickhouse-server:26.8.47.5-alpine"

# CH_MIN_SUPPORTED_IMAGE is the build of the minimum supported ClickHouse line
# (versions.yaml min_clickhouse) the real-server suites run as their oldest
# supported server: test/regexjit's compiler-less build, test/querylog's
# build without system.all_query_log, and the perf-smoke corpus's
# classic_bucket_layout_two_level tier (test/perf/smoke's
# perfSmokeClassicBucketLayoutCHImage), inside
# chopt.FeatureClassicBucketLayoutTwoLevel's 26.3 to 26.8 auto range. It is one
# of CH_SERVER_SAFETY_IMAGES and CH_QUERY_LOG_IMAGES below.
CH_MIN_SUPPORTED_IMAGE := "clickhouse/clickhouse-server:26.3.17.56-alpine"

# The ClickHouse upgrade-compatibility tests (`clickhouse-upgrade-test`) roll the
# previously bundled server line (CH_UPGRADE_FLOOR_IMAGE) forward to the
# bundled build (CH_UPGRADE_TARGET_IMAGE, the chart's clickhouse.bundled.image)
# and back, and prove the one rollback the text-index
# format contract refuses on CH_TEXT_INDEX_V0_READER_IMAGE, the newest line
# that reads only v0_initial text indexes. CH_PRE_KEYED_IMAGES are the older
# lines (24.8 and 25.3 LTS) the collector's
# asynchronous-metrics queries also run on, and 25.3 is the older line the
# chart's format pin is proved to stop. Exact builds, because each stands for
# a measured fact about that build rather than a floating minor line.
# OTEL_COLLECTOR_CONTRIB_IMAGE is the quickstart collector (docker-compose.yml)
# whose ClickHouse receiver the same lane runs; test/clickhouse-upgrade holds
# it equal to the compose pin.
CH_UPGRADE_FLOOR_IMAGE := "clickhouse/clickhouse-server:26.6.8.7-alpine"
CH_UPGRADE_TARGET_IMAGE := "clickhouse/clickhouse-server:26.8.36.3-alpine"
CH_TEXT_INDEX_V0_READER_IMAGE := "clickhouse/clickhouse-server:26.5.7.64-alpine"
CH_PRE_KEYED_IMAGES := "clickhouse/clickhouse-server:24.8.14.39-alpine clickhouse/clickhouse-server:25.3.14.14-alpine"
OTEL_COLLECTOR_CONTRIB_IMAGE := "otel/opentelemetry-collector-contrib:0.152.1"

# CH_STRICT_SCAN_IMAGE is the server the strict-scan differential boots. Unlike
# the other integration lanes (which pin 25.8 to reproduce a specific
# strict-scan divergence), this lane must EXECUTE every shape the emitter can
# produce — including the native timeSeries*ToGrid family whose chopt floor is
# 25.9, and chopt.FeatureTSGridLastOverTime's own 26.6 floor. A pin below a
# floor does not go red; the server rejects the query before a row decodes and
# the shape silently drops out of scope. Kept at or above the highest
# MinVersion among the chopt features that emit SQL (a SettingOnly feature
# emits none) by TestStrictScanImageClearsChoptFloors. It is the release line
# the deployment surface ships (versions.yaml quickstart_clickhouse), and the
# image perf-nightly's leg on that line boots (clickhouse-version-sync.mjs
# check (h)).
CH_STRICT_SCAN_IMAGE := "clickhouse/clickhouse-server:26.8-alpine"

# CH_PERF_NIGHTLY_ANALYZER_MANDATORY_IMAGE is the server perf-nightly's leg on
# the first analyzer-mandatory line boots (chopt.AnalyzerMandatorySince, 26.9):
# that line refuses enable_analyzer=0, so every plan runs under the analyzer
# there whatever the engine stamps (clickhouse-version-sync.mjs check (h)).
CH_PERF_NIGHTLY_ANALYZER_MANDATORY_IMAGE := "clickhouse/clickhouse-server:26.9-alpine"

# CH_PERF_SMOKE_JOIN_SPILL_IMAGE is the server the perf-smoke corpus's
# join-spill tier boots (test/perf/smoke's perfSmokeJoinSpillCHImage):
# chopt.FeatureJoinSpill floors at 26.4, above CH_TEST_IMAGE. Its own pin, so
# that moving CH_STRICT_SCAN_IMAGE does not move the tier's calibrated
# perf-smoke-baseline.json bounds; the tier moves together with a baseline
# cut. TestIntegrationImagePinsMatchTheJustfile holds this against the literal
# in the test source.
CH_PERF_SMOKE_JOIN_SPILL_IMAGE := "clickhouse/clickhouse-server:26.6-alpine"

# CH_QUANTILE_PROM_HISTOGRAM_IMAGE is the server the quantile_prom_histogram
# real-CH differential boots (internal/chsql's
# TestHistogramQuantile_RankWalkNative_DifferentialRealCH). Its own dedicated
# pin, like CH_TEST_IMAGE_PRIOR's: quantilePrometheusHistogram shipped in
# ClickHouse 25.10, above every other integration lane's pin (CH_TEST_IMAGE is
# 25.9), so reusing CH_TEST_IMAGE here would silently drop the aggregate out
# of scope the same way a stale CH_STRICT_SCAN_IMAGE would for the
# timeSeries*ToGrid family. TestIntegrationImagePinsMatchTheJustfile holds this
# against the literal in the test source.
CH_QUANTILE_PROM_HISTOGRAM_IMAGE := "clickhouse/clickhouse-server:25.10-alpine"

# CH_TAG_GROUPS_IMAGE is the server the ts_tag_groups real-CH differential
# boots (internal/api/prom's TestTagGroups_MatchesMapGrouping_RealClickHouse).
# Its own dedicated pin, like CH_QUANTILE_PROM_HISTOGRAM_IMAGE's:
# chopt.FeatureTSGridTagGroups's floor is 26.2 (timeSeriesThrowDuplicateSeriesIf,
# the higher of the two functions the feature needs) — above CH_TEST_IMAGE's
# 25.9 — so this lane boots its own server rather than reusing CH_TEST_IMAGE.
# TestIntegrationImagePinsMatchTheJustfile holds this against the literal in
# the test source.
CH_TAG_GROUPS_IMAGE := "clickhouse/clickhouse-server:26.2-alpine"

# CH_REGEX_JIT_IMAGES are the builds test/regexjit boots beyond
# CH_MIN_SUPPORTED_IMAGE (the minimum supported line, which it also runs): one release
# of each of the 26.7 and 26.8 lines, whose servers compile regular
# expressions to native code (compile_regular_expressions). Exact tags,
# because the tests record which emitted shapes that specific build compiles.
CH_REGEX_JIT_IMAGES := "clickhouse/clickhouse-server:26.7.13.12-alpine clickhouse/clickhouse-server:26.8.10.6-alpine"

# CH_QUERY_LOG_IMAGES are the exact builds test/querylog's real-server
# evidence pins: the minimum supported line (versions.yaml min_clickhouse), and the
# first line whose server maintains system.all_query_log. Exact tags, because
# each case asserts what that specific build does.
CH_QUERY_LOG_IMAGES := "clickhouse/clickhouse-server:26.3.17.56-alpine clickhouse/clickhouse-server:26.8.10.6-alpine"

# CH_NAN_SORT_IMAGES are the builds the PromQL NaN-extreme, sort-order and
# native-regression real-server pins run on: the minimum supported line, whose
# max and min keep a first-read NaN and whose deriv fit is Prometheus's own
# arithmetic; a 26.7 build, whose deriv fit is Welford's but still reports per
# millisecond; and a 26.8 LTS build, whose max and min skip a NaN and whose
# deriv reports per second.
CH_NAN_SORT_IMAGES := "clickhouse/clickhouse-server:26.3.17.56-alpine clickhouse/clickhouse-server:26.7.13.12-alpine clickhouse/clickhouse-server:26.8.10.6-alpine"

# CH_STORED_LE_INDEX_IMAGES are the builds the stored-`le` index pins run on:
# the minimum supported line and a 26.8 LTS build, whose merge() table
# function skips no granule by a skip index.
CH_STORED_LE_INDEX_IMAGES := "clickhouse/clickhouse-server:26.3.17.56-alpine clickhouse/clickhouse-server:26.8.10.6-alpine"

# The native timeSeries*ToGrid aggregate-state format boundary
# (internal/chsql's TestTSGridStateFormatBoundary_Distributed_RealCH and the
# duplicate-timestamp survivor pins). Exact builds, because each stands for a
# measured fact about that build rather than a minor line: 26.6.8.7 writes
# state format 2; 26.7.1.1315 (the first 26.7 release) and 26.7.13.12 write
# format 3 and still collapse a NaN-bearing duplicate timestamp by scan order;
# 26.8.1.2041 (the first 26.8 release) writes format 4 and carries ClickHouse
# #115920's greatest-value-wins, NaN-loses rule.
# TestIntegrationImagePinsMatchTheJustfile holds these against the literals in
# the test sources.
CH_TS_STATE_V2_IMAGE := "clickhouse/clickhouse-server:26.6.8.7-alpine"
CH_TS_STATE_V3_FIRST_IMAGE := "clickhouse/clickhouse-server:26.7.1.1315-alpine"
CH_TS_STATE_V3_IMAGE := "clickhouse/clickhouse-server:26.7.13.12-alpine"
CH_TS_STATE_V4_IMAGE := "clickhouse/clickhouse-server:26.8.1.2041-alpine"

# CH_DISTINCT_SPILL_IMAGE is the 26.9 build the perf-smoke corpus's
# distinct-spill tier boots (test/perf/smoke's perfSmokeDistinctSpillCHImage):
# chopt.FeatureDistinctSpill floors at 26.9, above every other perf-smoke
# image. It is one of CH_SERVER_SAFETY_IMAGES below.
CH_DISTINCT_SPILL_IMAGE := "clickhouse/clickhouse-server:26.9.25.15-alpine"

# CH_PERF_SMOKE_MERGE_FILTERS_IMAGE is the 24.8 build the perf-smoke corpus's
# merge_plan_filters tier boots (test/perf/smoke's
# perfSmokeMergePlanFiltersCHImage): chopt.FeatureMergePlanFilters resolves
# only from 24.7 up to 24.11, below every other perf-smoke image. It is one
# of CH_SERVER_SAFETY_IMAGES below.
CH_PERF_SMOKE_MERGE_FILTERS_IMAGE := "clickhouse/clickhouse-server:24.8.14.39-alpine"

# CH_SERVER_SAFETY_IMAGES are the exact builds test/chserver's real-server
# probes pin, beyond CH_HISTOGRAM_REPORT_IMAGE (26.6.1.1193, which they share):
# 24.8, whose spilled GROUP BY over the canonical series key
# the spill probe runs; the condition cache's floor (25.3) and the
# last-affected / first-fixed releases of every backported line; the
# projection-filtering boundaries (the 25.11 projection-index read's first
# release and the first whose plain lookup is whole) and an affected release
# of every supported line; the releases whose functions first honour cancellation mid-call; and
# the first line whose analyzer is mandatory, which refuses enable_analyzer=0;
# and the first 26.9 release, the first build carrying the external DISTINCT
# the distinct-spill probe pins (26.8.10.6 is the build below it); and the
# latest release of each line the join runtime-filter condition-cache defect
# reaches (26.1 through 26.6) and 26.7.1.1315, the first clean release; and
# the 26.11 release and the first 26.12 one that bound the set-subquery
# condition-cache defect.
# Exact tags
# rather than floating ones, because each probe asserts what that specific
# build does.
CH_SERVER_SAFETY_IMAGES := "clickhouse/clickhouse-server:24.8.14.39-alpine clickhouse/clickhouse-server:25.3.14.14-alpine clickhouse/clickhouse-server:25.10.7.6-alpine clickhouse/clickhouse-server:25.11.1.558-alpine clickhouse/clickhouse-server:25.12.11.4-alpine clickhouse/clickhouse-server:26.1.12.23-alpine clickhouse/clickhouse-server:26.2.19.43-alpine clickhouse/clickhouse-server:26.3.12.3-alpine clickhouse/clickhouse-server:26.3.13.31-alpine clickhouse/clickhouse-server:26.3.17.4-alpine clickhouse/clickhouse-server:26.3.17.56-alpine clickhouse/clickhouse-server:26.3.77.6-alpine clickhouse/clickhouse-server:26.4.3.37-alpine clickhouse/clickhouse-server:26.4.4.38-alpine clickhouse/clickhouse-server:26.4.5.143-alpine clickhouse/clickhouse-server:26.5.1.882-alpine clickhouse/clickhouse-server:26.5.2.39-alpine clickhouse/clickhouse-server:26.5.5.8-alpine clickhouse/clickhouse-server:26.5.6.64-alpine clickhouse/clickhouse-server:26.5.7.64-alpine clickhouse/clickhouse-server:26.6.8.7-alpine clickhouse/clickhouse-server:26.7.1.1315-alpine clickhouse/clickhouse-server:26.7.13.12-alpine clickhouse/clickhouse-server:26.8.10.6-alpine clickhouse/clickhouse-server:26.8.36.3-alpine clickhouse/clickhouse-server:26.9.1.1629-alpine clickhouse/clickhouse-server:26.9.25.15-alpine clickhouse/clickhouse-server:26.10.2.103-alpine clickhouse/clickhouse-server:26.11.36.6-alpine clickhouse/clickhouse-server:26.12.1.2964-alpine"

# Exact production-report replay image. Kept separate from CH_STRICT_SCAN_IMAGE
# because the captured incident records the full patch version it ran against.
CH_HISTOGRAM_REPORT_IMAGE := "clickhouse/clickhouse-server:26.6.1.1193-alpine"

# The two exact builds the stale-marker Flags pins run on alongside
# CH_TEST_IMAGE (internal/api/prom's TestStaleMarkerFlags_RealCH): the last
# 26.7 build before ClickHouse #115920 and the first 26.8 release carrying it.
# TestIntegrationImagePinsMatchTheJustfile holds these against the literals in
# the test source.
CH_STALE_MARKER_26_7_IMAGE := "clickhouse/clickhouse-server:26.7.13.12-alpine"
CH_STALE_MARKER_26_8_IMAGE := "clickhouse/clickhouse-server:26.8.1.2041-alpine"

# k3s node image for the k3d clusters. Pinned (k3d otherwise picks a default tag
# per k3d version) so we pull ONE known tag with retry and hand it to
# `k3d cluster create --image` — k3d then boots from the host-cached copy
# instead of letting cluster creation pull k3s from Docker Hub mid-flight, which
# intermittently times out ("registry-1.docker.io ... context deadline
# exceeded") and fails the whole e2e. The Docker Hub dependency is already gone:
# `_pull-retry` resolves this ref through the GHCR mirror first and re-tags the
# result to the upstream name, so the host cache holds it under the name below
# without any file here naming a mirror an outside operator cannot read (#1514).
K3S_IMAGE := "rancher/k3s:v1.31.5-k3s1"

# Pull each image with retry + linear backoff. Docker Hub from CI runners
# intermittently times out the pull ("context deadline exceeded"); retrying
# clears the transient failure instead of failing k3d creation / image staging.
#
# The retry itself is `.github/scripts/pull-images.mjs` rather than a bash loop,
# because WHICH failures deserve another attempt is the whole question and it
# has exactly one right answer. A hand-rolled loop retries everything: a
# `manifest unknown` five times (slower red, same verdict), and — the failure
# that made this a rule — a Docker Hub rate-limit refusal five times, spending
# four more pulls out of the quota that is already exhausted. `lib/registry.mjs`
# owns that classification for every call site at once, and reaches the GHCR
# mirror ahead of Docker Hub, which a shell `docker pull` cannot do.
_pull-retry +IMAGES:
    @IMAGE_PULL_BACKOFF_SECONDS=3 node .github/scripts/pull-images.mjs {{IMAGES}}

# Acquire every image a compose stack needs, with retry, BEFORE `up` reaches for
# them. `docker compose up` pulls what it is missing but has no retry of its own,
# so one Docker Hub timeout ("context deadline exceeded" on a manifest HEAD)
# fails the whole lane — which is how the v1.13.0 release's Tier-1 leg died on a
# transient `prom/prometheus` fetch. `_pull-retry` already solved this for the
# k3d lanes; the compose lanes just weren't going through it.
#
# The pre-pull runs `docker pull`, not `docker compose pull`, because the two
# do not share a credential source: measured four seconds apart in one job, the
# CLI pull carried the runner's Docker Hub login and compose's was refused as
# UNAUTHENTICATED. Run through compose, the mechanism built to absorb Docker Hub
# failures was spending the anonymous quota rather than the authenticated one —
# which is why it never helped. `compose-pull-images.mjs` owns the resolution:
# it reads which services are fetchable off the compose model's `build:`
# sections (compose's own `--ignore-buildable` semantics) and pulls each one
# through the shared retry policy. See that module's header for the evidence.
_compose-pull-retry +FILES:
    @echo "==> pre-pulling compose images (retry, over the authenticated pull path)"
    @COMPOSE_PULL_BACKOFF_SECONDS=3 node .github/scripts/compose-pull-images.mjs {{FILES}}
