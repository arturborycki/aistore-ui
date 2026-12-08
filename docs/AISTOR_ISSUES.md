# AIStor issues found while building this UI

Bugs in AIStor's Iceberg catalog that this UI works around. Each entry is
written so it can be filed with MinIO as it is (SUBNET, or the issue
tracker your support contract names). Endpoints and credentials are
placeholders: `$AISTOR` is the AIStor S3 endpoint, `$WH`, `$NS` and `$TABLE`
a warehouse, namespace and table.

Seen on: AIStor release `2026-09-19T17:05:25Z` (commit `cea38c7e83d1`),
single-node lab cluster.

---

## 1. PreviewTable stops the server on a table with a geometry column

**Severity:** high. Any user with `s3tables:GetTableData` on such a table can
restart the AIStor server, and so interrupt every client of the cluster.

**What happens.** `GET $AISTOR/_iceberg/v1/$WH/namespaces/$NS/tables/$TABLE/preview?limit=100`
on a format-version 3 table that has a `geometry` column closes the
connection without a response. The AIStor server process restarts: the
uptime in `mc admin info` drops to zero. It happened on every attempt
(twice deliberately, more by accident through the UI).

**Not affected:** `variant` and `timestamptz_ns` columns preview correctly
in the same kind of table. `geography` was not tested, to avoid more
restarts. It is stored the same way (WKB with the Parquet `GEOGRAPHY`
logical type), so it is probably affected too.

**Reproduce.**
1. Create a v3 table with a geometry column, for example through the
   Iceberg REST API:
   ```
   POST $AISTOR/_iceberg/v1/$WH/namespaces/$NS/tables
   {"name": "geo_repro",
    "properties": {"format-version": "3"},
    "schema": {"type": "struct", "fields": [
      {"id": 1, "name": "id", "type": "long", "required": false},
      {"id": 2, "name": "location", "type": "geometry(srid:4326)", "required": false}]}}
   ```
2. Write one data file. Any Iceberg v3 writer will do: iceberg-go 0.8, Java
   Iceberg 1.10 (Spark 4), or this UI's Load data with the `location`
   column typed `geometry`. The values are ISO WKB, for example
   `POINT (10.75 59.91)`. The Parquet column is
   `BYTE_ARRAY GEOMETRY(crs=srid:4326)` with field id 2.
3. `GET …/tables/geo_repro/preview?limit=100` with SigV4 credentials that
   have `s3tables:GetTableData`.

**Expected:** the rows, with the geometry as WKB or WKT, or an error
response if geometry is not supported. The server should never restart.

**Logs.** None reach `mc admin logs`: the process ends before it logs. The
container or service log of the restarted instance (its stderr) should hold
the Go panic and stack; please capture it when reproducing.

**Other readers.** DuckDB 2.0 reads the same table correctly, so the files
are valid. PyIceberg 0.12 cannot load the table, but that is a separate
PyIceberg type-string bug.

**Workaround in this UI:** the UI server checks the table's current schema
and never forwards a preview of a table with a `geometry` or `geography`
column at any depth. It reads those rows itself
(`backend/internal/catalog/preview_guard.go`, `load/tablepreview.go`).

---

## 2. PreviewTable refuses data files whose manifest says `parquet` in lower case

**Severity:** medium. Tables written by some engines cannot be previewed at
all.

**What happens.** The preview answers
```
500 InternalError: We encountered an internal error, please try again.:
cause(read batch: not implemented: only parquet format is implemented, got parquet)
```
for tables whose manifest entries have `data_file.file_format = "parquet"`
(lower case). Tables whose manifests say `PARQUET`, as Java Iceberg and
iceberg-go write, preview fine.

**Spec.** The format name is a string, documented in the manifest schema as
"File format name: avro, orc, parquet". Java reads it case-insensitively
(`FileFormat.fromString`). AIStor appears to compare it to `PARQUET`
exactly.

**Reproduce.** Use a table created by an engine that writes the lower-case
name. On the lab these were CTAS tables written outside this UI, without
Iceberg field ids in the Parquet files. Alternatively, commit a data file
whose manifest entry has `"file_format": "parquet"`, then call
`…/preview`. Decoding the manifest shows the difference:
```
duckdb -c "INSTALL avro; LOAD avro;
  SELECT data_file.file_format FROM read_avro('<manifest>.avro')"
```

**Expected:** the format name is matched case-insensitively.

**Workaround in this UI:** when AIStor's preview fails with such a reader
error, the UI server reads the preview itself
(`previewFallback` in `catalog/preview_guard.go`). The same tables'
Parquet files also have no field ids and the tables no name mapping, so
the UI server matches columns by name for previews.

---

## 3. PreviewTable shows an empty array in a shredded variant as null

**Severity:** low, but the preview shows a wrong value.

**What happens.** In a table whose data files store a `variant` column
shredded (parquet-format VariantShredding.md), a field holding an empty
array (`"tags": []`) is shown as `"tags": null` by the preview. Fields
with elements (`["a"]`) are shown correctly.

**The file is right.** In the Parquet file the field's `typed_value` is a
non-null empty list and its `value` is null, which is the spec's encoding of
`[]`. pyarrow reads it as `[]`, and DuckDB 2.0 reads the whole variant as
`{"tags": []}`.

**Reproduce.** Load NDJSON such as `{"id": 1, "payload": {"tags": [],
"kind": "a"}}` (1,000 or more rows, so the writer shreds) into a v3 table
whose `payload` column is `variant`. Shredding is on (iceberg-go
`write.parquet.shred-variants`, Java Iceberg's variant shredding, or this
UI's "Shred variant columns"). Then call `…/preview`.

**Expected:** `"tags": []`.

**Workaround in this UI:** tables with `variant` columns are previewed by
the UI server, which reassembles shredded values with arrow-go.

---

## Also observed (not bugs, but differ from other catalogs)

- The preview cannot read tables with merge-on-read delete files
  ("not implemented"); the UI server reads those too.
- Preview column types are Arrow type names (`utf8`, `date32`,
  `extension`), not Iceberg types. Decimals lose trailing zeros (`12.50`
  becomes `"12.5"`), and timestamps without a zone get a `Z`. The UI
  server's preview uses Iceberg types and keeps both.
