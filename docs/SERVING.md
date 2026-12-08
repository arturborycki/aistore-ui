# Serving semantic models to tools and agents

The UI can serve the Apache Ossie semantic models in the catalog to BI tools,
scripts and AI agents. It has a read-only REST API under `/ossie/v1` and an MCP
server at `/ossie/mcp`.

- **Every read uses the caller's own AIStor credentials.** The UI exchanges the
  caller's token or access key with AIStor STS, exactly as at sign-in, and reads
  the model objects with the result. What a caller may read is decided by its
  AIStor policy, not by the UI.
- **Nothing can be changed** through these endpoints.
- **Validation needs no credentials.** `POST /ossie/v1/validate` checks a
  document the caller sends and reads nothing (see
  [Validating documents](#validating-documents)).
- **No secret is stored.** Exchanged temporary credentials are kept in memory
  until they expire, under a keyed hash of the token or key.

## Turning it on

```yaml
semantic:
  enabled: true
  bucket: aistor-semantics
  serving:
    enabled: true
    accessKeys: true        # HTTP Basic with AIStor access keys (needs an https publicUrl)
    # audiences: [...]      # with auth.oidc: audiences accepted in bearer tokens (default: the client ID)
    # requestsPerMinute: 120  # per caller
```

As environment variables:

```
AISTOR_UI_SEMANTIC_SERVING_ENABLED=true
AISTOR_UI_SEMANTIC_SERVING_ACCESS_KEYS=true
```

- **TrueNAS YAML app** (`deploy/truenas`): uncomment the two lines in
  `docker-compose.yaml`.
- **TrueNAS catalog app** ("Iceberg Catalog UI"): add both under **Additional
  environment variables**.

## Authentication

A caller authenticates in one of two ways:

| Method | Header | Exchanged with | When |
|---|---|---|---|
| AIStor access key | `Authorization: Basic base64(<access key>:<secret key>)` | STS `AssumeRole` | `semantic.serving.accessKeys: true`. The public URL must be `https`, because the secret travels with every request |
| OIDC token | `Authorization: Bearer <JWT>` | STS `AssumeRoleWithWebIdentity` | `auth.oidc` is enabled. The token's audience must be in `semantic.serving.audiences` (default: the client ID) |

Limits:

- Each client address is rate-limited before its credentials are checked.
- `POST /ossie/v1/validate` is public and has limits of its own (see
  [Who may validate](#who-may-validate)).
- Each caller is limited to `semantic.serving.requestsPerMinute` (default 120).
- An access key that is not already cached costs an STS call. Those attempts
  count against `limits.loginPerMinute` for the key and for the address, so
  guessing a secret is slow.
- Failed access-key attempts are recorded in the activity log (visible to
  administrators).

Temporary credentials are reused until shortly before they expire
(`clusters[].stsDuration`, 1 hour by default). Disabling or deleting a key or
user in AIStor therefore takes effect for these endpoints within that time.

## A read-only user for agents

Give each agent or tool its own AIStor user with a read-only policy, rather than
a person's keys. It needs:

- `s3tables:ListWarehouses`, to find the warehouses;
- `s3:ListBucket` and `s3:GetObject` on the semantic bucket. Narrow these to
  prefixes (`<warehouse>/<namespace>/…`) to expose only some models.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    { "Effect": "Allow", "Action": ["s3tables:ListWarehouses"], "Resource": ["arn:aws:s3tables:::bucket/*"] },
    { "Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": ["arn:aws:s3:::aistor-semantics"] },
    { "Effect": "Allow", "Action": ["s3:GetObject"], "Resource": ["arn:aws:s3:::aistor-semantics/*"] }
  ]
}
```

With the MinIO client (`mc`), where `aistor` is an alias for your cluster:

```bash
mc admin policy create aistor ossie-reader ossie-reader.json
mc admin user add aistor ossie-agent "<a long random secret>"
mc admin policy attach aistor ossie-reader --user ossie-agent
```

The policy grants no catalog writes and no table data. The model documents
name tables and columns, so expose them only to callers that may know them.

## Endpoints

Namespace levels are joined with `%1F` in paths.

| Endpoint | Returns |
|---|---|
| `GET /ossie/v1/models` | Index of the models the caller may read, with each model's `specVersion`. `?cluster=` limits it to one cluster. If some clusters fail, the others' models come back with `clusterErrors` |
| `GET /ossie/v1/models/{cluster}/{warehouse}/{namespace}/{model}` | The model as stored (YAML), or JSON with `?format=json` or `Accept: application/json`. `?spec=0.3.0.dev0` (or the legacy `0.2.0.dev0`) converts it to that Ossie version, with warnings in headers (below). `?version=<id>` reads an older object version. Supports `ETag` and `If-None-Match` |
| `GET /ossie/v1/search?q=revenue` | Models, datasets, fields, metrics and relationships whose names, synonyms or descriptions match |
| `GET /ossie/v1/schema` | The Ossie JSON Schema, newest version (`?version=0.2.0.dev0` for the older one). Public |
| `POST /ossie/v1/validate` | Checks the Ossie document in the body (YAML or JSON) and returns `{valid, specVersion, errors, warnings}`. `?spec=` also returns it converted, `?report=true` adds a portability report. Public, rate-limited per address. See [Validating documents](#validating-documents) |
| `POST /ossie/mcp` | MCP server (Streamable HTTP, JSON responses) with the tools `list_models`, `get_model` (arguments `format` and `spec`; conversion warnings as below), `search_semantics` and `validate_model` |

Search also matches the `display_name` of fields and metrics.

### Conversion warnings

Converting between versions renames lists on its own. When it changes more,
the response says what, as `{path, message}` pairs (paths as in validation,
e.g. `metrics[0].display_name`):

- `?spec=`: the header `Ossie-Conversion-Warnings` holds a JSON array of
  them, escaped to ASCII. It is cut to 4 KiB, so it may list only the first
  ones; `Ossie-Conversion-Warning-Count` gives the total. Both are absent when
  nothing changed beyond names.
- MCP `get_model` with `spec`: the result has a second text block,
  `{"warnings": [{"path": …, "message": …}]}`, after the document.

What produces a warning:

| Conversion | Warning |
|---|---|
| to 0.2.0.dev0 | `display_name` or `extended_metadata` of a field or metric is left out (0.2.0.dev0 has no place for them) |
| to 0.3.0.dev0 | extension `data` that is not a JSON object is wrapped as `{"value": …}` (converting back unwraps it) |

A relationship cardinality other than `ManyToOne` cannot be converted to
0.2.0.dev0: the request fails with `422 ConversionFailed`.

Examples:

```bash
U=https://catalog.example.com
# Index, as an agent user
curl -u "ossie-agent:$SECRET" $U/ossie/v1/models
# One model as JSON, converted to Ossie 0.3.0.dev0
curl -u "ossie-agent:$SECRET" "$U/ossie/v1/models/aistor/analytics/sales/retail?format=json&spec=0.3.0.dev0"
# MCP tool call
curl -u "ossie-agent:$SECRET" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_semantics","arguments":{"query":"revenue"}}}' \
  $U/ossie/mcp
# Validate a document, with a portability report (no credentials needed)
curl -H 'Content-Type: application/yaml' --data-binary @retail.ossie.yaml "$U/ossie/v1/validate?report=true"
# ... and get it back as Ossie 0.2.0.dev0 JSON if it is valid
curl -H 'Content-Type: application/yaml' --data-binary @retail.ossie.yaml "$U/ossie/v1/validate?spec=0.2.0.dev0&format=json"
```

An MCP client that supports HTTP headers can use the endpoint directly, for
example:

```json
{
  "mcpServers": {
    "aistor-semantics": {
      "type": "http",
      "url": "https://catalog.example.com/ossie/mcp",
      "headers": { "Authorization": "Basic <base64 of ossie-agent:secret>" }
    }
  }
}
```

With a self-signed certificate, clients must trust it (for `curl`, `--cacert`).

## Validating documents

`POST /ossie/v1/validate` checks a model document without storing it, with
the rules of the editor in the UI:

1. the document must be one YAML or JSON document, without anchors, aliases
   or duplicate keys, within the size limits;
2. the JSON Schema of the version it declares (`0.3.0.dev0` or
   `0.2.0.dev0`);
3. the structural rules: unique names, relationships and keys that name
   existing datasets and fields, metric expressions (references,
   parentheses, `AGG` and `METRIC` rules).

The editor also checks datasets against the Iceberg tables they name. This
endpoint does not: that would need the caller's credentials and the catalog.

The body is the document. Its `Content-Type` says how to read it:

| Content-Type | Read as |
|---|---|
| `application/vnd.ossie+json` (the REST API draft's; a `version` parameter is ignored, the document's `version` decides) | JSON |
| `application/json` | JSON |
| `application/yaml`, `application/x-yaml`, `text/yaml` | YAML (JSON is valid YAML) |

Query parameters:

| Parameter | Effect |
|---|---|
| `spec=0.3.0.dev0` or `0.2.0.dev0` | If the document is valid, also return it converted to that version, as `GET` on a model does |
| `format=json` or `yaml` | The form of the converted document: a JSON object or YAML text. Default: the form you sent |
| `report=true` | Add a [portability report](#portability-report) |

The response is `200` with `application/json` whether the document is valid
or not:

```json
{
  "valid": false,
  "specVersion": "0.3.0.dev0",
  "errors": [
    {
      "path": "relationships[0].to",
      "pointer": "/relationships/0/to",
      "code": "model_rule",
      "severity": "error",
      "message": "no dataset named \"customer\""
    }
  ],
  "warnings": [
    {
      "path": "datasets[0].fields[4].expression",
      "pointer": "/datasets/0/fields/4/expression",
      "code": "no_portable_expression",
      "severity": "warning",
      "message": "Field orders.shipping_city has no portable expression (sql or an OSSIE_SQL_2026 entry); only tools that read DUCKDB can use it"
    }
  ]
}
```

- `valid` is false when `errors` is not empty; warnings do not affect it.
- `specVersion` is the version the document declares, when it is a supported
  one (absent otherwise).
- `path` is written as in the editor and in conversion warnings; `pointer` is
  the same place as a JSON Pointer. Both are empty for the whole document.
- `code` is one of:

  | Code | Severity | Meaning |
  |---|---|---|
  | `unparsable` | error | Not a YAML or JSON document (or not JSON under a JSON media type), or past the nesting and node limits |
  | `schema_violation` | error | The version's JSON Schema rejects it, or the version is not supported |
  | `limit_exceeded` | error | More datasets, fields or metrics than the server accepts |
  | `model_rule` | error or warning | The structural rules above |
  | `no_portable_expression` | warning | A field or metric has neither `sql` nor an `OSSIE_SQL_2026` entry (the REST API draft's code) |

With `?spec=`, the response has a `conversion` member:

```json
"conversion": {
  "specVersion": "0.2.0.dev0",
  "format": "yaml",
  "document": "version: 0.2.0.dev0\nname: retail\n…",
  "warnings": [{ "path": "metrics[0].display_name", "message": "display_name has no place in 0.2.0.dev0 and is left out" }]
}
```

Its `warnings` are the [conversion warnings](#conversion-warnings). When the
document has errors, or cannot be expressed in that version (a relationship
that is not `ManyToOne`, for 0.2.0.dev0), there is no `document` and `error`
says why.

Request errors are RFC 9457 problems (`application/problem+json`), with this
server's error type in `code`:

```json
{ "type": "about:blank", "title": "Unsupported Media Type", "status": 415, "detail": "send the document as application/vnd.ossie+json, application/json or application/yaml", "code": "UnsupportedMediaType" }
```

| Status | When |
|---|---|
| `400` | Unknown `spec`, `format` or `report` value |
| `403` | A foreign `Origin` header (as for every `/ossie` endpoint) |
| `413` | The body is larger than `semantic.maxModelBytes` (1 MiB by default), the limit of a stored model |
| `415` | No `Content-Type`, or one not listed above |
| `429` | The address's rate limit (below); `Retry-After` says when to retry |
| `503` | Too many validations are running at once; retry after a second |

### Who may validate

Validation needs no sign-in, and credentials sent with it are not looked at.
It reads no model, table or object, calls no AIStor cluster and stores
nothing: it runs the checks of the schema that is already public at
`/ossie/v1/schema`, plus the structural rules. There is nothing to
authorize, and asking for credentials would cost an STS exchange per caller
for no protection.

What it costs is CPU, so it is bounded:

- the body may be at most `semantic.maxModelBytes`, and a document is
  refused past 64 levels of nesting or 200,000 YAML nodes, before any schema
  check;
- each client address may validate `semantic.serving.requestsPerMinute / 4`
  documents a minute (at least 10; 30 with the default 120), and these
  requests also count against the address's general `/ossie` limit;
- at most as many validations run at once as the server has CPUs (at least
  2); more are answered with `503`.

The endpoint exists only when serving is enabled (`semantic.serving.enabled`).
Callers that are signed in anyway, such as agents on the MCP endpoint, can
use the `validate_model` tool instead, which counts against their own
per-caller limit.

### MCP tool `validate_model`

| Argument | |
|---|---|
| `document` (required) | The document, as YAML or JSON text |
| `format` | `yaml` (default; also reads JSON) or `json` (checked as strict JSON). Also the form of the converted document |
| `spec` | Also return the document converted to this version, if it is valid |
| `report` | `true` adds the portability report |

An invalid document is not a tool error: `isError` is false and the
diagnostics say what is wrong (`isError` is true only for bad arguments).
The first text block holds the result as JSON, without the converted
document; with `spec`, the converted document follows as a second text
block, as `get_model` returns a model. `structuredContent` holds the whole
result, converted document included. An MCP request may be at most 1 MiB or
twice `semantic.maxModelBytes`, whichever is larger, so that a document
escaped in JSON fits.

```bash
curl -u "ossie-agent:$SECRET" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"validate_model","arguments":{"document":"version: 0.3.0.dev0\nname: m\ndatasets: []\n","report":true}}}' \
  $U/ossie/mcp
```

### Portability report

With `report=true` (REST) or `"report": true` (MCP), a document that passes
the schema gets a `portability` member. It says, for every field and metric
expression, whether a tool that knows only the portable language
(`OSSIE_SQL_2026`, the top-level `sql`) can use it:

```json
"portability": {
  "grade": "B",
  "portableShare": 0.9,
  "summary": {
    "total": 10, "portable": 8, "both": 1, "dialectOnly": 1,
    "fields":  { "total": 8, "OSSIE_SQL_2026": 7, "ANSI_SQL": 0, "other": 1 },
    "metrics": { "total": 2, "OSSIE_SQL_2026": 2, "ANSI_SQL": 0, "other": 0 },
    "dialects": { "DUCKDB": 1, "SNOWFLAKE": 1 }
  },
  "expressions": [
    { "kind": "field", "name": "orders.shipping_city", "path": "datasets[0].fields[4].expression",
      "form": "other", "category": "dialect_only", "dialects": ["DUCKDB"] }
  ],
  "extensions": { "total": 2, "share": 0.034, "on": { "model": 2 }, "vendors": { "DBT": 1, "SALESFORCE": 1 } }
}
```

- `form` is the most portable form an expression has, as upstream's
  `validation/validate.py --report` counts it: `OSSIE_SQL_2026` (a top-level
  `sql` or an `OSSIE_SQL_2026` entry), `ANSI_SQL` (an `ANSI_SQL` entry without
  either), or `other` (other dialects alone).
- `category` is `portable` (only the portable form), `both` (the portable
  form and dialect entries) or `dialect_only` (no portable form; for example
  the `DUCKDB` expressions the UI generates for struct leaves, since
  `OSSIE_SQL_2026` has no nested access). Every `dialect_only` expression is
  also a `no_portable_expression` warning.
- `dialects` names each dialect once: `OSSIE_SQL_2026` first for a top-level
  `sql`, then the entries in document order. An `OSSIE_SQL_2026` entry next to
  a top-level `sql` is left out, as upstream does.
- `summary.dialects` counts the expressions with an entry in each other
  dialect.
- `extensions` counts the `nonportable_extensions` entries
  (`custom_extensions` in 0.2.0.dev0): where they sit, from which vendors,
  and their share of the document's text (the length of keys and values),
  as upstream measures it.
- `grade` is `A` when every expression has a portable form, `B` from 90%,
  `C` from 75%, `D` from 50%, else `F`; `portableShare` is that part
  (1 for a model without expressions). Extensions do not change it.

Compared with upstream's `--report`: the counts by form, the dialect lists,
and the extension counts and share are the same (tested against its output
on upstream's examples). `category`, `summary.dialects`, `portableShare` and
`grade` are this server's additions (upstream prints counts, no grade), and
upstream lists only the expressions without a portable form, while this
report lists all. Scalars are measured as written, so a YAML number such as
`1e3` may measure slightly differently than in Python.

### Compared with the REST API draft

The Ossie REST API is a draft (apache/ossie#573, `POST /v1/validate`). This
endpoint follows it, except:

- **Path and authentication.** It is `/ossie/v1/validate`, beside this
  server's other `/ossie/v1` endpoints, and it is public; the draft names
  bearer authentication for every operation but `/config`.
- **Media types.** The draft takes `application/vnd.ossie+json` only; this
  endpoint also takes `application/json` and YAML, as the editor does.
- **Unparsable documents** are a `200` result with `valid: false` and an
  `unparsable` error (with the parser's message and line), as in the
  editor, rather than a `400`.
- **Diagnostics** carry `path` in this server's form (as in the editor and
  in `Ossie-Conversion-Warnings`), the draft's JSON Pointer as `pointer`, and
  a `severity`. Codes other than `no_portable_expression` are this server's.
- **`not_checked` is not reported.** Expressions in dialects that are not
  SQL (such as `DAX` or `MDX`), SQL syntax beyond references, parentheses and
  the `AGG` rules, and `nonportable_extensions` data are never checked; a
  valid result says nothing about them.
- **Additions:** `specVersion`, `conversion` (`?spec=`, `?format=`) and
  `portability` (`?report=`). Member names are camelCase, as in this
  server's other responses.
- **Errors** are RFC 9457 problems with an extra `code` member. `401` never
  occurs; `403` only for a foreign origin; `429` and `503` are this server's
  limits.

## Browsers

These endpoints are for programs. Requests that carry a foreign `Origin`
header are refused (DNS-rebinding protection), and no CORS headers are sent.
A browser opened on `/ossie/v1/models` may show a sign-in prompt, because the
server offers HTTP Basic.
