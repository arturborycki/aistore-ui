# Loading data into tables — Design

Status: **Phases 1–3 implemented** (2026-12-07; off by default, `load.enabled`), including `variant`, `geometry` and `geography` columns, checked on the lab AIStor (§16). Written 2026-12-04 against UI v0.3.0. Where the implementation differs from this design, §14–§16 say so. · Scope: create a table from a file, and append a file's rows to an existing table, from the browser, as the signed-in user.

Facts marked **[verify]** come from documentation or memory, not from a test against AIStor, and must be confirmed in the Phase 0 spike (§11). The spike resolved those for Phase 1 (§13); the remaining ones concern Phase 2–3 types.

---

## 1. Goals and non-goals

### Goals
1. **Create a table from a file.** Pick a CSV or Parquet file; the UI infers a schema, shows a preview, lets the user fix names and types in the existing schema builder, creates the table and loads the rows.
2. **Append a file to an existing table.** Map file columns to table columns, check types, load, and show the new snapshot.
3. **Same security model as everything else** (DESIGN §1): every object write and every commit runs with the user's own STS credentials. No service account, and no AIStor credentials in the browser.
4. **Correct Iceberg.** Files written with field ids, column metrics, the table's partition spec, its location provider and, for v3 tables, row lineage, so Spark, Trino, DuckDB and PyIceberg read them like any other writer's.
5. **Bounded.** One load never takes more than a fixed amount of BFF memory, whatever the file size, and the process limits how many loads run at once.

### Non-goals
- SQL, transformations, joins or deduplication during the load.
- Upserts, deletes, `MERGE` or overwrite-by-filter (append only; a full "replace table contents" comes in Phase 2, §12).
- Streaming or scheduled ingestion, CDC, connectors to other databases.
- Very large loads. Anything beyond the configured limit (default 512 MiB) belongs in Spark, Trino or PyIceberg; the UI says so.

---

## 2. Decisions at a glance

| Question | Decision | Why |
|---|---|---|
| Where are files converted? | **In the BFF**, streaming | Keeps credentials server-side; the browser cannot be trusted to produce manifests and column metrics; no multi-MB WASM engine in the bundle (§5) |
| Upload shape | **One streaming `multipart/form-data` request**: a JSON plan part, then the file part | No job state, so the BFF stays stateless across replicas; cancel = abort the request |
| Iceberg write library | **apache/iceberg-go v0.8.0** (with arrow-go v18), chosen in the Phase 0 spike (§13) | Its writer runs over our own object I/O and catalog adapter, so every request uses the user's credentials; it costs only ~8 MiB more than arrow-go alone |
| Commit | Standard **`add-snapshot` + `set-snapshot-ref main`** through our existing catalog proxy, with `assert-ref-snapshot-id` and `assert-table-uuid` (what iceberg-go sends) | Same validated path as every other commit (the spike's bodies pass `validateCommit` unchanged); iceberg-go retries a conflict by rewriting only manifests |
| Create from file | **Create the table, then append** (Phase 1); staged create in one commit later | Reuses CreateTablePage and the existing create route; failure leaves an empty table the user can load again |
| Formats | Phase 1: **CSV** (optionally `.gz`) and **Parquet**. Phase 2: NDJSON. Later: Excel | Covers most hand-held data; Parquet keeps types exactly |
| Bad rows | Phase 1: **fail the whole load** and report the first errors with line numbers | No partial loads; a skip-and-report mode is Phase 2 (§12) |
| Off by default | `load.enabled: false` | New write surface with resource cost; operators opt in |

---

## 3. User flows

### 3.1 Create a table from a file
1. Namespace page → **New table** → **From a file**. The user picks a file (drag and drop or picker).
2. The browser sends a **sample** to `…/load/preview` (§9): the first 4 MiB for CSV, or only the Parquet footer for Parquet (the browser reads the last 8 bytes, then slices the footer with the File API, so a 400 MB Parquet file costs a few KB to preview).
3. The BFF returns the inferred schema, 50 preview rows (CSV), the row count (Parquet), and warnings ("column `amount`: 3 of 1000 sampled values are not numbers; typed as string").
4. The **schema builder** (the existing `SchemaEditor`, prefilled) lets the user rename, retype, mark required, and set partitioning and format version, exactly as in CreateTablePage today. CSV options sit above it: delimiter, quote, header row, null markers, date and timestamp formats, encoding (UTF-8 only in Phase 1).
5. **Create and load**: the browser creates the table (existing route), then streams the whole file to `…/t/{table}/data` (§9) with the final mapping. A progress bar shows bytes sent; the last step ("committing") follows.
6. Success opens the table on the **Preview** tab, with a toast giving rows loaded and the snapshot id. Failure keeps the (empty) table, shows the errors, and offers **Load again**.

### 3.2 Append a file to an existing table
1. Table page → **Load data…** (shown only when the table is a table, not a view, and the user's policy allows `UpdateTable`; permission is checked by AIStor at commit time anyway).
2. Same preview call. The **mapping step** matches file columns to table columns by name (case-insensitive), then lets the user change matches:
   - matched with a safe conversion (int → long, float → double, string → date with the chosen format) → ok;
   - table column with no file column → null if optional, **error** if required (AIStor does not support default values, so there is no `write-default` to fall back on);
   - file column with no table column → ignored, listed as such. Adding it to the table (schema evolution in the same commit) is Phase 2.
3. Load and result as in 3.1.

### 3.3 Add existing Parquet files (Phase 3)
For data that is already Parquet in a bucket the user can read: pick objects under a prefix, the BFF reads their footers (ranged GETs), checks the schema, **copies** them into the table's data location with server-side `CopyObject` (no rewrite) and commits them. Copying, rather than referencing files in place, keeps every data file under the table location, where maintenance, purge-on-drop and the Files tab expect them. Files without Iceberg field ids need the table property `schema.name-mapping.default`, which the commit sets when missing.

**Built (2026-12-07, feature `importParquet`):** table page → **Add Parquet files…** (`load/import.go`, `importschema.go`, `features/load/ImportParquetDialog.tsx`).
- **List** (`GET …/t/{table}/import/list?bucket=&prefix=&token=`): `ListObjectsV2` with delimiter `/`, one level, `*.parquet` only, at most 5 pages / 1 000 files per request (then a continuation token).
- **Check** (`POST …/import/check`, up to 100 keys): per object a `HEAD` and ranged GETs of the head and footer, read with the load's footer bounds (§8) and `If-Match` on the ETag. Columns are matched by Iceberg field id when every field has one, else by name through the table's name mapping (its property, or one derived from the current schema); files with ids on some fields only are refused. Types must be exactly what an Iceberg writer writes (e.g. `timestamptz` = `INT64 TIMESTAMP(MICROS, UTC)`, `string` = `BYTE_ARRAY STRING`, 3-level lists), plus the spec's promotions readers apply (int → long, float → double, decimal widened at the same scale); INT96, millisecond timestamps, unsigned ints and the like need **Load data**. A required table column must be required in the file. Columns the table does not have are refused (iceberg-go cannot build their metrics, and readers without ids may refuse unmapped columns), as are reserved metadata field ids and objects inside the table's own location. On a partitioned table each file must be one partition: iceberg-go infers identity/time/truncate values from the column bounds (min and max must map to one value), the source column must be all null or have no nulls, and for `bucket` the column must hold a single value.
- **v3 columns** (`variant`, `geometry`, `geography`; `importv3.go`, added 2026-12-07). A file fits when its columns are what an Iceberg v3 writer writes:
  - `geometry(crs)` / `geography(crs, algorithm)`: `BYTE_ARRAY` annotated `GEOMETRY` / `GEOGRAPHY`. The file's CRS must be what the BFF's own writer puts there for the column (iceberg-go → GeoArrow → pqarrow: none for `OGC:CRS84`, which also collapses `EPSG:4326`; `srid:<n>` and other identifiers as they are; for `projjson:<property>` the PROJJSON document of that table property) or the column's Iceberg CRS written as it is (Iceberg Java). No CRS and `OGC:CRS84` are the same; PROJJSON documents compare as parsed JSON (key order, spacing and number forms do not matter); `<authority>:<code>` identifiers compare with the authority in any case (`SRID:4326` = `srid:4326`) and the code exactly (so `EPSG:4326` in a file does not fit an `OGC:CRS84` column; the reverse is accepted on purpose, because iceberg-go writes `EPSG:4326` columns with no CRS). Refusals say what to do next: a CRS mismatch says values are not reprojected (reproject first, or use a table whose column has the file's CRS); `srid:4326`/`EPSG:4326` in a default-CRS column is explained as WGS 84 under a different identifier (use a `geometry(srid:4326)` column, or rewrite the file without a CRS if its coordinates are longitude, latitude); a geometry/geography swap or other edges name the table column to use. Variant layout problems cite the Parquet Variant (shredding) spec and end with one hint per file that Load data can rewrite it; logical types are printed as Parquet spells them (`BYTE_ARRAY GEOMETRY(crs=srid:4326)`). A file CRS `projjson:<key>` names an entry of the file's own key-value metadata (Parquet LogicalTypes.md): when the entry exists, its PROJJSON document must be the column's. When it does not, the file is accepted only if the CRS is the column's own `projjson:<table property>`, as Iceberg Java writes it (Iceberg readers resolve it from the table); otherwise it is refused. Geography edges must match (unset = spherical). Geometry ↔ geography is refused. An un-annotated `BYTE_ARRAY` is refused (readers do not read it as geometry; **Load data** reads WKB binary columns).
  - `variant`: a group annotated `VARIANT` (parquet-format VariantEncoding.md) with `required binary metadata` and `binary value`, fields in any order, nothing else. VariantEncoding.md: "The `value` field must be annotated as `required` for unshredded Variant values, or `optional` if parts of the value are shredded", so an optional `value` without `typed_value` is refused. Shredded files (VariantShredding.md) are checked strictly: with `typed_value` present, `value` must be optional (it may be omitted); `typed_value` is optional and is a primitive from the spec's "Shredded Value Types" table (boolean, signed INT 8/16/32/64, float, double, DECIMAL ≤ 9/18/38 digits on INT32/INT64/binary, DATE, TIME(MICROS, not UTC), TIMESTAMP(MICROS or NANOS), binary, STRING, UUID), an array (3-level `LIST` whose element is a required group of optional `value`/`typed_value`), or an object (a group without annotation of required groups of optional `value`/`typed_value`, recursively); every such group needs at least one of the two. Unsigned ints, INT96, millisecond times, JSON, maps, 2-level lists, extra or repeated fields are refused with their path. A group of `metadata`/`value` without the annotation is refused (readers do not read it as a variant). Field ids: the variant group carries the column's id; its inner fields carry none in Iceberg's writers, so they are neither counted for the all-or-none id rule nor matched to table fields.
  - **Metrics**: iceberg-go builds no geo null counts (Parquet's statistics of an unordered type are not read) or bounds from a footer, and no variant counts. The import completes them from the footer: geometry/geography null counts from the chunks' `null_count`; **geometry bounds** as the union of the chunks' `GeospatialStatistics` bounding boxes, serialized as the spec's x:y[:z][:m] single values (Appendix D; z NaN when only m is set, as iceberg-go writes them) — only when every chunk that holds a value has a finite box, with Z/M only when every chunk has them and all its geometry types carry them; otherwise no bounds. **No geography bounds** (as the writer: a vertex box can miss geodesic edges and the antimeridian). Variant: value and null counts and column size from the group's `metadata` leaf, **no bounds** (iceberg-go would derive variant bounds from a shredded file's `typed_value` statistics; bounds are optional and those of a foreign file are not relied on). Any bounds iceberg-go computed for these columns are dropped. The table's metrics modes apply, resolved as iceberg-go's statistics plan does (`write.metadata.metrics.column.<full name>`, else `write.metadata.metrics.default`, default `truncate(16)`): `none` keeps nothing for the column, `counts` keeps counts and size without bounds, `truncate(N)` and `full` keep geometry bounds; a geometry nested in a struct, list or map gets counts at most, as iceberg-go's writer gives it.
  - A table with a partition field on such a column is refused up front: the spec allows only `void` there, and iceberg-go cannot write a manifest whose partition holds a geometry/variant value type.
- **Import** (`POST …/import` with `schemaId` and `loadId`): checks again, then `CopyObject` (`X-Amz-Copy-Source-If-Match` the checked ETag, so a changed source is a 409) to `<data>/import/<load-id>/<name>.parquet`, verifies each copy's size, and commits one `append` built from the footers (iceberg-go `FileToDataFile`: counts, sizes, bounds; `sort_order_id` unset). Retries, replay by load id, v3 row ids, the commit validation, audit (`ImportParquetFiles`) and cleanup of the copies after a failure are those of a load. Sources are never modified. The commit validation now allows a name mapping up to 512 KiB (other property values stay at 2 KiB).
- **Permissions to confirm on the lab cluster:** listing needs `s3:ListBucket` on the source bucket, the check `s3:GetObject` on the objects; the copy needs `s3:GetObject` on the source and `PutTableData` (or `s3:PutObject`) on the warehouse, plus `UpdateTable` for the commit.

---

## 4. Formats and type mapping

### 4.1 CSV (Phase 1)
- RFC 4180 with options (delimiter `, ; \t |`, quote, escape, header yes/no, null markers default `""` and `\N`, trim spaces). UTF-8 only; a byte-order mark is skipped; invalid UTF-8 fails with the line number.
- **Inference** on the sample (up to 10 000 rows), per column, first match wins:

| Values in the sample | Iceberg type |
|---|---|
| all empty / null markers | `string` (`unknown` on v3 tables, with a warning that it must be retyped before data arrives) |
| `true/false` (any case), `t/f`, `yes/no` | `boolean` |
| integers within int64 | `long` (`int` only if the user chooses it) |
| decimals with a fixed scale ≤ 38 digits total | `decimal(p, s)`, p rounded up to the next of 9/18/38 |
| other numbers, `NaN`, `Infinity` | `double` |
| ISO dates | `date` |
| ISO date-times without offset | `timestamp` (`timestamp_ns` on v3 when any value has more than 6 fraction digits) |
| ISO date-times with `Z` or offset | `timestamptz` (`timestamptz_ns` likewise) |
| canonical UUIDs | `uuid` |
| anything else | `string` |

- Columns are always **optional** after inference; the user may mark them required.
- Decimal values are parsed exactly (big integers, never floats). A value that overflows the chosen precision is a row error, not a silent rounding.

### 4.2 Parquet (Phase 1)
- Types come from the Parquet schema (logical types: `DECIMAL`, `DATE`, `TIME`, `TIMESTAMP(isAdjustedToUTC, unit)`, `UUID`, `STRING`, lists, maps, structs). `TIMESTAMP(NANOS)` maps to `timestamp_ns`/`timestamptz_ns` on v3 tables and is refused on v1/v2 tables (the user can choose `timestamp`, which truncates to microseconds, with a warning).
- Parquet input is **rewritten** (read row group by row group, written as new files) in Phase 1, because the output needs Iceberg field ids, the table's partitioning, and our column metrics. Reading needs random access, so the BFF reads the file from a **staging object** (§6.1) with ranged GETs rather than from the request stream.
- Parquet `INT96` timestamps (old Spark/Impala) map to `timestamp` with a warning.

### 4.3 NDJSON (Phase 2)
One JSON object per line. Nested objects map to `struct`, arrays to `list`, mixed types fall back to `string`. On v3 tables the user may retype any column to **`variant`** (arrow-go v18 writes the Parquet Variant encoding; §4.4); inference never picks it.

### 4.4 v3 types
| Type | Loadable in | Notes |
|---|---|---|
| `timestamp_ns`, `timestamptz_ns` | Phase 1 (CSV, Parquet) | v3 tables only |
| `unknown` | — | Never written: a column must be retyped before it holds data |
| `variant` | Phase 3 (CSV, Excel, NDJSON, Parquet) | JSON text in CSV fields, Excel cells and Parquet string (or `JSON`-annotated) columns; any NDJSON value (strings stay strings); Parquet `VARIANT` columns, copied value by value. Written unshredded with the Parquet `VARIANT` logical type, no bounds; or shredded on request (`shredVariants`), with bounds for the typed fields (§16) |
| `geometry`, `geography` | Phase 3 (CSV, Excel, NDJSON, Parquet) | WKT (an EWKT `SRID=n;` prefix is dropped), hexadecimal WKB or PostGIS EWKB, GeoJSON geometry objects (NDJSON objects or text), WKB bytes in Parquet binary columns, and Parquet `GEOMETRY`/`GEOGRAPHY` columns with the same CRS (and edges). Written as ISO WKB with the Parquet `GEOMETRY`/`GEOGRAPHY` logical type carrying the column's CRS and edge algorithm; `geometry` files get bounding-box bounds, `geography` files none (§16) |

### 4.5 Excel (Phase 3, implemented 2026-12-07)
Format `xlsx` (`source/xlsx_*.go`, `infer_xlsx.go`): one worksheet, the first in tab order or the one named in `xlsx.sheet`; the preview lists the sheets (`sheets`, `sheet`) and the UI offers a choice when there are several. `.xls` (binary) and password-protected workbooks (both OLE files) are refused with that reason, in the browser and the server.
- **Library: none.** The workbook is read with the standard library (`archive/zip` for the directory, `compress/flate` and `encoding/xml` for the parts). excelize (BSD-3-Clause, well maintained) was checked and rejected for reading: `OpenReader` calls `io.ReadAll` on the upload and unzips every part up front, spilling parts over 16 MiB to temp files, which fits neither the memory budget (§5) nor the read-only container. It is used in tests only, to write workbooks. Binary size: +0.2 MiB.
- **Random access**: a zip's directory is at its end, so the upload is staged and read back with ranged GETs, as for Parquet (§6.1 step 4, `_staging/<load-id>.xlsx`). The sheet is inflated and parsed as a stream, row by row.
- **Preview**: a workbook up to 16 MiB is sent whole. A larger one is sent as byte ranges (`PreviewOptions.ranges`): the browser reads the zip directory from the file's end, then sends the first KiB, the directory, the relationships, workbook and styles parts whole, and the start of the shared strings and of every worksheet, 16 MiB in all. The server reads it through a sparse reader and stops quietly where the sample ends (a shared string or row past it); no second request, no staging for a preview.
- **Rows and columns**: the first row holding a value is the header (`xlsx.header: false` names columns `col_1`…); rows without values are skipped; a value right of the header's last column is a row error, like a CSV line with too many fields. Row errors carry the sheet's row number as `line` and `row`.
- **Cells**: numbers; numbers whose cell format is a date or time (built-in formats 14–22, 45, 47, East Asian 27–36 and 50–58, and custom codes with y/d/h/s or month/minute m outside quotes and brackets; `[h]` elapsed times stay numbers) become ISO dates, timestamps (fraction rounded to milliseconds) or times of day, in the workbook's 1900 or 1904 system; 1900-02-29, which Excel's 1900 system counts but which never existed, is a row error. Shared, inline and rich strings (phonetic runs dropped, `_xHHHH_` escapes decoded), booleans, ISO `t="d"` cells. Formulas give their cached result and are never evaluated; one without a saved result is null (the preview warns). Error cells (`#N/A`, `#DIV/0!`…) are row errors (skippable), or null with `xlsx.errorsAsNull`; the preview warns either way. An empty string is null. A merged range keeps its value in its top-left cell; the others are empty. Hidden rows and columns are loaded.
- **Inference** follows §4.1 on the cells' text: numbers are written at Excel's 15 significant digits (0.1+0.2 reads 0.3, as Excel shows it), so whole numbers infer `long` and others `decimal` or `double` by the CSV rule; date cells infer `date`, or `timestamp` when any has a time; text cells go through the CSV string rules. Loading a number into a `double`/`float` column uses the stored binary value; into text, `long` and `decimal` columns its 15-digit text.
- **Untrusted input (§8)**: before `archive/zip` parses the directory, the end record's entry count (≤ 10 000) and directory size (≤ 16 MiB) are checked, zip64 included. Before a part is inflated its declared size is checked against its cap (64 MiB for workbook, relationships and styles) and against the total inflate cap (`load.maxBytes × 10`, at most 4 GiB, as for gzip); while inflating, a part may not exceed its declared size and must match its CRC. In the sheet and the shared strings a value is at most 1 MiB and a tag 1 MiB + 64 KiB; elements nest at most 64 deep; `encoding/xml` expands no entities. The shared strings table keeps at most 128 MiB of text and 8 M strings (a preview 32 MiB, then stops). Nothing is allocated from a size the file claims (`<dimension>`, `count`, row and column numbers); the header may have at most `load.maxColumns` columns and the grid is Excel's (16 384 × 1 048 576). Only stored and deflated parts are read; encrypted parts are refused. A fuzz test covers the container, the parts and the reader.

---

## 5. Where the conversion happens

### Decision: in the BFF, streaming

```
Browser ──multipart (plan JSON, file bytes)──▶ BFF handler
                                               │ parse CSV / read Parquet in row batches
                                               │ convert to Arrow record batches (bounded)
                                               │ partition fanout → rolling Parquet writers
                                               │ S3 multipart upload per data file (user's creds)
                                               │ manifest (Avro) + manifest list
                                               └▶ CommitTable (add-snapshot + set-snapshot-ref)
```

### Alternatives considered
- **In the browser (DuckDB-WASM or a JS Parquet writer), uploading with presigned URLs.** Rejected:
  - the browser would need write access to object storage, so either presigned URLs (bearer secrets in the browser, against DESIGN §1 goal 2) or vended credentials;
  - manifests and column metrics would come from the client. A bug or a hostile client could commit wrong statistics, which makes engines skip data. The BFF would have to re-read every file to check them;
  - DuckDB-WASM adds tens of MB to the bundle;
  - browser memory is the limit for large files.
- **Spool the upload to local disk, then convert.** Rejected for Phase 1: the container runs `read_only` (TrueNAS and Kubernetes manifests), and a disk spool needs a volume and quota per replica. Streaming needs neither.
- **Stage the whole upload as one object, then convert in a second request.** Used only for Parquet input (random access needed, §6.1), not for CSV.

### Memory budget
Measured in the spike (§13):
- iceberg-go's partitioned writer keeps **one open file per partition until the load ends** (no least-recently-used closing), and each open file holds a zstd encoder per column and one multipart part. Memory therefore grows with partitions × columns, not with file size.
- The loader sets, **in memory only** (never committed): `write.parquet.row-group-limit` 65 536 rows, `write.parquet.compression-level` 1 when the codec is zstd, and 5 MiB multipart parts. The process sets a Go memory limit (`GOMEMLIMIT`).
- With these, an 8M-row high-entropy CSV (664 MiB) peaked at ~150 MiB heap unpartitioned and ~225 MiB heap / ~400 MiB RSS with 11 partitions.
- A load stops with a clear error past `load.maxPartitions` (default 32) distinct partitions, counted while reading.
- A process-wide semaphore (`load.concurrency`) bounds the total, like `decodeSlots` in `inspect`. A load that cannot get a slot gets `429 LoadBusy`, not a queue. Default **2**, as decided (§12). Two partitioned loads take ~800 MiB RSS, which does not leave room in TrueNAS's 1 GiB limit, so the TrueNAS YAML raises the limit to 2 GiB when loading is turned on.

---

## 6. Write path

### 6.1 Steps
1. **Load the table** with the user's credentials (`GetTable`), keep `metadata` (schema, spec, sort order, properties, `format-version`, `next-row-id`, current `main` snapshot).
2. **Validate the plan** against it: the plan carries `schema-id`; a mismatch means someone evolved the table since the preview → `409`, the browser reloads the mapping.
3. **Data location**: `write.data.path` if set, else `<location>/data`. When `write.object-storage.enabled` is true, use Iceberg's hashed object-storage layout. Every key must be under the table location (the same `under()` check `inspect` uses for reads). File names: `<partition path>/<load-id>-<n>.parquet`, with `load-id` a random UUID, so files from one load are recognisable.
4. **Parquet input only**: upload the file as `<data>/_staging/<load-id>.parquet` (S3 multipart), then read it back with ranged GETs. The staging object is deleted (or left to unreferenced-file removal, §7) after the commit.
5. **Write data files**: Parquet v2 pages, `zstd` unless `write.parquet.compression-codec` says otherwise, Iceberg **field ids** in the Parquet schema, rolling to a new file at `write.target-file-size-bytes` (Iceberg default 512 MiB). Each file is one **S3 multipart upload** with 5 MiB parts (§13). `aistor.Client.DoObject` takes the body as `[]byte` and hashes it for SigV4, so parts stay in memory one at a time, which fits the memory budget. Bucket default encryption applies; the BFF never sets encryption headers itself.
6. **Metrics** per file: record count, file size, and per column value counts, null counts, NaN counts, lower/upper bounds, honouring `write.metadata.metrics.default` / `write.metadata.metrics.column.*` (Iceberg default `truncate(16)`).
7. **Partitioning**: rows are routed by the table's default spec. Phase 1 supports identity and the time transforms (`year`, `month`, `day`, `hour`); `bucket` and `truncate` in Phase 2. Sort order is not applied in Phase 1; files are written with sort order id 0 (unsorted), which the spec allows.
8. **Manifest**: one Avro manifest for the added files (status ADDED), written under `<location>/metadata/`. Then a **manifest list** with the previous snapshot's manifests plus the new one.
9. **v3 row lineage**: the snapshot carries `first-row-id` = the table's `next-row-id` and `added-rows` = rows written; the new manifest list entry gets `first_row_id`; data files leave `first_row_id` null so they inherit it. iceberg-go does this, and recomputes it when it retries a conflict (§13). AIStor checks it like the Java catalog: a missing `first-row-id`, or one behind `next-row-id`, is refused; one ahead is accepted (§13).
10. **Commit** through `catalog.Deps.Upstream` (the same credentials, refresh and audit path as the proxy):
    - requirements: `assert-table-uuid`, `assert-current-schema-id`, `assert-default-spec-id`, `assert-ref-snapshot-id` (main, previous id or null);
    - updates: `add-snapshot` (operation `append`, summary with `added-data-files`, `added-records`, `added-files-size`, and `aistor-ui.load-id`), `set-snapshot-ref` main.
    - The body goes through `validateCommit` like any browser commit.

AIStor's documentation also lists an `append` update (`{"action": "append", "manifest-list": "s3://…"}`). On the lab cluster every form of it we tried was refused with `400 The request contains invalid arguments` (§13). The design uses the standard actions, which work, and the same code works against any Iceberg REST catalog.

### 6.2 Library choice (Phase 0 spike)
`backend/go.mod` has **no Arrow, Parquet or Iceberg library today**; it has `iskorotkov/avro` (manifest reading in `inspect`).

- **iceberg-go** (Apache) has `Transaction.AppendTable` for Arrow data, a rolling data writer and a fanout partition writer, and the 0.5.0 release notes claim full v3 metadata support (spike: v0.8.0 writes v3 snapshots with row lineage, §13). We would use its **writer pieces**, not its REST catalog client or its `io` layer:
  - our commit must go through the BFF's catalog proxy and per-user STS;
  - object I/O must use `DoObject` with the user's credentials.
  The spike checks whether iceberg-go lets us supply both: a custom `io.IO` and a catalog adapter whose `CommitTable` calls our client. If it does not, it is not worth forking.
- **Fallback**: arrow-go's `pqarrow` writer for data files, plus our own manifest and manifest list writer using the Avro library we already have. `inspect` already decodes these files, so it can verify them in tests. This is perhaps 600–900 lines of Go, but every line is under our control.
- Either way, arrow-go adds noticeably to the binary size (measured: 26.9 → 54.6 MiB with iceberg-go, §13); the image is distroless, so only size matters, not new system packages.

---

## 7. Failure handling

| Failure | Behaviour |
|---|---|
| Bad row (parse error, overflow, null in a required column) | Stop reading, abort open multipart uploads, no commit. Report the first 20 errors with line/row numbers. Phase 2 adds "skip bad rows (up to N) and report them" |
| Client cancels / connection drops | Request context ends → abort multipart uploads, no commit |
| Commit conflict (`409`, main moved) | Reload metadata. If schema id and spec id are unchanged, rebuild **only the manifest list and snapshot** (data files and the new manifest stay valid; on v3 the new `first-row-id` goes into the manifest list) and retry, up to 3 times with jitter. If the schema or spec changed → fail with "the table changed during the load; load again" |
| Commit response lost (timeout, 5xx after send) | Reload the table and look for a snapshot whose summary has our `aistor-ui.load-id`. Found → success. Not found → treat as conflict (above). This makes the commit idempotent per load. AIStor also answers `500 CommitFailedException "Unable to commit to table"` when it rejects a commit as invalid (for example a bad `first-row-id`, §13), so a 500 is never reported as a definite failure before this check |
| Credentials expire mid-load | `Upstream` refreshes STS as for any request; if re-authentication is needed the load fails before commit |
| Partial files after a failure | Completed data files, manifests and the staging object are not referenced by any snapshot. The BFF tries `DeleteObject` with the user's credentials. AIStor advertises `s3.delete-enabled=false` in `/config`, and a user with only the load policy (§8) gets `403` on delete (checked on the lab cluster), so this usually fails. **Unreferenced file removal** (maintenance) then removes them after its configured age; dropping the table with purge also removes them. The failure message says so |

No retry ever rewrites data: only manifests, the manifest list and the commit are redone.

---

## 8. Security

- **Authorization stays with AIStor.** Object PUTs and the commit use the user's STS credentials. The permissions a load needs, found on the lab cluster by starting from `GetTable` + `UpdateTable` and adding one action per refusal (§13):

  | Action | For |
  |---|---|
  | `s3tables:GetTable` | loading the table metadata |
  | `s3tables:PutTableData` | data files, manifests, manifest list; single PUT and multipart |
  | `s3tables:GetTableData` | reading the previous snapshot's manifest list and manifests |
  | `s3tables:UpdateTable` | the commit |
  | `s3tables:CreateTable` | create-from-file only |

  ```json
  {
    "Version": "2012-10-17",
    "Statement": [
      { "Effect": "Allow",
        "Action": ["s3tables:GetTable", "s3tables:GetTableData", "s3tables:PutTableData",
                   "s3tables:UpdateTable", "s3tables:CreateTable"],
        "Resource": ["arn:aws:s3tables:::bucket/<warehouse>", "arn:aws:s3tables:::bucket/<warehouse>/*"] }
    ]
  }
  ```

  Policies name tables by UUID (`bucket/<warehouse>/table/<uuid>`), not by name. Browsing to the table in the UI needs the usual list and read actions as well (`ListWarehouses`, `ListNamespaces`, `ListTables`, …; AIStor's built-in `tablesReadWrite` has all of them).

  **Plain bucket permissions also reach table data.** `s3:PutObject` + `s3:GetObject` on `arn:aws:s3:::<warehouse>/*`, together with `GetTable` + `UpdateTable`, is enough to load as well. So a user with a broad bucket policy (such as `readwrite`) on the warehouse bucket can load into any table they can update. Restrict loads with `s3tables:UpdateTable`, not with the object actions.
  The UI computes nothing about permissions; it reports AIStor's 403 with the operation that failed.
- **Same request protections as other writes:** session cookie, the CSRF header and Origin check (`Server.csrf`), and the per-user API rate limiter, plus a dedicated per-user limit (1 concurrent load, 30 loads/hour by default).
- **Size limits.** The data route does not use `limits.maxBodyBytes` (2 MiB). It applies its own `load.maxBytes` with `http.MaxBytesReader`; the plan part is capped at 64 KiB and the preview sample at 4 MiB (CSV) or 16 MiB (Parquet footer).
- **Timeouts.** The server's `ReadTimeout` (60 s) and `WriteTimeout` (120 s) would kill a long upload. The handler extends deadlines per chunk with `http.ResponseController` (idle read timeout 60 s, overall `load.timeout` 30 min).
- **Content checks.** The format comes from the plan, never from the file name or `Content-Type`:
  - Parquet must start and end with `PAR1`, and its footer length must be smaller than the file;
  - CSV must be valid UTF-8 without NUL bytes;
  - the cap on columns (`load.maxColumns`, 1 000) and on field size (1 MiB) applies before allocation.
- **Compressed input.** Only gzip, detected by magic bytes. Decompressed bytes are counted against `load.maxBytes × 10` and an absolute 4 GiB, so a gzip bomb fails early. No zip or tar archives.
- **Parquet input is untrusted.** Footer sizes, row group counts, page sizes and dictionary sizes are bounded before allocation, like the Avro limits in `inspect`. Nested depth is capped at 32.
- **No path control from the client.** Object keys are built by the BFF from the table location and a random load id. The client never sends a key or a location.
- **Audit.** One record per load: operation `LoadTableData` (or `CreateTableFromFile`), the table ARN, format, bytes in, rows, files written, snapshot id, outcome and error. Plus the normal access log line with the user. File contents are never logged.
- **Precision.** Decimals are exact; timestamps are never rounded silently. Truncating `TIMESTAMP(NANOS)` to microseconds needs an explicit choice and produces a warning.

---

## 9. BFF API

| Method | Path | Body | Result |
|---|---|---|---|
| POST | `/api/v1/clusters/{c}/wh/{wh}/ns/{ns}/load/preview` | `multipart`: `options` (JSON: format, CSV options, target table if appending, file size), `sample` (bytes) | Inferred schema (Iceberg JSON), preview rows, row count when known, warnings; for appends, the proposed mapping and its problems |
| POST | `/api/v1/clusters/{c}/wh/{wh}/ns/{ns}/t/{table}/data` | `multipart`: `plan` (JSON: format, options, `schema-id`, column mapping, load id), then `file` (streamed) | `{snapshotId, rows, dataFiles, bytesRead, bytesWritten, warnings}` |

- The `file` part must come after `plan`. The Go handler reads parts in order with `mime/multipart.Reader` and never buffers the file.
- Errors use the usual `apierr` shape. Row errors return `422 LoadRejected` with a list of `{line, column, message}`.
- **Progress.** The browser uses `XMLHttpRequest` for upload progress, since `fetch` has no upload progress events. Conversion happens as bytes arrive, so bytes sent ≈ work done. After the last byte the UI shows "Writing metadata and committing…" until the response arrives.
- **Cancellation.** `xhr.abort()` ends the request context (§7). Navigating away triggers the existing unsaved-changes guard while a load is running.
- Feature discovery: `/api/v1/me` (or the cluster capabilities call) reports `load: {enabled, maxBytes, formats}` so the UI hides the entry points when loading is off.

Configuration (`load.*`, all also `AISTOR_UI_LOAD_*`):

| Setting | Default | Meaning |
|---|---|---|
| `load.enabled` | `false` | Turns the feature on |
| `load.maxBytes` | `512MiB` | Largest upload (compressed size) |
| `load.concurrency` | `2` | Loads running at once per process |
| `load.perUserPerHour` | `30` | Rate limit per user |
| `load.timeout` | `30m` | Whole request |
| `load.maxColumns` | `1000` | Columns in a file |

---

## 10. Testing

- **Unit:**
  - CSV inference and parsing, table-driven, including every row of §4.1, quoting edge cases, BOM, CRLF, invalid UTF-8 and decimal overflow;
  - type coercion matrix (file type × table type × format version);
  - Parquet logical type mapping, including NANOS on v2 vs v3 and INT96;
  - partition routing for each supported transform;
  - fuzz tests for the CSV reader and the Parquet footer checks.
- **Round trip:** write data files and manifests, then read them back with arrow-go (data) and with `inspect` (manifests, metrics and partitions). `inspect` already turns the same Avro into the Files and Partitions tabs.
- **Commit:** the generated commit body passes `validateCommit`. Conflict retry, and lost-response detection through `aistor-ui.load-id`, run against `aistortest`.
- **`aistortest` fake:** it has S3 multipart upload (create, upload part, complete, abort), ranged reads and `add-snapshot` with v3 row-lineage checks (added for the spike). Tests check that an aborted load leaves no completed objects other than those listed in the failure report.
- **Limits:** oversize body, gzip bomb, too many columns, slow client (idle timeout), cancel mid-stream, concurrency slot exhaustion (`429`).
- **e2e (Playwright):** against the lab cluster, only with `uitest_*` tables in `edw1.scratch`:
  - create `uitest_load_csv` from a fixture CSV, check the Preview tab and the snapshot summary, append a second file, check the row count, drop the table;
  - the same for a Parquet fixture;
  - a CSV with a bad row is rejected and leaves the table unchanged.
- **Manual interoperability:** read the loaded tables with Spark or PyIceberg and DuckDB once per release.

---

## 11. Delivery plan

| Phase | Content | Exit criteria |
|---|---|---|
| **0. Spike** (2–3 days) | iceberg-go writer pieces with our `io` and commit adapter vs arrow-go + own manifests; binary size and memory per load; on the lab cluster, one append each to a v2 and a v3 table, checking object-write permissions and v3 `first-row-id` handling; check AIStor's `append` update | A written choice of library, measured numbers, and the [verify] items in this document resolved |
| **1. MVP** | CSV (+gzip) and Parquet (rewritten); append; create-from-file (create, then append); preview and mapping UI; unpartitioned, identity and time-transform partitions; limits, audit, `load.enabled` flag; ≤ 512 MiB | e2e green; reading back with Spark/PyIceberg works |
| **2.** ✅ | NDJSON; `bucket`/`truncate` partitions; sort order; add new file columns to the table in the same commit; skip-bad-rows mode with a report; replace table contents (type-the-name confirmation); staged create (create and load in one commit) | Done 2026-12-07 (§15) |
| **3.** | Add existing Parquet files (copy + commit); v3 `variant`, `geometry`, `geography`; Excel (`.xlsx`, first sheet) | Done 2026-12-07 (§3.3, §4.4, §4.5, §16); the v3 types still need the AIStor check in §16 |

---

## 12. Decisions (product owner, 2026-12-05)

The product owner accepted the proposals in this document:

1. **Sizes and formats.** 512 MiB default limit; CSV (+gzip) and Parquet first. Excel stays in Phase 3.
2. **Who may load data.** Anyone whose AIStor policy allows the writes, as for every other action in the UI. No UI-side allow-list.
3. **Replace contents.** Yes, but not in the MVP: a "replace table contents" (overwrite snapshot) comes in Phase 2, behind the type-the-name confirmation used for drops. Phase 1 is append only.
4. **Bad rows.** Fail the whole load by default. Skip-and-report is a Phase 2 option.
5. **Memory on TrueNAS.** Keep `load.concurrency: 2` within the app's 1 GiB limit. The spike measures memory per load; if two loads do not fit, the YAML raises the limit when loading is on. *(Spike: they do not fit; the YAML raises it to 2 GiB, §5.)*
6. **Permissions.** Still to be found in the Phase 0 spike on the lab cluster (only `uitest_*` tables in the scratch namespace). The result goes into policy examples like `docs/SERVING.md`. *(Spike: §8 lists them; the user docs get the policy example in Phase 1.)*
7. **Dependencies.** A larger binary is acceptable, so arrow-go (and iceberg-go if the spike passes) may be used.

## 13. Phase 0 spike results (2026-12-06)

Code: `backend/cmd/loadspike` on the branch `claude/load-spike` (not merged). It appends a CSV or Parquet file with iceberg-go's writer, sending every object and catalog request through `aistor.Client` with one user's STS credentials (`table.CatalogIO` and `io.WriteFileIO` adapters, ~450 lines).

**Run against the local test server** (extended with multipart upload, ranged reads and `add-snapshot`):

| Check | Result |
|---|---|
| v2 append, unpartitioned; second append | OK. 1 data file + manifest + manifest list per load; commit = `add-snapshot` + `set-snapshot-ref` with `assert-ref-snapshot-id` + `assert-table-uuid` |
| v3 append, `month(ts)` partitions, two loads | OK. `first-row-id` 0 then 10 000, `next-row-id` 20 000; 11 files per load |
| Read back with PyIceberg 0.12 / PyArrow 26 | Row counts, nulls, quoted commas, Iceberg field ids 1–6 in every file, bounds for every column, partition values and filtered scans all correct |
| BFF validation | The commit bodies pass `validateCommit` unchanged |
| Four concurrent appends to one table | All committed; conflicts retried by rewriting manifests only; row ids contiguous (0, 10, 300 010, 600 010, 900 010) |
| Parquet input without field ids | Columns matched by name, rewritten with field ids, partitioned |
| Bad value in row 250 001 | The load fails and leaves no objects. The error names neither line nor column, so Phase 1 needs its own CSV-to-Arrow reader for row-level errors |

**Measurements** (Apple M-series, local test server):

| Load | CSV | Time | Peak heap | Max RSS |
|---|---|---|---|---|
| 8M rows, unpartitioned, loader settings (§5 Memory budget) | 664 MiB | 5.3 s | 147 MiB | 226 MiB |
| 8M rows, 11 partitions, loader settings | 664 MiB | 5.6 s | 225 MiB | 399 MiB |
| 8M rows, 11 partitions, iceberg-go defaults | 664 MiB | 12.9 s | 407 MiB | 522 MiB |

Binary (`linux/amd64`, `-s -w`): 26.9 MiB today; **54.6 MiB** with iceberg-go's writer; 46.9 MiB with arrow-go alone. The fallback (own manifest writer) would save only ~8 MiB, so iceberg-go is chosen.

**Bug found:** `aistor.Client` signed object keys with the double URI encoding AWS uses for non-S3 services. S3 (and AIStor) sign the path as sent, so a key such as `data/ts_month=2026-05/…` would be refused. Partitioned data files always have such keys; today's reads never did. Fixed in this change, with a test, and the test server now checks S3 signatures the S3 way.

### Lab cluster results (2026-12-07)

Run against AIStor on the lab cluster, on `uitest_*` tables in `edw1.scratch` only; all were dropped (with purge) afterwards and left no objects behind.

| Check | Result |
|---|---|
| v2 append, then appends as the limited user | OK. Read back with PyIceberg: row counts, nulls, quoted commas, field ids, filtered scans correct |
| v3, two appends | OK. `first-row-id` 0 then 10 000, `next-row-id` 20 000 |
| `month(ts)` partitions, 11 files per load | OK. Keys with `=` are accepted, so the signing fix holds against AIStor |
| Multipart: 4M rows, one ~78 MiB data file in 5 parts | OK, 4.4 s, as the limited user |
| Create-from-file (v3) as the limited user | OK with `CreateTable` added |
| `first-row-id` validation | Hand-made `add-snapshot` commits on a v3 table with `next-row-id` 30 000: equal → accepted; 5 (behind) → `500 CommitFailedException "Unable to commit to table"`; missing → the same 500; 45 000 (ahead) → accepted, and `next-row-id` becomes old + `added-rows` (40 000), as in the Java catalog. The validation error is a generic 500, which §7 handles |
| AIStor `append` update | `{"action": "append", "manifest-list": …}` with an existing manifest list, a fresh copy of one, with and without `identifier` and requirements: always `400 The request contains invalid arguments`, nothing in the server log. Not usable; not needed |
| Permissions | Found by starting from `GetTable` + `UpdateTable` and adding one action per refusal: data PUT → `PutTableData`; reading the parent manifest list → `GetTableData`; creating → `CreateTable`. Plain `s3:PutObject` + `s3:GetObject` on the warehouse bucket also work instead of the two data actions. Deleting an object → 403 with this policy. Result in §8 |

## 14. Phase 1 implementation (2026-12-07)

Code: `backend/internal/load/source` (CSV and Parquet to Arrow), `backend/internal/load` (routes, writer, commit), `frontend/src/features/load` and `frontend/src/lib/load.ts`. Off unless `load.enabled` is true.

**Differences from the design above:**
- **Retries are the loader's, not iceberg-go's.** iceberg-go v0.8.0's `AddDataFiles` refuses v3 data files without an explicit `first_row_id`, so the loader turns iceberg-go's commit retries off and, on each attempt, numbers rows from the table's current `next-row-id`. Data files carry explicit row ids instead of inheriting them from the manifest, which the spec allows. iceberg-go has no setter for that field, so it is set by reflection, guarded and checked (an iceberg-go upgrade that renames the field fails loads with a clear error, never with wrong ids).
- **Commit requirements** also include `assert-current-schema-id` and `assert-default-spec-id`, as §6.1 lists; every commit body passes `catalog.ValidateTableCommit`.
- **A repeated load id** (a browser retry after a lost response) is answered from the existing snapshot (`replayed: true`); nothing is loaded twice.
- **Limits** (`load.concurrency`, one load per user, `load.perUserPerHour`) are per process, not shared between replicas.
- **Tables the loader refuses (422):** `bucket`/`truncate` partitions (Phase 2), a write format other than Parquet, and `write.data.path` outside the table location.
- **Row errors:** after the first bad value the reader finishes the current batch (or 20 errors), then stops; it does not scan the rest of the file.
- **Null markers:** absent means `""` and `\N`; an empty list means none, so an empty field is `""` in a string column and an error elsewhere. A quoted `""` is never null.
- **Nanosecond timestamps into `timestamp` on v1/v2** are truncated to microseconds with a warning at preview time, as §4.2 allows; there is no "refuse instead" option yet.
- **The plan carries the preview's `fileSchema`**, so the server checks types before reading; mapping problems found then are a 422 with `details.problems`.

**Checked against the lab cluster** as a user with only the §8 policy, through the UI server's API: preview and create of a v3 table partitioned by `month(ordered_at)`, a 20 000-row CSV (10 data files, one per month), a 5 000-row Parquet append through the staging object, and a bad row rejected with its line and column. Read back with PyIceberg: 25 000 rows, the amount total equal to the source files', UTF-8 and quoted commas intact, `first-row-id` 0 then 20 000, `next-row-id` 25 000. The staging object could not be deleted by that user, which the result reports as a warning (§7).

**Through the browser** (`make e2e-live-load`, `e2e/live/load.spec.ts`, 2026-12-07, v0.4.0) as the same kind of user: create a v3 table partitioned by `month(ordered_at)` from a CSV, append a file whose header differs in case and has an extra column, and a bad value rejected with line and column while the table keeps its 5 rows. Browsing to the namespace needed `ListWarehouses`, `GetWarehouse`, `ListNamespaces`, `GetNamespace` and `ListTables` as well; without `GetNamespace` AIStor answers **404**, not 403, so the UI now says that "not found" can also mean no access.

## 15. Phase 2 implementation (2026-12-07)

All Phase 2 items, each listed in `Capabilities.Features` so the UI shows only what the server supports: `skipBadRows`, `bucketTruncate`, `sortOrder`, `replace`, `addColumns`, `createAndLoad`; `formats` gains `ndjson`.

- **NDJSON** (`source/ndjson*.go`): strict JSON per line, keys in first-seen order, the §4.3 type rules reusing the CSV number and string inference. JSON strings such as `"123"` stay strings; integers beyond int64 become `decimal(38,0)`; a key whose values are null everywhere becomes `unknown` on v3 only at the top level. Nested objects and arrays may also load into a `string` column as JSON text. ISO 8601 only (the CSV date options do not apply).
- **Skip bad rows** (`Plan.skipBadRows`, `maxSkippedRows`, default 1000): a value that does not convert, a null in a required field, a CSV line with the wrong number of fields and an NDJSON line that is not a JSON object are skipped and reported (count, first 20 reasons, snapshot summary `aistor-ui.skipped-rows`). One more than the limit fails the load. Quoting errors, invalid UTF-8, limits and Parquet page errors still fail it.
- **`bucket` and `truncate` partitions**: iceberg-go v0.8.0's transforms match the spec's Appendix B vectors for every type the spec allows (tested); other transform/type pairs stay 422.
- **Sort order**: the loader sorts up to 32 MiB of Arrow data at a time (about 2 × 32 MiB extra memory per load, nothing for unsorted tables) and sets `sort_order_id` on a data file only when the whole file was sorted in one window and the order is exactly reproducible (identity fields, a monotonic transform last). Larger files are sorted block by block without the claim. iceberg-go v0.8.0 already sorted each incoming batch in Phase 1.
- **Replace contents** (`Plan.mode: "replace"`, `confirmTable`): one `overwrite` snapshot that removes every live data and delete file of `main` and adds the new files. After a 409 the removal is planned again from the new head (replace means replace whatever is current). The removed files stay in storage until snapshot expiry.
- **Add columns** (`Plan.addColumns`): new optional top-level columns, ids from `last-column-id + 1`, in one commit with the data (`add-schema`, `set-current-schema`, `add-snapshot`; requirements `assert-current-schema-id`, `assert-last-assigned-field-id`, `assert-ref-snapshot-id`). The data files are written with the evolved schema. Names `^[A-Za-z_][A-Za-z0-9_]*$`, not an existing column (any case); a file column the mapping already reads cannot also be added.
- **Create and load** (`POST …/ns/{ns}/load/create`): a staged create (`stage-create: true`), data written under the location AIStor assigned, then one commit with `[assert-create]` and the creating updates plus `add-snapshot`. `catalog.ValidateStagedCreateCommit` accepts `assign-uuid` and `set-location` only for this commit and only with exactly the values AIStor returned; the browser's own commit route still refuses them. If the load fails nothing is committed and no table appears; an existing table is 409 `AlreadyExists`; a retry of a committed load id replays.

**Checked on the lab cluster** (as the limited user of §8 plus browse permissions, through the UI server's API): create-and-load of a 20 000-row CSV into a v3 table partitioned by month (AIStor accepts the staged-create commit, including `assign-uuid` and `set-location`); an append that adds a `channel` column and skips 2 bad rows (one commit, schema 1); replace (one `overwrite` snapshot removing 20 098 rows in 11 files and adding 3; `next-row-id` 20 101); create-and-load onto an existing table refused with 409; NDJSON create-and-load into a v3 table with `bucket[4]` + `truncate[2]` partitions and a sort order (4 999 rows, 1 non-JSON line skipped, 16 files, every file sorted and marked `sort_order_id` 1). Read back with PyIceberg. Tables dropped afterwards.

**Bug found during integration:** the NDJSON reader numbered its mapping-check schema 1..n while keeping the table's nested types, so a struct column's child ids could collide and the request panicked (create-and-load of NDJSON with a struct column). Fixed with a regression test.

## 16. Phase 3 implementation (2026-12-07)

- **Add existing Parquet files** (§3.3, feature `importParquet`): routes `GET …/t/{table}/import/list`, `POST …/import/check`, `POST …/import`. Footers are read with the user's credentials and checked strictly (types an Iceberg writer produces, plus the spec's promotions; INT96, millisecond or local/UTC mismatches, unsigned ints, 2-level lists and extra columns are refused). Files are matched by field id, or by name through the table's name mapping, which the commit sets (`schema.name-mapping.default`, now allowed up to 512 KiB by the BFF's validation) when a file has no ids. Each file must fall in one partition. Files are copied server-side (`CopyObject`, conditional on the checked ETag) to `<data>/import/<load-id>/` and committed in one append with snapshot summary `aistor-ui.import=parquet`. Up to 100 files, each at most 5 GiB. Sources are never changed.
- **Excel** (§4.5): read with the standard library only (no spreadsheet library at run time; +188 KiB binary); hostile workbooks refused before large allocations; staged like Parquet; previews of large workbooks from byte ranges (≤16 MiB).
- **`variant`, `geometry` and `geography` columns** (features `variant` and `geo`; v3 tables only). Inference never picks these types: the user retypes a column in the schema builder (create from a file) or loads into a table that has them (append). The UI offers them only when the server lists the feature and the table is v3.
  - **Reading** (`source/variant.go`, `geo.go`, `arrconv_v3.go`): see the §4.4 table. Variant JSON goes through arrow-go's encoder (`variant.ParseJSON`): integers stay integers, other numbers become decimals up to 38 digits, else doubles; a repeated key keeps its last value, as in NDJSON; JSON is checked first (`json.Valid`, UTF-8, at most 64 levels). A top-level JSON `null` is SQL NULL; nested nulls stay Variant nulls. Geometry text is read by go-geom (already in the module graph through iceberg-go; now a direct dependency): WKT, hex WKB/EWKB, GeoJSON. EWKB is rewritten as ISO WKB and its SRID dropped: **values are never reprojected**, the column's CRS applies. `ColumnMapping.encoding` (`wkt`, `wkb` for hex text, `geojson`; empty detects per value: `{` → GeoJSON, all hex digits → WKB, else WKT) applies to text; WKB bytes need none.
  - **Untrusted WKB**: before go-geom decodes a value (go-geom trusts element counts), a walker checks byte orders, types (points, lines, polygons, their multi forms and collections, 2D/Z/M/ZM), that each count fits in the bytes left, that multi-geometries hold their member type, nesting ≤ 32 and no trailing bytes. Then it is decoded as iceberg-go's metrics will decode it. Fuzz tests cover text and WKB.
  - **Row errors**: bad JSON, WKT, WKB or GeoJSON, a JSON number into a geometry column, and an unreadable Parquet variant value are row errors with line (or row) and column, so they fail the load with the first 20 or are skipped in skip mode. Mapping checks (`CheckMappingFormat`): CSV and Excel columns of any inferred type load into variant (as JSON) or geometry (as text); NDJSON values of any kind into variant, text or objects into geometry; Parquet only `VARIANT` or JSON text into variant, and WKB bytes, text or a geo column of the same type, CRS and edges into geometry/geography (geometry ↔ geography, a different CRS, numbers and nested columns are refused with that reason). A Parquet `VARIANT` column on a v1/v2 table is left out with a warning; a `GEOMETRY`/`GEOGRAPHY` column there (or one whose CRS is `projjson:…`) is typed `binary`.
    - **Notes that only say how values are read** (text as JSON, WKT/WKB/GeoJSON, NDJSON objects as GeoJSON, bytes as WKB) carry `hint: true` (`source.Warning.Hint`). They describe what such a mapping is for, not a problem. The load dialog shows them in neutral tone, and on a variant or geometry row it shows only its own hint, which says the same ("Objects are read as GeoJSON geometries. A row whose object is not a geometry fails the load. Stored as WKB…").
    - **Type-inference warnings** carry `inference: true` (`source.Warning.Inference`): mixed JSON types, no values in the sample, values that are not all one type, a Parquet column of only nulls. The UI does not show them while their column, or a parent of a nested path, feeds a variant, geometry or geography column: those columns take the values as they are, so the inferred type does not matter. Every other warning stays, because it still applies: Excel error cells and invalid cells, formulas that load as null, renamed or dropped columns. Messages that start with "column `x`:" lose that prefix where the UI already shows the column.
    - **Row hints cover the server's hint notes**: on a variant or geometry row the UI shows its own hint instead of the server's, and that hint keeps the server's failure rule for every source the server sends one for. That is text into variant (JSON, quoted text), text, NDJSON objects and Parquet bytes into geometry; `mapping.test.ts` checks each.
  - **Writer (iceberg-go v0.8.0, checked in its source and by round-trip tests)**: `SchemaToArrowSchema` maps `variant` to arrow-go's Variant extension and `geometry`/`geography` to GeoArrow WKB with the CRS (and edges) in its metadata; pqarrow writes the Parquet `VARIANT` group (`metadata`, `value`) and the `GEOMETRY(crs)` / `GEOGRAPHY(crs, algorithm)` logical types. Parquet drops min/max statistics for geo columns, so iceberg-go computes the metrics from the Arrow data (`geoBoundsAccumulator`): value and null counts for both, and for `geometry` lower/upper bounds as the spec's x:y[:z][:m] single values (Appendix D). **Geography bounds are omitted** by iceberg-go on purpose (a planar box is wrong across the antimeridian and poles), so engines cannot prune geography files. Variant columns get no bounds when written unshredded (iceberg-go computes variant bounds only for shredded variants; see shredding below). A `projjson:<property>` CRS takes the PROJJSON from the table property (`Options.TableProperties`; not tested with such a table). Sorted writes and the partition fanout carry these columns (tested); the spec defines no partition or sort transforms on them.
  - **Tests**: source unit tests (`v3types_test.go`: every input form, row errors with line and column, skip mode, Parquet in and out, mapping rules, fuzz) and round trips through the handler and the test server (`v3load_test.go`: CSV, NDJSON and a Parquet create-and-load read back with arrow-go: values, Parquet logical types, manifest bounds and counts); e2e `load.spec.ts` creates a v3 table from a CSV with a variant and a `geometry(srid:4326)` column, appends GeoJSON from NDJSON and rejects bad JSON and WKT.
  - **Variant shredding** (feature `variantShredding`, `Plan.shredVariants`; **off by default**). Shredding (parquet-format VariantShredding.md) stores the object fields found in at least 10% of a file's sampled values, always with one type, as typed Parquet columns next to the variant's binary `value`, so engines can read one field without decoding whole values and skip row groups and files by its statistics. It is opt-in because a reader has to reassemble shredded values, and AIStor's own engine and older readers may not; unshredded files are what every v3 reader handles.
    - **Option**: one switch per load, not per column. iceberg-go shreds all of a file's top-level variant columns or none, and a variant nested in a struct, list or map is always written unshredded.
      - **Where the UI shows it**: "Shred variant columns (store common fields as typed columns)", in the load dialog's options (and in create-from-file's "Variant and geometry columns" box), only when the server lists the feature, the table is v3 and the load writes a top-level variant column. In the load dialog, a variant row's hint points to it ("Shredding can be turned on under the options below"), or says "Shredding is on for this load." once it is ticked.
      - **Help text**: leads with what shredding is for (common fields as typed columns, so engines filter without decoding every value; worth it for large loads queried by those fields). It says the option applies to this load only and that the table's `write.parquet.shred-variants` is neither used nor changed. It then gives the risk: not every reader can read shredded files, AIStor's own preview and older engines may fail or show wrong values, so leave it off if unsure. That paragraph turns into a warning once the box is ticked. It also says that values holding an empty array cannot be shredded yet (below). The 10% / 1,000-row rule is behind a "How fields are chosen" disclosure.
      - **Server**: it applies the same rule (`shredColumns`: a mapping entry with a file column, added columns included, targets a top-level variant column) and ignores the flag otherwise. When the flag applies, the audit event records `shredVariants=true` and the snapshot summary `aistor-ui.shred-variants=true`.
    - **What the load did** (`Result.variants`, `shredreport.go`): iceberg-go may shred a column in some files and not in others, or not at all (values of mixed kinds), and a result identical to an unshredded load would hide that. So after the write, before the commit, the loader reads back the footers of the data files just written: the first 64 files, eight at a time, two ranged GETs each, all within 15 seconds so the step cannot stall the commit. For each shredded column it reports:
      - the files checked, of all files, how many of them shred the column, and how many footers could not be read (`unchecked`);
      - the top-level object fields stored as typed columns: at most 10, those in the most files first, plus a count of the others;
      - layouts that type the whole value: `array`, or a short type name such as `string`, `int64`, `timestamptz` or `decimal(9,2)`.

      The UI puts one line per column in the load result:
      - "Shredding of `doc`: population, tags stored as typed columns.";
      - when only some files shred it, the count comes first: "in 2 of 3 data files, …. The others are not shredded.";
      - in warning tone, "not shredded: in each data file checked, its values mix kinds…";
      - when files were not checked, "Of 200 data files, the first 64 were checked." and "n files could not be checked".

      The toast says "doc shredded / partly shredded / not shredded", with "(64 of 200 files checked)" when it is judged on part of the files. This is shown in the load dialog and after create-from-file. A footer that cannot be read only lowers the count. A repeated load (`Result.replayed`) has no report; when the snapshot summary says the files were shredded, it adds a warning saying so.
    - **How**: iceberg-go v0.8.0 has the writer (`table/rolling_data_writer.go`, `table/internal/variant_shredding*.go`), turned on by the table property `write.parquet.shred-variants`. The loader sets it, with `write.parquet.variant-inference-buffer-size` = 1000, **in memory for the write only** (`shreddingTable`, like the §5 tuning properties): it is never committed. Without the option the loader sets it to `false`, so a load writes unshredded even if the table's own property asks for shredding. iceberg-go has no way to take a layout from the caller: shredded arrays given to `WriteRecords` are unshredded by its write projection (`arrowProjectionVisitor.Variant`), and its inference is internal. A load-wide layout chosen from the preview sample would need our own partition fanout and Parquet writer, or rewriting every file after iceberg-go writes it (double the writes, with the unshredded copies left behind because AIStor refuses deletes, §7). We chose iceberg-go's writer.
    - **Partition limit and memory**: `load.maxPartitions` is normally enforced when iceberg-go creates a partition's first file (`objectIO.notePartition`), which unshredded happens at the partition's first row. A shredding partition writer instead buffers its first 1,000 rows and creates the file only when the buffer is full or the input ends. Many small partitions would therefore stay in memory until the end of the file, and the limit would be noticed only there. So for a partitioned table the loader counts the distinct partitions of the rows itself as they go to the writer (`partitionCounter`). It computes each row's partition as iceberg-go does, with iceberg-go's exported bucket, truncate and time transformers. A value under a null struct counts as null. Two rows count as one partition when they get one writer: iceberg-go keys writers by the formatted partition path, so the counter's key is each value's `ToHumanString`. A null and the string `"null"` therefore count once. `TestPartitionCounterExact` checks the count against the writers iceberg-go opens. The load stops at the first batch past the limit, with the usual message, so at most `maxPartitions` × 1,000 rows are buffered. If the counter cannot compute a spec's partitions (a column type or transform it does not know), the write infers from one row instead, so every file is created at its partition's first row as when unshredded. That is sound, but it gives poorer layouts. We did not simply use a smaller buffer for every partitioned table: any buffer larger than one row still lets partitions with fewer rows than the buffer stay unopened until the end.
    - **Layout, chosen per data file**: each file buffers its first 1,000 rows and infers its layout from their non-null variant values (`AnalyzeVariantShredding`, which follows Java Iceberg's `VariantShreddingAnalyzer`). So **files of one load can have different layouts**, or none: each partition's file, and each file after a roll, gets its own. Rules: every value at a path must be of one type family (integers widen to the widest seen, written at least `INT32`; decimals widen to the largest precision and scale; strings, booleans, floats, doubles, dates, times, timestamps, binary and UUIDs as is). A path mixing families (a number and a string, an object and a string) is not shredded, and when the top-level values themselves mix (objects and arrays, say) the file is not shredded at all. An object field is shredded when it appears in at least 10% of the sampled values. Nested objects and arrays are shredded the same way. Caps: at most 300 fields per object (the most frequent kept), 50 levels deep, and 1,000 distinct field names tracked per object while sampling. JSON from CSV, Excel and NDJSON never yields dates or timestamps (strings stay strings); Parquet `VARIANT` input may.
    - **Values that do not fit** the file's layout (later rows with another type, a 64-bit integer where 32-bit ones were sampled, a decimal of another scale) are written to the field's residual `value`, and fields outside the layout stay in the top-level `value` (as a partial object). A field missing from a row has both `value` and `typed_value` null; a JSON `null` field is a variant null in `value`; a SQL NULL row is a null group. Reading reassembles the same values. Note: arrow-go's builder stores a decimal in a typed decimal column only at the column's exact scale, so JSON numbers with varying digits after the point often end up in the residual. They still read back correctly, but are not shredded in practice.
    - **Empty arrays are refused** (`shredguard.go`). arrow-go v18.9.0's shredding builder, which iceberg-go uses, writes an empty array in a typed list as two list entries (`shreddedArrayBuilder.tryTyped` calls `Append(true)` and then `AppendEmptyValue`), so in the rest of the file every row's list belongs to an earlier row. Seen on the lab: 1,500 rows with `"tags": []` in every third row read back from the file (DuckDB and pyarrow) with 750 of the 1,000 elements, in the wrong rows. Which arrays get a typed list depends on each file's inferred layout, so a shredded load stops at the first variant value holding an empty array at any depth: 422 `LoadRejected`, "column "doc" cannot be shredded: in one of its values user.roles is an empty array, … load the file again without "Shred variant columns"". Nothing is committed. `TestArrowGoShredsEmptyArraysWrongly` fails once arrow-go is fixed, as the signal to remove the guard. Randomized round trips without empty arrays (3 × 3,000 rows with typed strings, integers, 64-bit integers, doubles, booleans, arrays of strings, integers and objects, nested objects, nulls, missing and rare fields) read back exactly with DuckDB 2.0 and the UI server's preview.
    - **Bounds**: iceberg-go writes the spec's variant bounds (Appendix D, "Bounds for Variant": metadata plus an object keyed by normalized paths such as `$['user']['age']`) for primitive typed fields outside arrays, from the typed columns' Parquet statistics, under the variant column's metrics mode (none with `none` or `counts`; strings truncated to 16 characters by default, the upper bound incremented). It **leaves a path out when its residual `value` holds anything but variant nulls**, so a bound never misses a value stored outside the typed column. Rows whose value is not an object cannot have the path, and the top-level residual never holds a shredded field, so these bounds are sound. The tests decode them with `inspect.DecodeVariantBounds` and check them against the data. Value and null counts are not written for variant columns, shredded or not.
    - **Tests** (`load/shred_test.go`, `partcount_test.go`, `shredreport_test.go`: the result's report, including a file of mixed kinds that is not shredded and one typed as a whole string; the summary property): NDJSON loaded unshredded and shredded into identity-partitioned v3 tables reads back identically through `tbl.Scan().ToArrowTable`, covering objects with missing fields, type mismatches inside and past the sample, JSON nulls, SQL NULLs, empty objects, nested objects, arrays and top-level non-objects. Each file's Parquet schema is checked against the spec layout: a group annotated `VARIANT` with the field id, and `metadata`, `value`, `typed_value` with `value`/`typed_value` per field. The layout of each partition and its manifest bounds are checked. Later loads mix unshredded files and files with other layouts in one table, which still reads back identically. A sorted, bucket-partitioned load and a v2 table (flag ignored) are also covered. A shredded load of 200 000 rows with as many identity partitions stops with "more than 32 partitions" after reading a small part of the file. The flag is applied and audited only when a variant column is fed. DuckDB 2.0 read the shredded files with the same values as the unshredded ones (checked locally, not a test dependency). **Lab cluster**: AIStor accepts shredded files and DuckDB reads them. AIStor's own table preview shows an empty array in a variant value as null, shredded or not, where the file has `[]` (it does not stop the server), so the UI server previews tables with `variant` columns itself (`catalog/preview_guard.go`; docs/AISTOR_ISSUES.md §3). The UI server writes variant values as JSON with its own encoder (`source/variantjson.go`), also used to check Parquet `VARIANT` input (arrow-go's refuses NaN and ±Inf): arrow-go's `MarshalJSON` has the same empty-array bug.
  - **Add Parquet files with v3 columns** (§3.3, `importv3.go`, 2026-12-07): files with `VARIANT` groups (unshredded or shredded, checked against VariantShredding.md) and `GEOMETRY`/`GEOGRAPHY` columns with the column's CRS and edges are added as they are; the import completes their metrics (geometry bounds from the files' geospatial statistics, null and value counts; no geography or variant bounds). Tests: `importv3_test.go` (layouts, CRS spellings, bounds from multi-row-group, Z/M and null-only files) and `importv3_handler_test.go` (by id and by name, shredded, read back through iceberg-go, manifest metrics, refusals, a `projjson` CRS in a partitioned table). They also cover the metrics modes and a `projjson:<key>` file CRS. **Checked on the lab cluster** (2026-12-07): a geometry file added with its bounding box recorded as bounds (x 10–30, y 69.65–81), and a 1 500-row shredded-variant file added; AIStor accepted both commits.
  - **Not done**: checking a value's own SRID against the column's CRS.
  - **Checked on the lab cluster** (2026-12-07, as the limited user with the load policy of §8; nothing new needed): AIStor accepts v3 tables with `variant`, `geometry(srid:4326)` and `geography(srid:4326, karney)` columns, created and loaded in one commit, and an NDJSON append with GeoJSON (row ids continue: first-row-id 0, then 3). Bad JSON and WKT were refused with line and column, and nothing was committed. The manifests keep the geometry bounds (bounding box x 5–30, y 59.91–81) and the counts; geography has counts only. The Parquet files carry `Geometry(crs=srid:4326)` and `Geography(crs=srid:4326, algorithm=karney)`. **DuckDB 2.0 reads them back exactly**: variant values as the original JSON, shapes as WKT, the null kept. **PyIceberg 0.12 cannot load such tables**: it parses only its own quoted form `geometry('srid:4326')`, while the spec (Appendix C) and Java write `geometry(srid:4326)`, as iceberg-go and AIStor do. This is a PyIceberg limitation, not a problem with the files. **AIStor's own table preview (`PreviewTable`) stops the AIStor server on a table with a geometry column**: the connection closes without a response and the server restarts (seen twice on the lab cluster; `variant` and `timestamptz_ns` preview fine). The BFF therefore never forwards a preview of a table whose current schema has a `geometry` or `geography` column at any depth (it reads the table metadata with the caller's credentials first). It reads such previews itself instead, with iceberg-go and the caller's credentials as a load does (`load/tablepreview.go`): geometry and geography as WKT, variant as JSON, the other values in AIStor's forms, and the Preview tab says the UI server read them. The same reader answers previews AIStor's reader fails on (a 500 "read batch: not implemented"); on the lab that includes tables written by another engine without Iceberg field ids, which AIStor refuses with "only parquet format is implemented, got parquet" and the UI server reads by column name.

**Checked on the lab cluster** as the limited user (load policy, browse permissions, and read access to one source prefix): a v3 table created from a Parquet file; listing a source folder in another bucket; the check refusing a file with millisecond timestamps; two files copied in (5 000 rows), matched by name, with the name mapping set. **AIStor accepts a cross-bucket `CopyObject` into the table bucket** with `s3:GetObject` on the source and the table-data write permission. An Excel workbook's second sheet loaded with an error cell as null. PyIceberg read both tables back exactly (name-mapped files included; amount total equal to the sources). Tables and source objects removed afterwards.

**Permissions for importing:** `s3:ListBucket` (prefix) and `s3:GetObject` on the source, plus the load set of §8.

---

## References
- Iceberg table spec (v3 types, row lineage, manifests): https://iceberg.apache.org/spec
- Iceberg REST catalog `CommitTable` updates and requirements: https://github.com/apache/iceberg/blob/main/open-api/rest-catalog-open-api.yaml
- AIStor Tables API reference (commit updates, `append`, register; no upload endpoint; no default values): https://docs.min.io/aistor/developers/aistor-tables/aistor-tables-api/
- AIStor table maintenance (unreferenced file removal): https://docs.min.io/aistor/administration/aistor-tables/table-maintenance/
- iceberg-go (writer, `AppendTable`, release notes 0.5.0/0.6.0): https://go.iceberg.apache.org/ · https://iceberg.apache.org/blog/apache-iceberg-go-0.5.0-release/ · https://iceberg.apache.org/blog/apache-iceberg-go-0.6.0-release/
- This repository: `docs/DESIGN.md` (security model), `backend/internal/inspect` (manifest reading and limits), `backend/internal/catalog/validate.go` (commit validation), `frontend/src/features/tables/CreateTablePage.tsx` (schema builder).
