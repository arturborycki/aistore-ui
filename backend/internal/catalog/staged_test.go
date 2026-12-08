package catalog

import (
	"strings"
	"testing"
)

func TestValidateStagedCreateCommit(t *testing.T) {
	p := &Params{Warehouse: "shop", Namespace: []string{"sales"}, Name: "fresh"}
	staged := StagedTable{UUID: "41f282ac-25ff-4572-a41f-25ff41f282ac", Location: "s3://shop/sales/fresh",
		Properties: map[string]string{"write.data.path": "s3://shop/sales/fresh/data", "owner": "x"}}
	const schema = `{"type":"struct","schema-id":0,"fields":[{"id":1,"name":"id","type":"long","required":true}]}`
	body := func(reqs, extra string) string {
		return `{"identifier":{"namespace":["sales"],"name":"fresh"},"requirements":[` + reqs + `],"updates":[` +
			`{"action":"assign-uuid","uuid":"41f282ac-25ff-4572-a41f-25ff41f282ac"},` +
			`{"action":"upgrade-format-version","format-version":3},` +
			`{"action":"add-schema","schema":` + schema + `},{"action":"set-current-schema","schema-id":-1},` +
			`{"action":"add-spec","spec":{"spec-id":0,"fields":[]}},{"action":"set-default-spec","spec-id":-1},` +
			`{"action":"add-sort-order","sort-order":{"order-id":0,"fields":[]}},{"action":"set-default-sort-order","sort-order-id":-1},` +
			`{"action":"set-location","location":"s3://shop/sales/fresh"},` +
			`{"action":"set-properties","updates":{"write.data.path":"s3://shop/sales/fresh/data","owner":"x"}}` + extra + `]}`
	}
	create := `{"type":"assert-create"}`
	if err := ValidateStagedCreateCommit(p, []byte(body(create, "")), staged); err != nil {
		t.Fatalf("valid staged create refused: %v", err)
	}
	// The browser's route keeps refusing it.
	if ValidateTableCommit(p, []byte(body(create, ""))) == nil {
		t.Fatal("the proxy's validation accepts assign-uuid/set-location")
	}
	bad := map[string]string{
		"other uuid":        strings.Replace(body(create, ""), `"uuid":"41f282ac`, `"uuid":"51f282ac`, 1),
		"other location":    strings.Replace(body(create, ""), `"location":"s3://shop/sales/fresh"`, `"location":"s3://shop/elsewhere"`, 1),
		"no assert-create":  body(`{"type":"assert-table-uuid","uuid":"41f282ac-25ff-4572-a41f-25ff41f282ac"}`, ""),
		"extra requirement": body(create+`,{"type":"assert-current-schema-id","current-schema-id":0}`, ""),
		"no requirement":    body("", ""),
		"second location":   body(create, `,{"action":"set-location","location":"s3://shop/sales/fresh"}`),
		"managed property":  body(create, `,{"action":"set-properties","updates":{"write.data.path":"s3://shop/other"}}`),
		"default value":     body(create, `,{"action":"add-schema","schema":{"type":"struct","fields":[{"id":2,"name":"x","type":"int","required":false,"write-default":1}]}}`),
		"other table":       strings.Replace(body(create, ""), `"name":"fresh"`, `"name":"other"`, 1),
		"no identifier":     strings.Replace(body(create, ""), `"identifier":{"namespace":["sales"],"name":"fresh"},`, ``, 1),
	}
	for what, b := range bad {
		if err := ValidateStagedCreateCommit(p, []byte(b), staged); err == nil {
			t.Errorf("%s: accepted", what)
		}
	}
	if ValidateStagedCreateCommit(p, []byte(body(create, "")), StagedTable{}) == nil {
		t.Error("accepted without a staged table")
	}
}

func TestValidateCreateTableExported(t *testing.T) {
	p := &Params{Warehouse: "shop", Namespace: []string{"sales"}}
	if err := ValidateCreateTable(p, []byte(`{"name":"t1","schema":{"type":"struct","fields":[{"id":1,"name":"a","type":"long","required":false}]},"stage-create":true}`)); err != nil {
		t.Fatal(err)
	}
	if ValidateCreateTable(p, []byte(`{"name":"t1","location":"s3://x/y","schema":{"type":"struct","fields":[{"id":1,"name":"a","type":"long","required":false}]}}`)) == nil {
		t.Fatal("custom location accepted")
	}
}
