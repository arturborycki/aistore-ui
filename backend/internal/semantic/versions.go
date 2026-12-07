package semantic

import (
	"bytes"
	_ "embed"
	"fmt"
	"slices"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Supported Apache Ossie spec versions. Upstream has published neither as a
// release: 0.3.0.dev0 replaces 0.2.0.dev0, and both are still changing, so
// each is pinned to an upstream commit (see spec/README.md).
const (
	Version02 = "0.2.0.dev0"
	Version03 = "0.3.0.dev0"
	// SpecVersion is the newest supported version, the default for new models.
	SpecVersion = Version03
)

// SupportedVersions lists the versions this package reads and writes, newest first.
var SupportedVersions = []string{Version03, Version02}

var (
	//go:embed spec/ossie-schema-0.3.0.dev0.json
	schema03 []byte
	//go:embed spec/ossie-schema-0.2.0.dev0.json
	schema02 []byte
	// The 0.2.0.dev0 schema as of September 2026, which earlier releases of
	// this UI validated against. Documents that only pass it are still read.
	//go:embed spec/ossie-schema-0.2.0.dev0-early.json
	schema02early []byte
)

// specInfo describes one supported version.
type specInfo struct {
	// schemas are tried in order; a document is valid if any accepts it.
	schemas [][]byte
	// schemaURL is a pinned, editor-friendly link to the version's schema.
	schemaURL string
}

var specs = map[string]specInfo{
	Version03: {
		schemas:   [][]byte{schema03},
		schemaURL: "https://raw.githubusercontent.com/apache/ossie/66438e7743da79b1552451c804a28795091598fe/core-spec/ossie-schema.json",
	},
	Version02: {
		schemas:   [][]byte{schema02, schema02early},
		schemaURL: "https://raw.githubusercontent.com/apache/ossie/21e849da3bc207c03e79efa2a0f21b325fe3bf86/core-spec/ossie-schema.json",
	},
}

// Supported reports whether version is one this package reads and writes.
func Supported(version string) bool { return slices.Contains(SupportedVersions, version) }

// SchemaFor returns the JSON Schema of version (the current one of a pinned
// pair), and false for an unsupported version.
func SchemaFor(version string) ([]byte, bool) {
	s, ok := specs[version]
	if !ok {
		return nil, false
	}
	return s.schemas[0], true
}

// SchemaURL returns the pinned schema link written into documents of version.
func SchemaURL(version string) string { return specs[version].schemaURL }

var (
	compileMu sync.Mutex
	compiled  = map[*byte]*jsonschema.Schema{}
)

// compile compiles (once) the schema document doc.
func compile(doc []byte) (*jsonschema.Schema, error) {
	compileMu.Lock()
	defer compileMu.Unlock()
	if s, ok := compiled[&doc[0]]; ok {
		return s, nil
	}
	parsed, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	// Every version declares the same $id; one compiler per document keeps them apart.
	const url = "https://github.com/apache/ossie/core-spec/ossie-schema.json"
	if err := c.AddResource(url, parsed); err != nil {
		return nil, err
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("compile Ossie schema: %w", err)
	}
	compiled[&doc[0]] = s
	return s, nil
}
