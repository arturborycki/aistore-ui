Apache Ossie core metadata JSON Schemas, copied unchanged from
https://github.com/apache/ossie (`core-spec/ossie-schema.json`). Licensed to
the Apache Software Foundation under the Apache License 2.0.

Upstream has released neither version below; both are development versions.
0.3.0.dev0 still changes. 0.2.0.dev0 was abandoned upstream ("There will be
no 0.2.0 release", apache/ossie#691): this UI reads and upgrades it, and keeps
writing it only for models that use it (legacy). Each file is pinned to an
upstream commit:

| File | Version | Upstream commit |
|---|---|---|
| `ossie-schema-0.3.0.dev0.json` | 0.3.0.dev0 (current development version) | `66438e7743da79b1552451c804a28795091598fe` (2026-12-07). The schema last changed in `43b84be` (2026-12-02, apache/ossie#287: `display_name`, `extended_metadata`) |
| `ossie-schema-0.2.0.dev0.json` | 0.2.0.dev0, final form before 0.3.0.dev0 replaced it | `21e849da3bc207c03e79efa2a0f21b325fe3bf86` (2026-11-03) |
| `ossie-schema-0.2.0.dev0-early.json` | 0.2.0.dev0 as of 2026-09-23, used by releases up to 0.2.1 of this UI | `938a439f0` |

A 0.2.0.dev0 document is valid if either 0.2.0.dev0 schema accepts it.

To move to a newer upstream commit: replace the schema file and the examples
in `../testdata/upstream/`, update the commit here, in `../testdata/README.md`,
in `versions.go` (the pinned `$schema` links) and in `OSSIE_COMMIT` of
`.github/workflows/ci.yml`, then run the tests.
