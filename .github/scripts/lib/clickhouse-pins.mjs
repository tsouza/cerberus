// clickhouse-pins.mjs — read the repository's ClickHouse pins: versions.yaml,
// the single source of truth for the ClickHouse lines the deployment surface
// depends on, and the server images just/common.just pins (the ones the GHCR
// mirror, lib/mirror.mjs, holds).
//
// Both files are intentionally flat, so they are read with line scanners
// rather than a YAML or Justfile parser.
//
// Exports:
//   parseVersionsYaml(text)   a { key: value } map of every top-level line.
//   readJustImages(text)      every clickhouse-server image a single-image
//                             `NAME := "image"` line pins, as a Set.

export function parseVersionsYaml(text) {
  const out = {};
  for (const line of text.split('\n')) {
    const m = /^([a-z_]+):\s*"?([^"#\s]+)"?/.exec(line);
    if (m) out[m[1]] = m[2];
  }
  return out;
}

export function readJustImages(text) {
  const images = new Set();
  const re = /^[A-Z0-9_]+\s*:=\s*"(clickhouse\/clickhouse-server:[^"\s]+)"/gm;
  for (let m; (m = re.exec(text)); ) images.add(m[1]);
  return images;
}
