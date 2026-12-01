Apache Ossie core metadata JSON Schemas, copied unchanged from
https://github.com/apache/ossie (`core-spec/ossie-schema.json`). Licensed to
the Apache Software Foundation under the Apache License 2.0.

Upstream has released neither version below; both are development versions
and still change, so each file is pinned to an upstream commit:

| File | Version | Upstream commit |
|---|---|---|
| `ossie-schema-0.3.0.dev0.json` | 0.3.0.dev0 (current development version) | `35a2ea37e0d852a4da142344f743e5e6981d0598` (2026-12-01) |
| `ossie-schema-0.2.0.dev0.json` | 0.2.0.dev0, final form before 0.3.0.dev0 replaced it | `21e849da3bc207c03e79efa2a0f21b325fe3bf86` (2026-11-03) |
| `ossie-schema-0.2.0.dev0-early.json` | 0.2.0.dev0 as of 2026-09-23, used by releases up to 0.2.1 of this UI | `938a439f0` |

A 0.2.0.dev0 document is valid if either 0.2.0.dev0 schema accepts it. To
move to a newer upstream commit, replace the file, update the commit here
and in `versions.go` (the pinned `$schema` links), and run the tests.

`../testdata/tpcds_semantic_model.yaml` is the upstream example model (same
origin and license), used as a conformance test.
