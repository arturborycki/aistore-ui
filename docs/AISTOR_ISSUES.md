# AIStor issues found while building this UI

Bugs in AIStor's Iceberg catalog that this UI works around, and three in
arrow-go (the Go Arrow library) found on the way. Each entry is written so
it can be filed as it is; leave out the paragraphs headed *Workaround in
this UI*, which are for this project. "Filing plan" at the end says what
goes where.

**§1 is already public:** this repository is public and describes it (here,
in the README and in the CHANGELOG). Report it to MinIO promptly (through
SUBNET if you have it) and say that it is public.

Endpoints and credentials are placeholders: `$AISTOR` is the AIStor S3
endpoint, `$WH`, `$NS` and `$TABLE` a warehouse, namespace and table,
`$KEY`/`$SECRET` an access key with the permissions named.

**Environment (all three AIStor entries):** AIStor release
`2026-09-19T17:05:25Z` (commit `cea38c7e83d1`), single-node lab cluster,
seen 2026-12-07 and 2026-12-08. No newer release was checked. The Iceberg
REST calls are signed with SigV4 for the service `s3tables`. With
curl ≥ 7.75:
```
curl --aws-sigv4 "aws:amz:us-east-1:s3tables" -u "$KEY:$SECRET" \
  "$AISTOR/_iceberg/v1/$WH/namespaces/$NS/tables/$TABLE/preview?limit=100"
```
We can provide the tables' `metadata.json`, manifests and data files.

---

## 1. PreviewTable stops the server on a table with a geometry column

**Severity:** high. A user who may preview the table can restart the AIStor
server, and so interrupt every client of the cluster. The user we saw it
with had `s3tables:GetTable`, `GetTableData`, `PutTableData`,
`UpdateTable` and `CreateTable`, plus `ListWarehouses`,
`GetWarehouse`, `ListNamespaces`, `GetNamespace` and `ListTables`; we did
not establish the smallest set that is enough.

**What happens.** `GET $AISTOR/_iceberg/v1/$WH/namespaces/$NS/tables/$TABLE/preview?limit=100`
on a format-version 3 table that has a `geometry` column closes the
connection without a response. The AIStor server process restarts: the
uptime in `mc admin info` drops to zero. It happened on every attempt
(twice deliberately, more often by accident).

**The tables.** Each was created and loaded in one commit (format version
3) with the columns `place_id long`, `name string`, `attributes variant`
and `location geometry(srid:4326)`, and holds a few rows such as
`1, Oslo, {"population": 709000, "tags": ["capital", "port"]}, POINT (10.75 59.91)`.
One also had a `geography(srid:4326, karney)` column. The data files were
written with apache/iceberg-go 0.8.0 and arrow-go 18.9.0: the geometry
column is `BYTE_ARRAY` with the Parquet logical type
`GEOMETRY(crs=srid:4326)`, field id set, ISO WKB values and geospatial
statistics, and the manifest has bounding-box bounds for it. We can attach
a data file, its manifest and the `metadata.json`.

**Not tested:** files from other writers, a geometry table with no data
files, a geometry column with the default CRS (`OGC:CRS84`), and files
without geospatial statistics. `geography` alone was not tested, to avoid
more restarts; it is stored the same way (WKB with the Parquet `GEOGRAPHY`
logical type), so it may be affected too. `variant` and `timestamptz_ns`
columns preview correctly in v3 tables without geometry.

**Reproduce.**
1. Create a v3 table as above and write one data file with a geometry
   value (or use the files we attach).
2. Note the uptime (`mc admin info <alias> --json`, `servers[].uptime`),
   then call the preview with the curl command above.
3. The client sees the connection closed with no response (no status
   line). Shortly after, the uptime has started again from zero.

**Expected:** the rows, with the geometry as WKB or WKT, or an error
response if geometry is not supported. The server should never restart.

**Logs.** None reach `mc admin logs`: the process ends before it logs. We
had no access to the container's own log (its stderr), which should hold
the Go panic and stack. That stack is the most useful artefact; please
capture it when reproducing. A guess, from the outside: the preview's
error texts are apache/iceberg-go's (see §2), and iceberg-go scans in
worker goroutines. A panic in such a goroutine ends the whole process,
because the HTTP handler cannot recover it.

**Other readers.** DuckDB 2.0 reads the same tables and returns the
geometries. PyIceberg 0.12 cannot load them, but that is a separate
PyIceberg type-string limitation.

*Workaround in this UI:* the UI server checks the table's current schema
and never forwards a preview of a table with a `geometry` or `geography`
column at any depth. It reads those rows itself
(`backend/internal/catalog/preview_guard.go`, `load/tablepreview.go`).

---

## 2. PreviewTable refuses data files whose manifest says `parquet` in lower case

**Severity:** medium. Tables written by some engines cannot be previewed at
all. **Already fixed in apache/iceberg-go 0.8.0**; AIStor needs to upgrade
it.

**What happens.** The preview answers
```
500 InternalError: We encountered an internal error, please try again.:
cause(read batch: not implemented: only parquet format is implemented, got parquet)
```
for tables whose manifest entries have `data_file.file_format = "parquet"`
(lower case). Tables whose manifests say `PARQUET` preview fine.

**Cause.** The message is apache/iceberg-go's (`table/internal/interfaces.go`
in v0.7.0: "only parquet format is implemented, got %s"). iceberg-go
compared the manifest's `file_format` with `PARQUET` exactly until
apache/iceberg-go#1984 (issue apache/iceberg-go#1983, merged 2026-10-14,
released in v0.8.0), which reads it case-insensitively. The Iceberg spec
describes the field as "String file format name, `avro`, `orc`, `parquet`,
or `puffin`", in lower case. Java (`FileFormat.fromString`) and PyIceberg
accept any case. DuckDB's Iceberg writer writes lower case.

**Expected:** the format name is matched case-insensitively. Upgrading the
embedded iceberg-go to v0.8.0 or later should do it.

**Reproduce.** Write a table with DuckDB's Iceberg extension (steps in
apache/iceberg-go#1983), or commit any manifest entry with
`"file_format": "parquet"`, then call `…/preview`. Decoding the manifest
shows the value:
```
duckdb -c "INSTALL avro; LOAD avro;
  SELECT data_file.file_format FROM read_avro('<manifest>.avro')"
```
Our tables were written outside this UI by an unknown engine (no
`engine-name` in the snapshot summary). Their Parquet files also have no
Iceberg field ids and the tables no name mapping, which the preview may
trip over next.

*Workaround in this UI:* when AIStor's preview fails with such a reader
error, the UI server reads the preview itself
(`previewFallback` in `catalog/preview_guard.go`), matching columns by name
when the files have no field ids.

---

## 3. PreviewTable shows an empty array in a variant value as null

**Severity:** low, but the preview shows a wrong value.

**What happens.** In a table with a `variant` column, an empty array is
shown as `null`: a field `"tags": []` comes back as `"tags": null`, and a
value that is itself `[]` as `null`. Arrays with elements are shown
correctly. Seen with unshredded files.

**The file is right.** DuckDB 2.0 reads the same data file as
`{"kind":"a","tags":[]}` and `[]`. The variant bytes of `[]` are `03 00 00`
(array, no elements), as the spec encodes it.

**Likely cause.** arrow-go's variant JSON encoding (v18.9.0, the current
release) gives exactly this output; see arrow-go b below. AIStor's preview
appears to be built on apache/iceberg-go, and so on arrow-go (see the error
text in §2). If so, an arrow-go upgrade fixes it once arrow-go releases the
fix.

**Reproduce.** Load NDJSON such as
```
{"id": 1, "payload": {"tags": [], "kind": "a"}}
{"id": 2, "payload": {"tags": ["x"], "kind": "b"}}
{"id": 3, "payload": []}
```
into a v3 table whose `payload` column is `variant` (unshredded), then call
`…/preview`. Seen on the lab:
```
{"rows":[[1,{"kind":"a","tags":null}],[2,{"kind":"b","tags":["x"]}],[3,null]], …}
```
To see what the file holds:
```
duckdb -c "SELECT id, payload::json FROM read_parquet('data.parquet')"
```

**Expected:** `"tags": []` and `[]`.

*Workaround in this UI:* tables with `variant` columns are previewed by
the UI server, which writes variant values as JSON with its own encoder.

---

## arrow-go (used by this UI, and probably by AIStor)

Three issues in `github.com/apache/arrow-go/v18` v18.9.0, the current
release. All are still present on `main` at `00f6761` (2026-12-08), and we
found no issue or pull request for any of them. They belong on
apache/arrow-go's tracker, not with MinIO. File them separately: a is data
corruption, b a plain bug, c a behaviour that arrow-go's tests assert, so
it will be discussed.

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
`Append(true)` already starts the row's (empty) list, and
`AppendEmptyValue` is `Append(true)` again (`arrow/array/list.go`), so every
empty array adds a second list and shifts the lists of all later rows by
one. The struct around them keeps its length, and `ValidateFull` on the
storage reports nothing, so the file is written without an error.
iceberg-go 0.8's `write.parquet.shred-variants` goes through this builder
(it only calls `NewShreddedVariantType` and `Append`).

Minimal reproduction:
`extensions.NewVariantBuilder(mem, extensions.NewShreddedVariantType(arrow.ListOf(arrow.BinaryTypes.String)))`,
append `[]`, `["a"]`, `["b"]`, `["c","d"]`. The `typed_value` list has
offsets `[0 0 0 1 2 4]` (five lists for four rows), and the rows read back
as `[]`, `[]`, `["a"]`, `["b"]`. Without the empty array the offsets are
`[0 1 2 3 5]` and every row reads back. The same happens for an array in
an object field (`{"tags": []}`). With the `AppendEmptyValue` call removed,
the offsets are `[0 0 1 2 4]`, every row reads back, and arrow-go's
`./arrow/extensions` tests pass. Related but different:
apache/arrow-go#1292 (lists under a null or missing parent).

On the lab, 1,500 rows whose `tags` alternate `[]`, `["a"]`, `["a"]` gave
a file holding 750 of the 1,000 elements, in the wrong rows (DuckDB and
pyarrow agree).

*Workaround in this UI:* shredded loads of values that hold an empty array
are refused (`load/shredguard.go`); the test
`TestArrowGoShredsEmptyArraysWrongly` fails once arrow-go is fixed.

**b. Variant JSON writes empty arrays as null.**
`parquet/variant/variant.go`, `ArrayValue.MarshalJSON`, is
`json.Marshal(slices.Collect(v.Values()))`; collecting no elements gives a
nil slice, which `encoding/json` writes as `null`. The bytes `03 00 00`
(`[]`) give `null`, `{"tags":[],"kind":"a"}` gives
`{"kind":"a","tags":null}`, and `[[],[1]]` gives `[null,[1]]`. `{}` is
right. `Value.String()` and `VariantArray`'s `MarshalJSON`, `String` and
`ValueStr` (`arrow/extensions/variant.go`) show the same. A fix: return
`[]` when `Len() == 0`, or collect into a non-nil slice. Aside: a NaN or
infinite float makes the whole value fail to marshal (JSON has no NaN),
and `Value.String()` then returns `""` without the error.

**c. Variant JSON prints timestamps without a zone, and times, in the
process's local zone with an offset.** `Value.MarshalJSON` formats
`TimestampMicrosNTZ`, `TimestampNanosNTZ` and `Time` with
`.In(time.Local).Format("…Z0700")`. The stored value 03:04:05.6 prints as
`"2026-01-02 12:04:05.6+0900"` (time `"12:04:05.6+0900"`) under
`TZ=Asia/Tokyo` and as `"2026-01-02 03:04:05.6Z"` under UTC, while a
timestamp with a zone prints `"2026-01-02 03:04:05.6Z"` in both.
arrow-go's tests expect this, so it is deliberate, but these types have no
zone: the output changes the wall-clock digits, adds an offset the value
does not have, and differs between machines. Expected: the digits as
stored, with no offset.

*Workaround in this UI:* variant values are written as JSON with our own
encoder (`load/source/variantjson.go`).

---

## Filing plan

1. **apache/arrow-go, three issues:** a ("[Parquet] Shredded VARIANT: an
   empty array in a typed list appends two list entries, shifting later
   rows"), b ("[Parquet] variant: an empty array marshals to JSON null")
   and c ("[Parquet] variant: JSON of timestamp NTZ and time values uses
   the local time zone"). a and b are small enough to send with a fix.
2. **MinIO, §1** with the files attached and the request for the stack.
3. **MinIO, one short report for §2 and §3:** upgrade the embedded
   iceberg-go (≥ 0.8.0 fixes §2) and arrow-go (once it fixes b, §3). Not
   a new bug for §2, and nothing to file with iceberg-go.
4. **Not filed:** NaN failing to marshal (JSON has no NaN; mentioned as an
   aside in b).

---

## Also observed (not bugs, but differ from other catalogs)

- The preview cannot read tables with merge-on-read delete files
  ("not implemented"); the UI server reads those too.
- Preview column types are Arrow type names (`utf8`, `date32`,
  `extension`), not Iceberg types. Decimal 12.50 is returned as the string
  "12.5", and timestamps without a zone get a `Z`. The UI
  server's preview uses Iceberg types and keeps both.
