package load

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/apache/iceberg-go/table"

	icebergio "github.com/apache/iceberg-go/io"

	"github.com/arturborycki/aistore-ui/backend/internal/aistor"
	"github.com/arturborycki/aistore-ui/backend/internal/catalog"
	"github.com/arturborycki/aistore-ui/backend/internal/session"
)

// maxTableResponse bounds a LoadTable or CommitTable response.
const maxTableResponse = 64 << 20

// writeProps tune iceberg-go's writer for this load. They are added to the
// loaded metadata in memory only and are never part of a commit (§5).
var writeProps = map[string]string{
	"write.parquet.row-group-limit": "65536",
	// The load retries commits itself (job.commit), so it can renumber v3
	// row ids and resolve unknown outcomes; iceberg-go must not retry.
	table.CommitNumRetriesKey: "0",
	// Variants are written unshredded unless the load asks for shredding
	// (Plan.ShredVariants, shreddingTable), whatever the table says.
	table.ParquetShredVariantsKey: "false",
}

// tableCatalog is iceberg-go's table.CatalogIO over the BFF's catalog path:
// the user's credentials, and every commit body checked by the same
// validation as a commit from the browser.
type tableCatalog struct {
	client    *aistor.Client
	send      sendFunc
	requestID string
	params    *catalog.Params
	io        *objectIO
	// tune adds writeProps to loaded metadata (data requests only).
	tune bool
	// schemaID and specID, when set, are asserted on every commit, so a load
	// never lands on a table whose schema or partitioning moved on.
	schemaID, specID *int
	// create, when set, makes every commit the one that finalizes a staged
	// create (create and load): requirement assert-create, and the table's
	// creating updates before iceberg-go's snapshot updates.
	create *stagedCreate

	mu       sync.Mutex
	commits  int
	lastBody []byte
}

var _ table.CatalogIO = (*tableCatalog)(nil)

func (k *tableCatalog) segments() []string {
	return []string{k.params.Warehouse, "namespaces", strings.Join(k.params.Namespace, "\x1f"), "tables", k.params.Name}
}

func (k *tableCatalog) ident() table.Identifier {
	return append(slices.Clone(k.params.Namespace), k.params.Name)
}

func (k *tableCatalog) do(ctx context.Context, method string, body []byte, op, action string) ([]byte, error) {
	return k.doAt(ctx, k.segments(), method, body, op, action)
}

func (k *tableCatalog) doAt(ctx context.Context, segments []string, method string, body []byte, op, action string) ([]byte, error) {
	r := &aistor.Request{Method: method, Segments: segments, Body: body, RequestID: k.requestID}
	resp, err := k.send(ctx, func(c *session.Credentials) (*http.Response, error) { return k.client.Do(ctx, c, r) })
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, readUpstreamError(resp, op, action, k.params.NamespaceString()+"."+k.params.Name)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTableResponse+1))
	if err == nil && len(data) > maxTableResponse {
		err = errors.New("catalog response too large")
	}
	return data, err
}

// loadRaw returns the LoadTable response.
func (k *tableCatalog) loadRaw(ctx context.Context) ([]byte, error) {
	return k.do(ctx, http.MethodGet, nil, "GetTable", "s3tables:GetTable")
}

func (k *tableCatalog) LoadTable(ctx context.Context, _ table.Identifier) (*table.Table, error) {
	data, err := k.loadRaw(ctx)
	if err != nil {
		return nil, err
	}
	return k.toTable(data)
}

type tableResponse struct {
	MetadataLoc string          `json:"metadata-location"`
	Metadata    json.RawMessage `json:"metadata"`
}

// parseMetadata parses a LoadTable/CommitTable response, adding writeProps
// to the properties when tune is set.
func parseMetadata(data []byte, tune bool) (table.Metadata, string, error) {
	var r tableResponse
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, "", fmt.Errorf("catalog response: %w", err)
	}
	if len(r.Metadata) == 0 {
		return nil, "", errors.New("catalog response has no table metadata")
	}
	if tune {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(r.Metadata, &m); err != nil {
			return nil, "", err
		}
		props := map[string]string{}
		if raw, ok := m["properties"]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &props); err != nil {
				return nil, "", err
			}
		}
		for key, v := range writeProps {
			props[key] = v
		}
		// Level 1 keeps zstd fast; other codecs keep their own defaults.
		if codec := props["write.parquet.compression-codec"]; codec == "" || strings.EqualFold(codec, "zstd") {
			props["write.parquet.compression-level"] = "1"
		}
		m["properties"], _ = json.Marshal(props)
		r.Metadata, _ = json.Marshal(m)
	}
	meta, err := table.ParseMetadataBytes(r.Metadata)
	if err != nil {
		return nil, "", fmt.Errorf("table metadata: %w", err)
	}
	return meta, r.MetadataLoc, nil
}

func (k *tableCatalog) toTable(data []byte) (*table.Table, error) {
	meta, loc, err := parseMetadata(data, k.tune)
	if err != nil {
		return nil, err
	}
	if k.io != nil {
		if k.io.location != "" && strings.TrimSuffix(k.io.location, "/") != strings.TrimSuffix(meta.Location(), "/") {
			return nil, fmt.Errorf("the table location changed during the load")
		}
		k.io.location = meta.Location()
	}
	return table.New(k.ident(), meta, loc, func(context.Context) (icebergio.IO, error) { return k.io, nil }, k), nil
}

// CommitTable sends iceberg-go's requirements and updates through the same
// validation as a browser commit. A 409 is a conflict iceberg-go retries; a
// 4xx other than that is a rejection; anything else (5xx, a lost response)
// leaves the outcome unknown, which the caller resolves by looking for the
// load id (§7).
func (k *tableCatalog) CommitTable(ctx context.Context, id table.Identifier, reqs []table.Requirement, updates []table.Update) (table.Metadata, string, error) {
	if k.create != nil {
		return k.commitStagedCreate(ctx, id, updates)
	}
	have := map[string]bool{}
	for _, r := range reqs {
		have[r.GetType()] = true
	}
	if k.schemaID != nil && !have["assert-current-schema-id"] {
		reqs = append(slices.Clone(reqs), table.AssertCurrentSchemaID(*k.schemaID))
	}
	if k.specID != nil && !have["assert-default-spec-id"] {
		reqs = append(slices.Clone(reqs), table.AssertDefaultSpecID(*k.specID))
	}
	body := map[string]any{
		"identifier":   map[string]any{"namespace": id[:len(id)-1], "name": id[len(id)-1]},
		"requirements": reqs,
		"updates":      updates,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, "", errors.Join(table.ErrCommitRejected, err)
	}
	if err := catalog.ValidateTableCommit(k.params, raw); err != nil {
		return nil, "", errors.Join(table.ErrCommitRejected, fmt.Errorf("commit refused by the BFF's validation: %w", err))
	}
	return k.sendCommit(ctx, raw)
}

// sendCommit sends one validated commit body.
func (k *tableCatalog) sendCommit(ctx context.Context, raw []byte) (table.Metadata, string, error) {
	k.mu.Lock()
	k.commits++
	k.lastBody = raw
	k.mu.Unlock()
	data, err := k.do(ctx, http.MethodPost, raw, "CommitTable", "s3tables:UpdateTable")
	if err != nil {
		var ue *upstreamError
		if errors.As(err, &ue) {
			switch {
			case ue.Status == http.StatusConflict:
				return nil, "", errors.Join(table.ErrCommitFailed, err)
			case ue.Status >= 400 && ue.Status < 500:
				return nil, "", errors.Join(table.ErrCommitRejected, err)
			}
		}
		return nil, "", err
	}
	t, err := k.toTable(data)
	if err != nil {
		// Committed, but the response is unusable: the caller reloads.
		return nil, "", fmt.Errorf("commit response: %w", err)
	}
	return t.Metadata(), t.MetadataLocation(), nil
}
