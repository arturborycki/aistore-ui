# Changelog

All notable changes to this project are documented here. Versions follow
[Semantic Versioning](https://semver.org/). Container images are published as
`ghcr.io/arturborycki/aistore-ui:<version>`.

## [Unreleased]

## [0.5.0] - 2026-12-08

Loading NDJSON and Excel files, adding Parquet files to a table without
rewriting them, Iceberg v3 `variant`, `geometry` and `geography` columns
(with optional variant shredding), previews for tables AIStor cannot
preview, and an explorer that stays fast on large catalogs.

**Upgrading:** no configuration change is needed; loading is still off
until `load.enabled: true`. "Add Parquet files…" also needs
`s3:ListBucket` and `s3:GetObject` on the source bucket. Previews of
tables with `geometry`, `geography` or `variant` columns, and of tables
AIStor's preview fails on, are now read by the UI server with the user's
credentials, so they use the UI container's memory. AIStor's own preview
stops the AIStor server on tables with `geometry` columns
(docs/AISTOR_ISSUES.md): keep other clients from previewing them.

### Added
- **Data loading, Phase 2** (docs/DATA_LOADING.md §15; loading stays off
  by default):
  - NDJSON files (one JSON object per line, optionally gzip), with nested
    objects and arrays as struct and list columns.
  - "Skip rows with bad values (up to N)": the load goes ahead and lists
    the skipped rows with line, column and reason.
  - Replace a table's contents in one snapshot, after typing the table
    name.
  - Add file columns that the table does not have, in the same commit as
    the data.
  - Create a table from a file and load it in one commit: if the load
    fails, no table is created.
  - Tables partitioned with `bucket` and `truncate` can be loaded, and data
    files are written in the table's sort order.
- `make e2e-live-load`: data loading through the browser against a real
  AIStor, on a new `uitest_*` table.
- `POST /ossie/v1/validate` checks an Apache Ossie document (YAML or JSON)
  with the editor's rules and returns `{valid, specVersion, errors,
  warnings}` in the shape of the Ossie REST API draft (apache/ossie#573).
  `?spec=` also returns it converted, `?report=true` adds a portability
  report. It is public (it reads no data), rate-limited per address and
  capped by size and concurrency; request errors are RFC 9457 problems.
- MCP tool `validate_model` returns the same diagnostics.
- The portability report shows each expression's most portable form and
  dialects (matching upstream `validate.py --report`), counts, the share
  of extensions and an A–F grade.
- Branches: move any branch to a snapshot ("Move a branch here") and
  fast-forward a branch to a branch or tag that descends from its head;
  other targets are refused with the reason. Each change asserts the
  moved branch's head and keeps its retention.
- Maintenance: metadata cleanup removes unused schemas and partition
  specs that no manifest of any snapshot uses (checked by reading the
  manifest lists, up to 200 snapshots), guarded by the current schema or
  default spec and every branch head.
- Metadata tab: the table's snapshot log.
- Views: make an earlier version current again, after previewing the SQL
  and column changes.
- Metadata tab: statistics files (Puffin) with their blobs (columns, NDV,
  properties), the footer read on demand, and partition statistics;
  "Remove statistics" commits `remove-statistics` /
  `remove-partition-statistics` after confirmation.
- Column statistics decode Iceberg v3 geometry/geography bounds (bounding
  box, antimeridian-aware) and variant bounds per JSON path.
- Read-only v3 encryption details: table encryption keys, the snapshots
  that use them, and key-metadata sizes of manifests and files. Key
  material is never shown.
- API `GET …/t/{table}/statistics-footer?path=` reads a registered
  statistics file's Puffin footer with the caller's credentials
  (size-bounded range read, LZ4 supported).
- **Data loading, Phase 3** (docs/DATA_LOADING.md §16):
  - "Add Parquet files…": pick Parquet files in a bucket you can read,
    check them against the table (types, columns, partition), and add
    them without rewriting: they are copied into the table on the server
    and committed in one snapshot. Files without Iceberg field ids are
    matched by name, and the table's name mapping is set.
  - Excel workbooks (.xlsx): choose the sheet, a header row, and whether
    error cells load as null. Date-formatted cells become dates or
    timestamps, formulas give their saved result. Workbooks are read
    without a spreadsheet library, and hostile files (zip bombs, false
    size claims) are refused before large allocations.
- **Data loading: `variant`, `geometry` and `geography` columns** (Iceberg
  v3; docs/DATA_LOADING.md §16). JSON loads into `variant`; WKT, WKB or EWKB
  as hex, or GeoJSON load into `geometry` and `geography`. Sources are CSV,
  Excel, NDJSON and Parquet, including Parquet
  `VARIANT`/`GEOMETRY`/`GEOGRAPHY` columns. The mapping step and
  create-from-file offer the geometry encoding and say how values are read;
  the column's CRS applies and values are never reprojected. Bad values are
  row errors with line and column, and can be skipped. The load capabilities
  list the features `variant` and `geo`. Checked on the lab AIStor: tables,
  manifests (geometry bounding boxes) and the files read back exactly with
  DuckDB. PyIceberg 0.12 cannot load tables with geo columns: it expects a
  quoted CRS, `geometry('srid:4326')`, unlike the spec. Each mapped column
  says how its values are read and what fails the load; type-inference
  warnings about the file column (such as mixed JSON types) are hidden
  while it feeds a variant, geometry or geography column.
- **Data loading: "Shred variant columns"** (opt-in, off by default;
  docs/DATA_LOADING.md §16; feature `variantShredding`, plan field
  `shredVariants`). The top-level variant columns of a v3 table are written
  shredded: object fields found in at least 10% of a file's sampled values,
  always with one type, are also stored as typed Parquet columns, so engines
  can skip data by them. Each data file gets its own layout, inferred by
  iceberg-go from its first 1,000 rows. Values read back the same (tested
  against unshredded loads with iceberg-go and DuckDB 2.0), and iceberg-go
  writes the spec's variant bounds for the typed fields. `load.maxPartitions`
  still stops a partitioned load as rows arrive. Without the option, loads
  now always write unshredded, even if the table sets
  `write.parquet.shred-variants`. The lab AIStor accepts the files.
  Values that hold an empty array cannot be shredded yet: arrow-go 18.9
  writes shredded empty arrays wrongly (the lists of later rows move to
  the wrong rows), so such a load is refused and nothing is committed.
  The load result says, per column, which fields were stored as typed
  columns (read back from the written files' footers), or that the column
  was not shredded and why; the snapshot summary records
  `aistor-ui.shred-variants=true`.
- "Add Parquet files…" adds files with `variant`, `geometry` and
  `geography` columns to v3 tables when they are what an Iceberg v3 writer
  writes: Parquet `VARIANT` groups, unshredded or shredded (checked
  strictly against the Parquet shredding spec), and `GEOMETRY`/`GEOGRAPHY`
  columns with the table column's CRS and edge algorithm. Plain binary
  columns, unannotated variant groups and other CRS or edges are refused
  with the reason. The manifests get geometry bounding-box bounds (from the
  files' geospatial statistics) and null and value counts for all three
  types; no geography or variant bounds (docs/DATA_LOADING.md §3.3). A
  table with a partition field on such a column is refused up front.
  Refusals say what to do next: reproject the data, use a column type
  such as `geometry(srid:4326)` for WGS 84 files, or use Load data for a
  file whose variant layout breaks the spec. When the refused files all
  have the same problems, the dialog lists them once.
- Files tab: "Show all N files" lists up to 10,000 files of a snapshot
  when there are more than the first 1,000.

### Changed
- "Not found" pages add that AIStor also answers "not found" when your
  policy does not allow reading the object.
- The MCP endpoint accepts requests up to twice `semantic.maxModelBytes`
  (at least 1 MiB) and says clearly when a request is too large.
- Snapshots: "Roll back to this snapshot" is offered only for ancestors
  of main's current snapshot (Iceberg's rollback); any other snapshot can
  be "Set as current snapshot", with a warning that it is not an ancestor.
- Partition and sort fields with v3 `source-ids` (multi-argument
  transforms) are shown as `transform(col1, col2)`; the layout editors
  refuse to rewrite them instead of dropping arguments.
- The table property `schema.name-mapping.default` may be up to 512 KiB
  (other property values stay limited to 2 KiB), so tables with many
  columns can carry a name mapping.
- Parquet columns annotated as JSON infer as `string` instead of `binary`.
- When a table is created from a file, the type picker offers only the v3
  types the server can load.
- **Large catalogs and tables:**
  - The explorer tree reads each level 200 entries at a time instead of
    the whole listing; "Show more" reads the next page, and the
    warehouse filter asks the server while more warehouses exist.
  - The Views tab loads 200 views at a time ("Load more views");
    filtering reads the rest.
  - Lists with more than 200 rows render only the rows in view, with a
    sticky header and the same filters: Files tab (partitions, files,
    manifests), views, activity, and the schema tree of very wide tables.
  - Long schema change lists, inline column lists and expanded tables in
    the explorer are capped, with a way to see the rest.
  - Full listings are capped, with a note when the cap is hit: "Upgrade
    tables to Iceberg v3" (10,000 tables), semantic table pickers (1,000
    tables), activity CSV export (100,000 records).

### Fixed
- **The UI no longer asks AIStor to preview tables with `geometry` or
  `geography` columns.** AIStor's preview stops the AIStor server on a
  geometry column (the connection closes and the server restarts). The
  server checks the current schema at any depth and reads such previews
  itself instead (below).
- **Previews AIStor cannot read are read by the UI server.** Tables with
  `geometry` or `geography` columns, and tables AIStor's preview fails on
  (a 500 "read batch: not implemented", for example with merge-on-read
  delete files, or files another engine wrote that AIStor's reader
  refuses), are read by the UI server with the signed-in user's
  credentials. Geometry and geography show as WKT and variant as JSON; the
  other values have the same forms as AIStor's preview. The Preview tab
  says the UI server read the rows, and why, and how geometry and variant
  values are shown. When neither AIStor nor the UI server can read the
  preview, it gives each reason and offers Try again. Files without
  Iceberg field ids are matched by column name when the table has no name
  mapping.
- Tables with `variant` columns are previewed by the UI server as well:
  AIStor's preview shows an empty array in a variant value as null. The
  UI server shows it as `[]` (arrow-go's JSON encoding of variants writes
  null too, so the server uses its own).
- docs/AISTOR_ISSUES.md: three AIStor preview bugs, written up to file
  with MinIO.

### Development
- The test catalog supports `remove-schemas` and `remove-partition-specs`.
- The test server's v3 tables carry statistics files, partition
  statistics and encryption keys.
- Fuzz targets `FuzzGeoText` and `FuzzWKB`; round-trip tests check values,
  Parquet logical types and manifest bounds; e2e for variant and geometry
  loading. geoarrow-go and go-geom are direct dependencies (they were
  already in the module graph).
- Test server control API: `POST /scale` seeds a large namespace
  (tables, views, a table with many data files, a wide table) and
  `DELETE /scale` removes it. View listings are token-paged in name order.
- New dependency `@tanstack/react-virtual` 3.14.28, pinned. e2e
  `scale.spec.ts` covers a namespace with 2,000 tables and a table with
  5,000 files.

## [0.4.0] - 2026-12-07

Loading CSV and Parquet files into tables (opt-in), Iceberg v3 deletion
vectors and row lineage, and the Ossie semantic layer brought up to date
with upstream.

**Upgrading:** no configuration change is needed; loading stays off until
`load.enabled: true` (or `AISTOR_UI_LOAD_ENABLED=true`). A load holds
roughly 150–400 MiB while it runs, so raise the container memory limit
when turning it on (the TrueNAS YAML app: 2 GiB). The policy a user needs
to load data is in the README (`load.enabled`). The image grows from about
30 MB to 74 MB (Apache iceberg-go and arrow-go).

### Added
- **Loading data from files** (off by default; `load.enabled`,
  docs/DATA_LOADING.md): create a table from a CSV or Parquet file, or
  append one to an existing table, as the signed-in user. The server
  infers the schema from a sample, lets the user map file columns to
  table columns, streams the file into Iceberg data files with the
  user's AIStor credentials, and commits one snapshot. Bad values are
  reported with their line and column and nothing is loaded. Settings
  `load.*` / `AISTOR_UI_LOAD_*`; `/auth/me` reports `features.load`.
- Files tab: v3 deletion vectors (the data file each one applies to,
  blob offset and size), the columns equality deletes match on, a
  breakdown of delete files, and an estimated live-row count ("at most"
  when there are equality deletes).
- v3 row lineage: next row ID in the overview, first row ID and added
  rows in snapshot details, manifest and data-file `first_row_id` in the
  Files tab.
- The snapshot list shows delete counters (position and equality
  deletes, delete files, deletion vectors); the overview shows total
  position and equality deletes.
- The v3 upgrade dialogs (table and namespace) flag tables with position
  delete files and remind that AIStor and every engine must support v3.
- Ossie 0.3.0.dev0 `display_name` and `extended_metadata` (group labels,
  hidden, default aggregation, default time granularity, desired
  direction) on fields and metrics: editable in the model editor,
  searchable, and dropped with a warning when a model is served as
  0.2.0.dev0.
- `/ossie/v1/models/…?spec=` returns conversion warnings in the
  `Ossie-Conversion-Warnings` and `Ossie-Conversion-Warning-Count`
  headers; MCP `get_model` returns them in a `warnings` block.

### Changed
- Format upgrades are limited to v1→v2, v1→v3 and v2→v3.
- The bundled Ossie 0.3.0.dev0 schema follows apache/ossie 66438e7
  (2026-12-07); all upstream example models are test fixtures.
  0.2.0.dev0, which upstream abandoned, is documented as legacy.
- Ossie validation follows upstream's rules: wrong `AGG`/`METRIC` forms
  are errors, a bare `dataset.metric` is a warning, key coverage follows
  the relationship's cardinality, and keys that are not fields are errors
  in 0.3.0.dev0.

### Fixed
- Ossie models generated from tables with struct columns gave each leaf
  the portable expression `shipping.city`, which Ossie's portable SQL
  reads as "field `city` of dataset `shipping`", so upstream's validator
  rejected them. Struct leaves now carry only a `DUCKDB` dialect
  expression; renaming the column keeps it that way.
- Deletion vectors were shown as position delete files, and the delete
  size counted their shared Puffin file once per vector.
- Evolving the schema of a table with column default values (for example
  a registered table) silently dropped them. Schema evolution is now
  blocked for such tables, with an explanation. The server's check for
  default values also covers structs inside lists and maps.
- Object requests signed keys containing characters such as `=`, spaces
  or `:` with the double URI encoding AWS uses for non-S3 services, so
  AIStor would refuse them. They are now signed the way S3 expects. No
  current screen reads such keys; loading data into partitioned tables
  will.
- Ossie extension data now survives conversion between 0.2.0.dev0 and
  0.3.0.dev0 unchanged, and large integers keep their precision.
- YAML `.inf`/`.nan` in Ossie models were silently stored as 0; they, and
  timestamps inside extension data, are now refused with a clear error.
- The metrics editor flagged `AGG(dataset.metric)` as an unknown field.

### Development
- The test server writes delete manifests (position deletes, deletion
  vectors, equality deletes) and v3 row lineage for its sample tables.
- The test server supports S3 multipart upload, ranged reads, unsigned
  payloads and the `add-snapshot` commit (with v3 row-lineage checks).
- `docs/DATA_LOADING.md`: results of the Phase 0 spike (§13); the writer
  library is iceberg-go. Lab-cluster results: v2, v3 and partitioned
  appends, `first-row-id` checks, and the AIStor permissions a load needs
  (§8).
- CI validates the Ossie documents the server writes with upstream's
  `validation/validate.py`, and checks the bundled schema against the
  pinned upstream commit.

## [0.3.1] - 2026-12-05

Table features that were missing for Iceberg v3. No configuration changes.

### Tables
- **Iceberg v3 types.** The column type list now depends on the table's
  format version: v3 tables offer `timestamp_ns`, `timestamptz_ns`,
  `variant`, `geometry` and `geography` (with an optional CRS and, for
  geography, an edge algorithm) and `unknown`. v1 and v2 tables no longer
  offer the nanosecond timestamps, which they cannot hold. Switching a new
  table back to v2 flags any v3 column. `variant`, `geometry`, `geography`
  and `unknown` cannot be partition, sort or row-key columns or map keys;
  `unknown` columns must be optional and, on v3, can later become any type.
- **Upgrade a namespace's tables to v3.** Namespace actions → "Upgrade
  tables to Iceberg v3…" lists the tables with their format versions and
  upgrades the selected ones, one commit per table, reporting each result.
- **Run snapshot expiration now.** AIStor has no API to start a maintenance
  job on demand, which the Maintenance tab now says. Snapshot expiration can
  still be run from there: "Run now" applies the configured policy (minimum
  snapshots per branch and maximum age; S3 Tables defaults when none is
  configured) as a catalog commit with your credentials, after showing the
  snapshots it removes. Compaction and unreferenced file removal run only
  on AIStor's schedule.

### Documentation
- `docs/DATA_LOADING.md`: design for loading CSV and Parquet files into
  tables from the UI (not built yet).

### Dependencies
- Minor updates of the Go and frontend dependencies, and
  `@testing-library/jest-dom` 8 for the frontend tests.

## [0.3.0] - 2026-12-01

Security update with new features. **Upgrade soon if access-key sign-in
(`auth.builtin`) is enabled**, as in the TrueNAS apps: see the first
Security item.

**Before upgrading, check:**
- `auth.adminUsers`: with more than one sign-in method enabled, write
  entries as `ldap:alice`, `builtin:ACCESSKEY` or `oidc:alice`. Bare names
  are then ignored (and logged at startup).
- `clusters[].stsDuration` must be at least 15 minutes.
- Only `${VAR}` is expanded in the configuration file; `$VAR` is kept as
  written, and `$$` is a literal `$`.
- New semantic models are Ossie 0.3.0.dev0. Existing models keep their
  version until you upgrade them; `semantic.specVersion: 0.2.0.dev0` keeps
  new models on 0.2.

### Security

- **Access-key sign-in could accept a wrong secret (affects 0.1.0–0.2.1).**
  The SigV4 signer caches the key it derives from a secret by access key
  and day, without the secret. A signer was shared, so after a correct
  access-key sign-in, the same access key with any secret was signed with
  the cached key and accepted by AIStor, until another access-key sign-in
  replaced it; the same applied to the password step-up. In the other
  order, a wrong secret sent first made the right one fail. Every request
  now gets its own signer. LDAP and OIDC sign-in were not affected.
  **Upgrade if access-key sign-in (`auth.builtin`) is enabled**, as it is
  in the TrueNAS apps. Advisory:
  [GHSA-52v8-fjmv-939x](https://github.com/arturborycki/aistore-ui/security/advisories/GHSA-52v8-fjmv-939x).
- **`auth.adminUsers` entries name the sign-in method:** `ldap:alice`,
  `builtin:ACCESSKEY` or `oidc:<username or subject>`. Before, a bare
  `alice` also matched an access key named `alice`. A bare name still works
  when a single sign-in method is enabled; with several, it is ignored and
  logged at startup. **Check `adminUsers` before upgrading** if you enable
  more than one sign-in method.
- A session that was signed out or revoked while one of its requests was
  renewing OIDC credentials could come back, without appearing in the
  session lists. Session writes now only update sessions that still exist.
- Admin rights follow group changes at the identity provider when OIDC
  credentials are renewed, instead of lasting until the session ends.
- With `server.trustProxy`, the client IP is the `X-Forwarded-For` entry
  added by the nearest trusted proxy (new: `server.proxyHops`, default 1),
  not the leftmost entry, which the client controls. Sign-in attempts are
  also limited per account: an account that has had more than three
  addresses' worth of failed attempts (3 × `limits.loginPerMinute`) waits a
  moment. Only failures count, so a single address cannot lock anyone out.
- Failed sign-ins no longer go into the activity of the user whose name was
  typed (anyone could fill it). Administrators still see them. The activity
  stores are bounded in the number of users they track.
- The logout URL no longer carries the ID token. Providers that need it can
  have it back with `auth.oidc.endSessionIdTokenHint`.
- An SSO step-up needs the identity provider to report when the user signed
  in (`auth_time`); a silent single sign-on no longer counts.
- Requests to `/ossie` are limited per address before the token is checked,
  and a failing identity provider is not queried again for 10 seconds.
- Reading manifests (Files tab, column statistics) is bounded for the whole
  server, objects are limited to 32 MiB, and the remaining reads stop at the
  first error.
- A rare data race between parallel credential renewals in one request.
  OIDC renewals for several clusters of one session no longer race for the
  same refresh token, and a session's idle-timer update no longer writes
  back older credentials.
- A step-up that raced with a sign-out or an administrator's revoke could
  keep the session alive under its new ID.

### Apache Ossie 0.3.0.dev0

- Semantic models can be **Ossie 0.3.0.dev0** (the current development
  version, now the default for new models) or **0.2.0.dev0**, which it
  replaces. Upstream has released neither; each schema is pinned to an
  upstream commit.
  - Every document is validated against the schema of the version it
    declares. 0.2.0.dev0 documents written by earlier releases stay valid.
  - A model keeps its version when it is saved. **Upgrade to 0.3.0.dev0** on
    the model's Overview tab converts it (renamed lists, extension data as
    objects); the YAML tab shows the result before you save.
  - New: relationship **cardinality** (edited in the relationship dialog)
    and **dataset-scoped metrics** (validated, searchable, shown on the
    Metrics tab, edited as YAML). New expressions use the portable `sql`.
  - `semantic.specVersion` chooses the version of new models.
- Serving: `?spec=` on `/ossie/v1/models/…` and the MCP `get_model` tool
  convert a model to another version on read. `/ossie/v1/schema?version=`
  returns either schema (the newest by default), and the index lists each
  model's `specVersion`.
- Ossie 0.1 documents (a `semantic_model` list) are refused with a hint on
  how to convert them.

### Serving models to tools and agents

- The read API and MCP endpoint (`/ossie`) accept **AIStor access keys**
  (HTTP Basic over HTTPS) with `semantic.serving.accessKeys`, so they work
  without an OIDC provider, for example on TrueNAS. Each key is exchanged
  with STS `AssumeRole` like the access-key sign-in, and AIStor's policy for
  the key decides what it may read. Failed attempts are limited per key and
  per address and recorded in the activity log.
- New guide: [docs/SERVING.md](docs/SERVING.md), with a read-only policy for
  agent users and MCP client settings. The TrueNAS YAML app has the two
  settings ready to uncomment.

### Interface

- **Large catalogs:** the explorer tree shows 200 entries per level with
  "Show more"; the command palette ranks local matches and keeps the best
  200; expanding a table no longer loads its whole snapshot history; the
  snapshot timeline shows 100 at a time (very long histories used to fail).
- **Keyboard and screen readers:** the explorer tree is a proper tree (one
  tab stop, arrow keys, Home/End, Enter); table, view, namespace and
  warehouse names are links (open in a new tab works); focus returns to
  the control that opened a dialog; toasts pause on hover or focus and
  errors stay until dismissed; page-level errors are announced.
- Activity: "Load more" no longer duplicates or skips records while new
  ones arrive; with more than one page loaded, new records are offered
  instead of refreshing underneath you.
- Namespace pickers list up to 500 namespaces, load them in parallel and
  say when the list is cut. Search errors in the command palette are shown
  as errors, not as "No results".
- Layout: tab bars scroll with arrows instead of clipping, the schema grid
  scrolls instead of cutting columns, phone breadcrumbs collapse to
  "… › page", compact stat cards on phones, and form controls have a
  border with at least 3:1 contrast in both themes.
- The table header's totals and the Files tab's totals say where they come
  from (snapshot summary versus manifests).

### Fixes

- The access log names the signed-in user (the `user` field was always
  empty), and API callers of `/ossie` by their key or token user.
- Catalog search follows every page of namespaces, tables and views.
  Finding a renamed table for a semantic model follows every page too.
- A catalog response larger than the 256 MiB streaming limit ends in a
  failed transfer instead of a complete-looking, cut-off response.
- Shutdown delivers queued audit webhook records, cancels requests still
  running when the 20-second window ends, and closes the Redis connection.
- Unknown HTTP methods share one `OTHER` label in the metrics, and model
  creation accepts at most 100 tables, as generation already did.
- When a session ends (idle timeout, sign-out, revoke), the browser drops all
  data loaded for it; the next person to sign in on that browser no longer
  sees the previous user's catalog for a moment. The sign-in page says the
  session ended.
- Leaving a semantic model with unsaved changes asks first, also for links
  inside the app (before, only closing the tab did).
- Removing a metric no longer puts its name into the next metric's editor
  (which then renamed that metric).
- The YAML "Changes" view compares with the saved file after a save, and
  "Copy YAML" never copies an empty document.
- After signing in again in another tab, an open tab renews its CSRF token
  and retries once instead of failing every change.
- Semantic search, model usage, the model index and the MCP tools report
  expired credentials or an unreachable cluster as errors instead of "no
  models". Models in every warehouse are found, not only the first 1000
  warehouses'. When one of several clusters fails, the others' results come
  back with `clusterErrors`.
- Configuration:
  - `stsDuration` below 15 minutes, which AIStor rejects (every sign-in then
    failed as "invalid credentials"), and negative limits are startup
    errors.
  - Only `${VAR}` is expanded, and `$$` is a literal `$`. A secret such as
    `pa$$word` used to lose its dollar signs.

### Other changes

- The UI is in the TrueNAS community catalog as **Iceberg Catalog UI**.
- Additional origins (`server.extraOrigins`) are reduced to
  `scheme://host[:port]`, so a trailing slash, a path or a default port no
  longer makes sign-in from that address fail. An origin that isn't an
  http(s) URL stops startup with its value. The public URL's default port is
  dropped the same way.

## [0.2.1] - 2026-11-22

Security update. No configuration changes.

- Go 1.26.11: net/http fix, GO-2026-6859.
- go-jose 4.1.9 and other minor Go module updates.
- Frontend build: jsdom 31 and minor updates. Tests: Playwright 1.65.
- Still pending upstream: the distroless base image's `tzdata` and
  `ca-certificates` updates (see 0.1.1).

### Other changes

- The TrueNAS YAML app (`deploy/truenas`) is configured with plain
  `AISTOR_UI_*` variables instead of an embedded YAML block. Existing
  installs keep working.
- The login page showed the version as `vv0.2.0` on release builds.

## [0.2.0] - 2026-11-05

### Configuration

- Every setting can be given as an environment variable, which overrides the
  file. The configuration file is optional when variables are used.
  - Names follow the YAML path: `server.publicUrl` is
    `AISTOR_UI_SERVER_PUBLIC_URL`.
  - The first cluster is `AISTOR_UI_CLUSTER_*` and the first session key is
    `AISTOR_UI_SESSION_KEY_*`.
  - Lists are comma separated, maps are `k=v` pairs, and durations use Go
    syntax.
- An unknown `AISTOR_UI_*` variable stops startup with its name. Variables
  that the configuration file references as `${VAR}` are exempt, so existing
  setups keep working.

## [0.1.1] - 2026-11-04

Security and accessibility update. No configuration changes.

### Security

- Go 1.26.10: crypto/x509 fix, GO-2026-6809.
- go-jose 4.1.8 (CVE-2026-116587) and chi 5.5.0 (CVE-2026-114437).
- Updated vite, vitest and undici in the frontend build.
- minimatch 11.0.4 in the lint toolchain (GHSA-g3hv-75wg-m249).
- Not yet fixed: the base image's `tzdata` and `ca-certificates` updates
  (Debian DLA-4792-1, DLA-4845-1, DLA-4854-1, DLA-4867-1). They will ship
  when the upstream distroless image includes them.

### Accessibility

- The account menu, catalog search and session revoke buttons have
  accessible names that include their visible text (WCAG 2.5.3, Label in
  Name). Voice-control users can activate them by saying what they see.

## [0.1.0] - 2026-10-09

First release.

### Catalog

- Browse and manage warehouses, namespaces, tables and views of an AIStor
  Tables (Apache Iceberg REST) catalog:
  - create, register, rename and drop;
  - evolve schemas, partitioning, sort orders and row keys;
  - maintenance, encryption and tags.
- Snapshots, branches and tags; time travel; snapshot expiry.
- Columns in the explorer tree and in table lists. A column detail panel shows:
  - the column's role (row key, partition field, sort key);
  - its schema history;
  - statistics from the data files' metrics: values, nulls, NaN, min, max and
    size on disk.
- A Files tab for any snapshot: partitions, data and delete files, and
  manifests, read from the table's manifests with the user's own credentials.
- Warehouse catalog configuration (GetConfig).
- Activity log, sessions page and catalog search.

### Semantic layer

- Apache Ossie semantic models:
  - built from catalog tables;
  - edited in the UI (datasets, relationships, metrics, YAML);
  - kept in sync with schema changes;
  - served to tools and agents through a read-only API and MCP.

### Security

- Sign-in with OIDC, LDAP or AIStor access keys, exchanged for per-user
  temporary credentials. The UI never holds a shared credential.
- Server-side encrypted sessions, CSRF protection, and re-authentication
  before destructive actions.
- A strict Content Security Policy, isolation headers (COOP, COEP, CORP) and
  rate limits.
- An audit log with optional signed webhook delivery.

### Deployment

- One non-root, distroless image for amd64 and arm64.
- Docker Compose, Kubernetes (Kustomize), Helm, and a TrueNAS app
  (Install via YAML).
- `server.tlsSelfSigned` creates and keeps a self-signed certificate.
- `session.keys[].generate` creates and keeps the session key.
- `-config env:NAME` reads the configuration from an environment variable.
- `-healthcheck auto` probes the server's own listener.
- Light, dark and system themes. WCAG 2.1 AA contrast is checked in CI.

[0.5.0]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.5.0
[0.4.0]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.4.0
[0.3.1]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.3.1
[0.3.0]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.3.0
[0.2.1]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.2.1
[0.2.0]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.2.0
[0.1.1]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.1.1
[0.1.0]: https://github.com/arturborycki/aistore-ui/releases/tag/v0.1.0
