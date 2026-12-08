package aistortest

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Scale describes a large namespace for browser tests of big catalogs.
type Scale struct {
	Tables int // small tables named t00000, t00001, …
	Views  int // views named v00000, v00001, …
	// Files > 0 adds the table "bulk_files" whose first snapshot writes
	// that many data files, spread over up to 1 500 partitions.
	Files int
	// Columns > 0 adds the table "wide_columns" with that many more
	// top-level columns in its current schema.
	Columns int
}

// SeedScale creates warehouse wh (if needed) and namespace ns in it with the
// entries of s. Only "bulk_files" gets manifests; the other tables are for
// listings (opening one works, its file views are empty).
func (c *Catalog) SeedScale(objs *ObjectStore, wh string, ns []string, s Scale) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	w, ok := c.warehouses[wh]
	if !ok {
		w = newWarehouse(wh, time.Now().Add(-24*time.Hour), nil)
		c.warehouses[wh] = w
		objs.CreateBucket(wh, true)
	}
	for i := 1; i <= len(ns); i++ {
		k := strings.Join(ns[:i], "\x1f")
		if _, ok := w.namespaces[k]; !ok {
			w.namespaces[k] = &nsState{levels: ns[:i], properties: map[string]string{}, tbl: map[string]*tableState{}, views: map[string]*viewState{}}
		}
	}
	n := w.namespaces[strings.Join(ns, "\x1f")]
	if n.tbl == nil {
		n.tbl = map[string]*tableState{}
	}
	if n.views == nil {
		n.views = map[string]*viewState{}
	}
	for i := 0; i < s.Tables; i++ {
		name := fmt.Sprintf("t%05d", i)
		n.tbl[name] = newTable(wh, n.levels, name, int64(1000+i), int64(1<<20+i), i)
	}
	for i := 0; i < s.Views; i++ {
		name := fmt.Sprintf("v%05d", i)
		n.views[name] = newView(wh, n.levels, name, strings.Join(n.levels, ".")+".t00000")
	}
	if s.Files > 0 {
		// ix 1: format v3, one partition spec (day of a timestamp).
		t := newTable(wh, n.levels, "bulk_files", int64(s.Files)*1000, int64(s.Files)<<20, 1)
		t.bulkFiles = s.Files
		n.tbl[t.name] = t
		if err := writeTableManifests(objs, wh, t); err != nil {
			return err
		}
		for path, b := range t.extra {
			objs.Put(wh, strings.TrimPrefix(path, "s3://"+wh+"/"), b)
		}
	}
	if s.Columns > 0 {
		t := newTable(wh, n.levels, "wide_columns", 100_000, 1<<30, 1)
		schemas := t.metadata["schemas"].([]any)
		last := schemas[len(schemas)-1].(map[string]any)
		fields := last["fields"].([]any)
		id := int(mustInt(t.metadata["last-column-id"].(json.Number)))
		types := []string{"double", "string", "long", "boolean"}
		for i := 0; i < s.Columns; i++ {
			id++
			fields = append(fields, prim(id, fmt.Sprintf("c%05d", i), types[i%len(types)], false, ""))
		}
		last["fields"] = fields
		t.metadata["last-column-id"] = id
		t.metadata = normalize(t.metadata).(map[string]any)
		n.tbl[t.name] = t
		if err := writeTableManifests(objs, wh, t); err != nil {
			return err
		}
	}
	n.recompute()
	return nil
}

// DropWarehouse removes a warehouse and everything in it (test cleanup).
func (c *Catalog) DropWarehouse(wh string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.warehouses, wh)
}
