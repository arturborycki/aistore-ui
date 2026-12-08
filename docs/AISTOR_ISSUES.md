# AIStor issues found while building this UI

Bugs in AIStor's Iceberg catalog that this UI works around, and two in
arrow-go (the Go Arrow library) found on the way. Each AIStor entry is
written so it can be filed with MinIO as it is. **File §1 privately through
SUBNET**, not on a public tracker: it lets any user who may read a table's
data restart the server. Endpoints and credentials are placeholders:
`$AISTOR` is the AIStor S3 endpoint, `$WH`, `$NS` and `$TABLE` a warehouse,
namespace and table, `$KEY`/`$SECRET` an access key with the permissions
named.

**Environment (all three):** AIStor release `2026-09-19T17:05:25Z` (commit
`cea38c7e83d1`), single-node lab cluster, seen 2026-12-07 and 2026-12-08.
No newer release was checked. The Iceberg REST calls are signed with
SigV4 for the service `s3tables`. With curl ≥ 7.75:
```
curl --aws-sigv4 "aws:amz:us-east-1:s3tables" -u "$KEY:$SECRET" \
  "$AISTOR/_iceberg/v1/$WH/namespaces/$NS/tables/$TABLE/preview?limit=100"
```
We can provide the tables' `metadata.json`, manifests and data files on
request.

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
3. Note the uptime (`mc admin info <alias> --json`, `servers[].uptime`),
   then call the preview with credentials that have `s3tables:GetTableData`
   (the curl command above, `$TABLE` = `geo_repro`).
4. Our HTTP client saw the connection closed with no response (no status
   line). Shortly after, the uptime had started again from zero.

**Expected:** the rows, with the geometry as WKB or WKT, or an error
response if geometry is not supported. The server should never restart.

**Logs.** None reach `mc admin logs`: the process ends before it logs. We
had no access to the container's own log (its stderr), which should hold
the Go panic and stack. That stack is the most useful artefact; please
capture it when reproducing.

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

**Reproduce.** On the lab these were CTAS tables written outside this UI.
The writer is unknown: their snapshot summaries have no `engine-name`, only
`operation`, `added-data-files` and `added-records`, and their Parquet
files carry no Iceberg field ids. Any manifest entry with
`"file_format": "parquet"` should do: commit such a data file, then call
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

## 3. PreviewTable shows an empty array in a variant value as null

**Severity:** low, but the preview shows a wrong value.

**What happens.** In a table with a `variant` column, an empty array is
shown as `null`: a field `"tags": []` comes back as `"tags": null`, and a
value that is itself `[]` as `null`. Arrays with elements are shown
correctly. It happens with unshredded and shredded files alike.

**The file is right.** DuckDB 2.0 reads the same data file as
`{"kind":"a","tags":[]}` and `[]`. The variant bytes of `[]` are `03 00 00`
(array, no elements), as the spec encodes it.

**Likely cause.** arrow-go's variant JSON encoding (v18.9.0, the current
release) does exactly this: `ArrayValue.MarshalJSON` is
`json.Marshal(slices.Collect(v.Values()))`, and collecting no elements
gives a nil slice, which `encoding/json` writes as `null`. If AIStor
formats variant values with arrow-go, that is the bug (see "arrow-go"
below).

**Reproduce.** Load NDJSON such as
```
{"id": 1, "payload": {"tags": [], "kind": "a"}}
{"id": 2, "payload": {"tags": ["x"], "kind": "b"}}
{"id": 3, "payload": []}
```
into a v3 table whose `payload` column is `variant` (unshredded; for
example with this UI's Load data), then call `…/preview`. Seen on the lab:
```
{"rows":[[1,{"kind":"a","tags":null}],[2,{"kind":"b","tags":["x"]}],[3,null]], …}
```
To see what the file holds:
```
duckdb -c "SELECT id, payload::json FROM read_parquet('data.parquet')"
```

**Expected:** `"tags": []` and `[]`.

**Workaround in this UI:** tables with `variant` columns are previewed by
the UI server, which writes variant values as JSON with its own encoder.

---

## arrow-go (used by this UI, and possibly by AIStor)

Two bugs in `github.com/apache/arrow-go/v18` v18.9.0, the current release.
Neither is fixed on `main` as of 2026-12-08, and we found no issue
for either. They belong on apache/arrow-go's tracker, not with MinIO.

**a. Shredding writes empty arrays wrongly (data corruption).**
`arrow/extensions/variant.go`, `shreddedArrayBuilder.tryTyped`:
```go
b.listBldr.Append(true)
arr := v.Value().(variant.ArrayValue)
if arr.Len() == 0 {
    b.listBldr.AppendEmptyValue()   // a second list entry
    return nil
}
```
`Append(true)` already starts the row's (empty) list; `AppendEmptyValue`
adds another, so every empty array shifts the lists of all later rows by
one. The struct around them keeps its length, so the file is written
without an error. iceberg-go 0.8's `write.parquet.shred-variants` goes
through this builder. Seen with 1,500 rows whose `tags` alternate `[]`,
`["a"]`, `["a"]`: the file holds 750 of the 1,000 elements, in the wrong
rows (DuckDB and pyarrow agree). Minimal reproduction: an
`extensions.NewVariantBuilder` for
`NewShreddedVariantType(arrow.ListOf(<value, typed_value string>))`, append
`[]`, `["a"]`, `["a"]`, and read the array back. The fix is to drop the
`AppendEmptyValue` call. This UI refuses shredded loads of values that hold
an empty array (`load/shredguard.go`); its test
`TestArrowGoShredsEmptyArraysWrongly` fails once arrow-go is fixed.

**b. Variant JSON writes empty arrays as null.** `parquet/variant/variant.go`,
`ArrayValue.MarshalJSON`, as in §3. `Value.MarshalJSON` also formats
timestamps without a time zone, and times, in the process's local time
zone (`In(time.Local)`), so the same value prints differently on servers
in different zones. This UI uses its own encoder (`load/source/variantjson.go`).

---

## Also observed (not bugs, but differ from other catalogs)

- The preview cannot read tables with merge-on-read delete files
  ("not implemented"); the UI server reads those too.
- Preview column types are Arrow type names (`utf8`, `date32`,
  `extension`), not Iceberg types. Decimal 12.50 is returned as the string
  "12.5", and timestamps without a zone get a `Z`. The UI
  server's preview uses Iceberg types and keeps both.
