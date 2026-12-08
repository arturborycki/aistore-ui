package aistortest

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStagedCreate(t *testing.T) {
	c := newTestCatalog(t)
	code, out := call(t, c, "POST", "/wh1/namespaces/ns/tables", `{"name":"st","stage-create":true,
		"schema":{"type":"struct","fields":[{"id":1,"name":"id","type":"long","required":true}]},"properties":{"format-version":"3","owner":"x"}}`)
	if code != 200 || out["metadata-location"] != nil {
		t.Fatalf("stage: %d %v", code, out)
	}
	md := obj(out["metadata"])
	uuid, loc := md["table-uuid"].(string), md["location"].(string)
	// Staged: neither loadable nor listed.
	if code, _ := call(t, c, "GET", "/wh1/namespaces/ns/tables/st", ""); code != 404 {
		t.Fatalf("staged table loadable: %d", code)
	}
	if _, list := call(t, c, "GET", "/wh1/namespaces/ns/tables", ""); func() bool { b, _ := json.Marshal(list); return strings.Contains(string(b), `"st"`) }() {
		t.Fatalf("staged table listed: %v", list)
	}
	commit := func(reqs, uuid, loc string) (int, map[string]any) {
		return call(t, c, "POST", "/wh1/namespaces/ns/tables/st", `{"requirements":[`+reqs+`],"updates":[
			{"action":"assign-uuid","uuid":"`+uuid+`"},{"action":"upgrade-format-version","format-version":3},
			{"action":"add-schema","schema":{"type":"struct","schema-id":0,"fields":[{"id":1,"name":"id","type":"long","required":true}]}},
			{"action":"set-current-schema","schema-id":-1},{"action":"add-spec","spec":{"spec-id":0,"fields":[]}},{"action":"set-default-spec","spec-id":-1},
			{"action":"add-sort-order","sort-order":{"order-id":0,"fields":[]}},{"action":"set-default-sort-order","sort-order-id":-1},
			{"action":"set-location","location":"`+loc+`"},{"action":"set-properties","updates":{"owner":"x"}},
			{"action":"add-snapshot","snapshot":{"snapshot-id":7,"sequence-number":1,"timestamp-ms":1,"manifest-list":"`+loc+`/metadata/snap-7.avro","summary":{"operation":"append"},"first-row-id":0,"added-rows":5}},
			{"action":"set-snapshot-ref","ref-name":"main","type":"branch","snapshot-id":7}]}`)
	}
	if code, _ := commit(`{"type":"assert-table-uuid","uuid":"`+uuid+`"}`, uuid, loc); code != 400 {
		t.Fatalf("without assert-create: %d", code)
	}
	if code, _ := commit(`{"type":"assert-create"}`, "00000000-0000-0000-0000-000000000000", loc); code != 400 {
		t.Fatalf("other uuid: %d", code)
	}
	if code, _ := commit(`{"type":"assert-create"}`, uuid, loc+"x"); code != 400 {
		t.Fatalf("other location: %d", code)
	}
	if code, out := commit(`{"type":"assert-create"}`, uuid, loc); code != 200 {
		t.Fatalf("finalize: %d %v", code, out)
	}
	md = mdOf(t, c, "st")
	if md["table-uuid"] != uuid || mustNum(md["next-row-id"]) != 5 || mustNum(md["current-snapshot-id"]) != 7 || obj(md["properties"])["owner"] != "x" {
		t.Fatalf("created table: %v", md)
	}
	// Now it exists: assert-create fails.
	if code, _ := commit(`{"type":"assert-create"}`, uuid, loc); code != 409 {
		t.Fatalf("second create: %d", code)
	}
}
