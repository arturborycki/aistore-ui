package aistortest

import (
	"net/http"
	"strings"
	"time"
)

// finalizeStaged applies the commit that creates a staged table (a table
// created with stage-create: true, which is neither listed nor loadable).
// As the Iceberg REST reference server (CatalogHandlers.create), the
// metadata is built from empty with the commit's updates, and the only
// valid requirement is assert-create. Like AIStor, which manages them, the
// uuid and location stay the ones the stage-create assigned: assign-uuid
// and set-location must repeat them.
func (c *Catalog) finalizeStaged(w http.ResponseWriter, r *http.Request, ns *nsState, st *tableState) {
	body, err := readGeneric(r)
	if err != nil {
		writeCommitErr(w, err)
		return
	}
	create := false
	for _, rq := range arr(body["requirements"]) {
		if obj(rq)["type"] != "assert-create" {
			writeCommitErr(w, bad("a staged table is created by a commit whose only requirement is assert-create, not %v", obj(rq)["type"]))
			return
		}
		create = true
	}
	if !create {
		iceErr(w, 404, "NoSuchTableException", "table does not exist: "+strings.Join(append(append([]string{}, ns.levels...), st.name), "."))
		return
	}
	loc := st.metadata["location"]
	md := map[string]any{
		"format-version": int64(1), "table-uuid": st.uuid, "location": loc, "last-sequence-number": int64(0),
		"last-updated-ms": time.Now().UnixMilli(), "last-column-id": int64(0),
		"schemas": []any{}, "current-schema-id": int64(-1),
		"partition-specs": []any{}, "default-spec-id": int64(-1), "last-partition-id": int64(999),
		"sort-orders": []any{}, "default-sort-order-id": int64(-1),
		"properties": map[string]any{}, "current-snapshot-id": int64(-1), "refs": map[string]any{},
		"snapshots": []any{}, "snapshot-log": []any{}, "metadata-log": []any{},
	}
	var rest []any
	for _, u := range arr(body["updates"]) {
		up := obj(u)
		switch up["action"] {
		case "assign-uuid":
			if up["uuid"] != st.uuid {
				writeCommitErr(w, bad("assign-uuid %v is not the staged table's uuid", up["uuid"]))
				return
			}
		case "set-location":
			if up["location"] != loc {
				writeCommitErr(w, bad("set-location %v is not the staged table's location", up["location"]))
				return
			}
		default:
			rest = append(rest, u)
		}
	}
	if err := applyTableUpdates(md, rest); err != nil {
		writeCommitErr(w, err)
		return
	}
	for _, k := range []string{"current-schema-id", "default-spec-id", "default-sort-order-id"} {
		if mustNum(md[k]) < 0 {
			writeCommitErr(w, bad("the commit does not create a complete table: %s is not set", k))
			return
		}
	}
	st.metadata = normalize(md).(map[string]any)
	if ns.tbl == nil {
		ns.tbl = map[string]*tableState{}
	}
	ns.tbl[st.name] = st
	delete(ns.staged, st.name)
	ns.recompute()
	writeJSON(w, 200, map[string]any{"metadata": st.metadata, "metadata-location": st.metaLoc})
}
