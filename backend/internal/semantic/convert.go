package semantic

import (
	"fmt"
	"strings"
)

// Convert returns a copy of m in spec version to, with notes about anything
// that changed beyond the renaming the versions require. It fails when m uses
// something the target version cannot express.
//
// 0.2.0.dev0 → 0.3.0.dev0: custom_extensions become nonportable_extensions
// and expression.dialects nonportable_dialects (both on output); extension
// data becomes an object (a string that holds a JSON object becomes that
// object, any other string is kept as {"value": …}).
//
// 0.3.0.dev0 → 0.2.0.dev0: the reverse; a relationship that is not
// many-to-one cannot be expressed.
func Convert(m *Model, to string) (*Model, []Problem, error) {
	if !Supported(to) {
		return nil, nil, fmt.Errorf("version must be one of %s, not %q", strings.Join(SupportedVersions, ", "), to)
	}
	c := clone(m)
	from := c.Version
	c.Version = to
	if from == to {
		return c, nil, nil
	}
	var notes []Problem
	switch to {
	case Version03:
		eachExtensionPath(c, func(path string, exts []Extension) {
			for i := range exts {
				obj, kept := dataObject(exts[i].Data)
				if !kept {
					notes = append(notes, warningAt(fmt.Sprintf("%s[%d].data", path, i), "the %s extension data is not a JSON object; it is kept as {\"value\": …}", exts[i].VendorName))
				}
				exts[i].Data = obj
			}
		})
	case Version02:
		var bad []string
		for i, r := range c.Relationships {
			switch r.Cardinality {
			case "", "ManyToOne":
				c.Relationships[i].Cardinality = ""
			default:
				bad = append(bad, r.Name+" ("+r.Cardinality+")")
			}
		}
		if len(bad) > 0 {
			return nil, nil, fmt.Errorf("%s cannot express relationship cardinality other than ManyToOne: %s", Version02, strings.Join(bad, ", "))
		}
	}
	return c, notes, nil
}

// eachExtensionPath calls fn with every extension list of m and its path.
func eachExtensionPath(m *Model, fn func(path string, exts []Extension)) {
	const key = "nonportable_extensions"
	fn(key, m.Extensions)
	metrics := func(prefix string, ms []Metric) {
		for i := range ms {
			fn(fmt.Sprintf("%smetrics[%d].%s", prefix, i, key), ms[i].Extensions)
		}
	}
	for i := range m.Datasets {
		d := &m.Datasets[i]
		p := fmt.Sprintf("datasets[%d].", i)
		fn(p+key, d.Extensions)
		for j := range d.Fields {
			fn(fmt.Sprintf("%sfields[%d].%s", p, j, key), d.Fields[j].Extensions)
		}
		metrics(p, d.Metrics)
	}
	for i := range m.Relationships {
		fn(fmt.Sprintf("relationships[%d].%s", i, key), m.Relationships[i].Extensions)
	}
	metrics("", m.Metrics)
}
