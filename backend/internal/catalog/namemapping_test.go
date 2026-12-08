package catalog

import (
	"strings"
	"testing"
)

// The name mapping lists every column, so it may be longer than other
// property values (adding Parquet files sets it, docs/DATA_LOADING.md §3.3).
func TestValidateTableCommitNameMappingSize(t *testing.T) {
	p := &Params{Warehouse: "shop", Namespace: []string{"sales"}, Name: "orders"}
	commit := func(key, value string) []byte {
		return []byte(`{"identifier":{"namespace":["sales"],"name":"orders"},"requirements":[],"updates":[{"action":"set-properties","updates":{"` +
			key + `":"` + value + `"}}]}`)
	}
	long := strings.Repeat("x", 100<<10)
	if err := ValidateTableCommit(p, commit(NameMappingProperty, long)); err != nil {
		t.Fatalf("a 100 KiB name mapping was refused: %v", err)
	}
	if ValidateTableCommit(p, commit(NameMappingProperty, strings.Repeat("x", maxNameMappingBytes+1))) == nil {
		t.Fatal("a name mapping over the limit was accepted")
	}
	if ValidateTableCommit(p, commit("owner", long)) == nil {
		t.Fatal("another long property was accepted")
	}
}
