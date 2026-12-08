package load

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/arturborycki/aistore-ui/backend/internal/load/source"
)

// TestShredReport: the load result says when shredding did nothing (values
// of mixed kinds: an object and an array) and when it typed whole values
// (all strings).
func TestShredReport(t *testing.T) {
	e := newEnv(t)
	e.h.Source = RealSource()
	e.createTable("report", 3, shredSchema(), nil)
	for _, c := range []struct{ data, want string }{
		{`{"id": 1, "grp": "a", "doc": {"population": 10, "tags": ["x"]}}
{"id": 2, "grp": "a", "doc": [1, 2]}
`, `[{"column":"doc","files":1,"totalFiles":1,"shreddedFiles":0}]`},
		{`{"id": 3, "grp": "a", "doc": "x"}
{"id": 4, "grp": "a", "doc": "y"}
`, `[{"column":"doc","files":1,"totalFiles":1,"shreddedFiles":1,"whole":["String"]}]`},
	} {
		plan := Plan{Format: source.NDJSON, Mapping: shredMapping(), LoadID: uuid.NewString(), ShredVariants: true}
		r := e.load("alice", "report", plan, []byte(c.data))
		if r.status != 200 {
			t.Fatalf("load: %s", r)
		}
		if got, _ := json.Marshal(r.result.Variants); string(got) != c.want {
			t.Errorf("variants: %s, want %s", got, c.want)
		}
	}
}
