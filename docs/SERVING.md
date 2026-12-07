# Serving semantic models to tools and agents

The UI can serve the Apache Ossie semantic models in the catalog to BI tools,
scripts and AI agents. It has a read-only REST API under `/ossie/v1` and an MCP
server at `/ossie/mcp`.

- **Every read uses the caller's own AIStor credentials.** The UI exchanges the
  caller's token or access key with AIStor STS, exactly as at sign-in, and reads
  the model objects with the result. What a caller may read is decided by its
  AIStor policy, not by the UI.
- **Nothing can be changed** through these endpoints.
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
| `POST /ossie/mcp` | MCP server (Streamable HTTP, JSON responses) with the tools `list_models`, `get_model` (arguments `format` and `spec`; conversion warnings as below) and `search_semantics` |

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

## Browsers

These endpoints are for programs. Requests that carry a foreign `Origin`
header are refused (DNS-rebinding protection), and no CORS headers are sent.
A browser opened on `/ossie/v1/models` may show a sign-in prompt, because the
server offers HTTP Basic.
