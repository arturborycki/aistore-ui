# Next session memo

_Last updated: 2026-12-08 (v0.5.0 released)._

## State of the repository

- **Latest release: v0.5.0** (2026-12-08: loading Phases 2–3 (NDJSON,
  Excel, Add Parquet files), v3 `variant`/`geometry`/`geography` loading and
  variant shredding, UI-server previews, scale work; #70–#90), from the
  signed tag `v0.5.0` on `d164d48`.
  - Image: `ghcr.io/arturborycki/aistore-ui:0.5.0`, index digest
    `sha256:0d2a126053d5aabb3e26b59aec2d2a995ad873f4cd4dbcde662eaae001ba47a4`,
    for amd64 and arm64, 76 MB. Smoke-tested locally with the TrueNAS app's
    settings: reports `v0.5.0`, serves the UI over TLS, healthcheck
    healthy, non-root, no warnings in the log.
  - Earlier releases: v0.4.0 (2026-12-07), v0.3.1 (2026-12-05), v0.3.0 (2026-12-03), v0.2.1 (2026-11-22), v0.2.0 (2026-11-05), v0.1.1
    (2026-11-04), v0.1.0 (2026-10-09). Notes are in `CHANGELOG.md`.
  - `latest` follows `main`.
- No open Dependabot PRs (#44, #51, #52, #53 merged 2026-12-05).
- **`main` is protected**:
  - changes must come through pull requests;
  - 12 required checks must pass;
  - no force-push or deletion, and no bypass;
  - auto-merge is off for the repository, so wait for the checks and then
    `gh pr merge`.
- Open code-scanning items are only Trivy *notes* for the distroless base
  image: `tzdata` and `ca-certificates` (DLA-4792-1, -4845-1, -4854-1,
  -4867-1). They clear when distroless ships the updates.
- Dependabot security alerts and automatic security-fix PRs are on. Updates
  come grouped, and the open-PR limit is 10. TypeScript 7 is ignored (see
  Next steps).
- To publish a release, `gh release create` needs the full commit SHA in
  `--target`.

## Done in the last sessions

- **2026-12-07, after v0.4.0 (Unreleased, batching toward v0.5.0).** The
  user wants larger releases: keep merging, don't release per feature.
  - #70: `make e2e-live-load`, a browser run of loading against the lab
    cluster as the limited user `uitest-loader` (3/3).
  - #71: **Data loading Phase 2**: NDJSON, `bucket`/`truncate`
    partitions, sort order, skip bad rows, new columns in the same commit,
    replace contents (one overwrite snapshot), create-and-load in one staged
    commit. Checked on the lab cluster (DATA_LOADING.md §15).
  - #72: Ossie `POST /ossie/v1/validate`, MCP `validate_model`, portability
    report.
  - #73: branches (move, fast-forward), rollback only to ancestors, metadata
    cleanup (`remove-schemas`, `remove-partition-specs`), snapshot log, view
    revert.
  - #74: statistics files (Puffin) panel and footer endpoint, v3 geo and
    variant bounds, `source-ids`, read-only encryption keys.
  - #75: **Data loading Phase 3**: add existing Parquet files (server-side
    copy, name mapping) and Excel (.xlsx). Checked on the lab cluster
    (DATA_LOADING.md §16). AIStor accepts a cross-bucket `CopyObject` into a
    table bucket.
  - The `uitest-loader` policy also has browse actions and read access to
    `aistor-semantics/uitest_import/` (AIStor answers 404 for namespaces
    without `GetNamespace`).
  - #77: loading `variant`/`geometry`/`geography` columns (checked on the
    lab; DuckDB 2.0 reads them back; PyIceberg 0.12 cannot parse the
    spec's unquoted `geometry(srid:4326)`).
  - #78: large catalogs and tables: explorer pages of 200, windowed lists
    (`@tanstack/react-virtual`), capped full listings. AIStor's page tokens
    checked on the lab.
  - #79: **AIStor's `PreviewTable` crashes the AIStor server on a table
    with a geometry column** (connection closed, process restarts). The BFF
    refuses such previews (route `Guard`, `catalog/preview_guard.go`) and
    the Preview tab explains. Worth reporting to MinIO. Live e2e
    (`make e2e-live-load`) now covers variant/geometry and Excel, 6/6.
- **2026-12-08 (Unreleased, same batch).** The four open items, then a
  code review and a Fable usability review, whose findings were fixed.
  - #81, #84: **the UI server reads previews AIStor cannot**
    (`load/tablepreview.go`, wired as `catalog.Deps.LocalRead`). Geometry,
    geography and variant tables are never sent to AIStor; AIStor 500s
    such as "read batch: not implemented" fall back to the local read. A
    schema the guard cannot check is never forwarded. Caps: 4 concurrent
    reads, 2 minutes, 16 MiB per response.
  - #82, #85: opt-in "Shred variant columns" (iceberg-go's
    `write.parquet.shred-variants`, set in memory only); the partition
    counter matches iceberg-go's partitions.
  - #83: "Add Parquet files" accepts v3 `VARIANT`/`GEOMETRY`/`GEOGRAPHY`
    columns (`load/importv3.go`).
  - #86–#88: usability fixes (preview notes and failure states, import
    refusals with next steps, shredding report per column, hidden
    inference warnings for v3 sources).
  - **docs/AISTOR_ISSUES.md** has three AIStor preview bugs written up to
    file with MinIO: §1 the geometry crash (**file privately via SUBNET**;
    the user files it), §2 lower-case `parquet` in manifests refused,
    §3 an empty array in a variant shown as null (shredded or not).
  - #89: the lab smoke test of main found two **arrow-go v18.9.0 bugs**
    (written up in AISTOR_ISSUES.md for apache/arrow-go; not filed yet):
    shredding writes an empty array as two list entries, so later rows'
    lists land in the wrong rows (data corruption), and variant
    `MarshalJSON` writes `[]` as null. Shredded loads now refuse values
    holding an empty array (`load/shredguard.go`; the canary test
    `TestArrowGoShredsEmptyArraysWrongly` fails when arrow-go is fixed,
    then drop the guard); the preview uses `source.VariantJSON`.

- **2026-12-05: v0.3.1** (#55, #56, #44, #51–#53, #58; #59 pins the TrueNAS
  YAML app).
  - #55: column types follow the format version (v3: `timestamp_ns`,
    `timestamptz_ns`, `variant`, `geometry`, `geography`, `unknown`);
    namespace action "Upgrade tables to Iceberg v3…"; Maintenance tab
    "Run now…" for snapshot expiration. AIStor has **no API to start a
    maintenance job**, so compaction and unreferenced-file removal only run
    on AIStor's schedule. Not yet tried against the user's AIStor.
  - #56: `docs/DATA_LOADING.md`, design for CSV/Parquet loading in the BFF.
    The user accepted all proposals (§12).
  - #60 and #61: Phase 0 spike done (§13). iceberg-go v0.8.0 chosen;
    S3 signing fix for keys with `=` (in Unreleased); test server supports
    writes. Lab cluster: v2/v3/partitioned appends OK, `first-row-id`
    validated (bad value → generic 500), AIStor `append` update unusable,
    load permissions in §8. Spike program on branch `claude/load-spike`
    (not for merge). Lab user `uitest-loader` (policy `uitest-loader`,
    secret in git-ignored `deploy/local/uitest-loader.env`).
  - #62: Iceberg v3 gaps: deletion vectors in the Files tab (delete size
    bug fixed), row lineage display, snapshot delete counters, v3 upgrade
    preflight, schema evolution blocked on tables with default values.
  - #63: Ossie re-pinned to apache/ossie 66438e7 (0.2.0.dev0 abandoned
    upstream, now legacy); display_name/extended_metadata; conversion
    warnings; stricter validation; `ossie-conformance` CI job. Open:
    nested struct leaves are generated as `a.b`, which OSSIE_SQL_2026
    cannot express (CI skips that field).
  - #64: **Data loading Phase 1** (off by default, `load.enabled`): create
    from CSV/Parquet and append, checked on the lab cluster as the limited
    user `uitest-loader`. Differences from the design in DATA_LOADING.md §14.
  - Lab access from this Mac needs macOS Local Network permission for the
    terminal app (Swarm); without it non-Apple binaries get "no route to
    host" while `curl` works.
  - Advisory GHSA-52v8-fjmv-939x (high) published for the 0.1.0–0.2.1
    sign-in bypass.
- **2026-12-03: v0.3.0** (#45, #48, #47, #49, #50; #54 pins the TrueNAS YAML
  app).
  - **Security: access-key sign-in bypass in 0.1.0–0.2.1.** aws-sdk-go-v2's
    `v4.Signer` caches the derived signing key per access key and day,
    ignoring the secret, and `aistor.Client` shared one signer. After one
    good sign-in, the same access key with any secret was accepted that day.
    Fixed by a signer per request (`Client.sign`). Advisory
    GHSA-52v8-fjmv-939x, published 2026-12-05.
  - Ossie 0.3.0.dev0 (the default for new models) alongside 0.2.0.dev0:
    per-version schemas pinned to upstream commits, conversion, cardinality,
    dataset metrics, `?spec=` on serving.
  - Serving with AIStor access keys over HTTP Basic
    (`semantic.serving.accessKeys`; needs an https public URL). Guide:
    `docs/SERVING.md`.
  - The review fixes: admin entries qualified by method, sign-in failure
    limits, session rotate/revoke races, audit drain at shutdown, and
    others (see `CHANGELOG.md`).
  - Left open: large-number precision in `ai_context`; no virtualization of
    the files, partitions and views tables; `listAll*` fetches everything.

- **2026-11-22: v0.2.1.**
  - The release itself.
  - `deploy/truenas` now pins `:0.2.1`.
  - The catalog PR is pinned to 0.2.1, with a ping on it (see below).
- **2026-11-16:**
  - #38: Go 1.26.11 and the dependency updates.
  - #39:
    - `deploy/truenas/docker-compose.yaml` now uses plain `AISTOR_UI_*`
      variables instead of an embedded YAML block. Old installs keep
      working; only the tag changes.
    - The login page showed `vv0.2.0`; fixed.
- **2026-11-05: environment variable configuration (v0.2.0).**
  - Every setting can be `AISTOR_UI_<YAML path, upper snake case>`. The
    first cluster and session key are `AISTOR_UI_CLUSTER_*` and
    `AISTOR_UI_SESSION_KEY_*`. Code: `backend/internal/config/env.go`.
  - Unknown `AISTOR_UI_*` variables fail startup. Exemptions: variables the
    file references as `${VAR}`, the `-config env:NAME` variable, and
    `AISTOR_UI_CONFIG` / `AISTOR_UI_DEBUG`.
- **Earlier:**
  - v0.1.1 and v0.1.0;
  - the catalog draft and App Request #6035;
  - columns, statistics, the Files tab, catalog configuration, the theme
    switch;
  - TrueNAS YAML packaging;
  - CI hardening;
  - endpoints only from configuration.

## TrueNAS community catalog (merged)

- **Merged 2026-11-24** by stavros-k: truenas/apps#6397 (merge commit
  `a547331`), community train.
  - App `iceberg-catalog-ui`, titled "Iceberg Catalog UI".
  - Catalog version 1.0.0, app version 0.2.1 at merge; Renovate should
    bump it to 0.3.0.
  - Template library 2.3.21; default port 30621.
- The maintainer finished the app themselves before merging. The details are
  in `deploy/truenas-catalog/SUBMISSION.md`. In short:
  - an explicit health check (`use_built_in` is only for custom apps);
  - `type: uri` instead of regexes;
  - one test file;
  - a generated README.
- **Updates:** Renovate there bumps the tag and digest on each `vX.Y.Z`
  release. Template or form changes need our own PR from the fork, with
  `version` bumped.
- `deploy/truenas-catalog/iceberg-catalog-ui/` is a copy of the merged app.

## Deployments

- **TrueNAS custom YAML app** `aistor-catalog-ui` (port 30443). To upgrade:
  Edit → change the image tag to `:0.5.0` → Save. If the install is on
  `:latest`, run this from System → Shell:
  `sudo midclt call -j app.pull_images aistor-catalog-ui '{"redeploy": true}'`.
  The agent has no SSH or API access to the NAS.
- **Local workstation container** `aistor-ui-local`: stopped, on an old
  build. HTTPS on 443 with mkcert; config in the git-ignored `deploy/local/`
  (never commit it). Recreate it with `ghcr.io/arturborycki/aistore-ui:0.5.0`
  if needed. Node tools need
  `NODE_EXTRA_CA_CERTS="$(mkcert -CAROOT)/rootCA.pem"`.

## Next steps

1. **The user upgrades the TrueNAS app to 0.5.0** (the YAML app is pinned
   to it; they ran 0.3.0 since 2026-12-04). Then try a v3 table with the
   new types, the namespace upgrade, and "Run now" on the user's AIStor.
2. **Data loading follow-ups:** nothing open from the plan. Watch
   iceberg-go for a first_row_id setter to drop the reflection in
   `assignRowIDs`. When AIStor fixes the bugs in docs/AISTOR_ISSUES.md,
   narrow the preview guard (`catalog/preview_guard.go`).
   - **Upstream, decided 2026-12-09: wait for releases, don't pin main.**
     We are on the latest releases (arrow-go 18.9.0, iceberg-go 0.8.0);
     their main branches carry unreleased fixes (next releases expected
     late December or January). Filed by us: apache/arrow-go#1754
     (shredded empty arrays: when fixed, the canary
     `TestArrowGoShredsEmptyArraysWrongly` fails; remove
     `load/shredguard.go`), #1755 (`[]` as JSON null) and #1756 (NTZ/time
     in the local zone); `source/variantjson.go` can stay either way.
   - **When the releases land, check these unreleased fixes against our
     code** and add tests where they matter: iceberg-go #2675 (Parquet
     millisecond timestamps converted to micros: "Add Parquet files"
     refuses them today), #2667 (explicit default CRS kept on write),
     #2597 (incomplete Parquet statistics omitted), #2709 (empty
     string/binary bounds kept), #2646 (name mapping updated on schema
     changes); arrow-go #1678 (`ParseJSON` decimal bounds, used for every
     variant value), #1741 (time zone restored after a coerced timestamp
     unit), #1737 (`UpdateFromArrow` nulls), #1715 (nested field pruning).
3. **Next release (v0.6.0):** nothing is in Unreleased yet. Batch features
   into a major release and cut it only when the user says so.
4. **Watch for the Renovate PR on truenas/apps** bumping
   `iceberg-catalog-ui` to 0.3.x, then refresh `deploy/truenas-catalog/`.
   Optional: our own PR adding a serving toggle to the catalog form.
5. **TypeScript 7:** Dependabot ignores the major version. typescript-eslint
   8.72.1 still supports TypeScript below 6.1 only. When that changes,
   comment `@dependabot unignore typescript` and upgrade both.
6. Idea not started: an OIDC section in the catalog app's form. (Staged
   create shipped as create-and-load in #71.)

## Blockers and open questions

- TrueNAS's validation image can't write files under amd64 emulation on
  Apple Silicon (`openat2`). Local rendering uses a plain-write shim; their
  CI is the final check.
- **Local workstation:**
  - `fuse-t` is at 1.2.9 (done 2026-11-22).
  - The `apps_validation` image was removed after the merge. Pull it again
    for a future template PR.
