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
// 0.3.0.dev0 → 0.2.0.dev0: the reverse (extension data becomes JSON text,
// and {"value": s} becomes s again when s is a string that is not a JSON
// object, so data round-trips both ways); display_name and extended_metadata
// of fields and metrics are dropped (each with a note), and a relationship
// that is not many-to-one cannot be expressed.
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
		eachPresentation(c, func(path, prop string) {
			notes = append(notes, warningAt(path+"."+prop, "%s has no place in %s and is left out", prop, Version02))
		})
		stripPresentation(c)
	}
	return c, notes, nil
}

// eachPresentation calls fn with the path of every field and metric of m and
// each 0.3.0.dev0 presentation property it sets (display_name,
// extended_metadata).
func eachPresentation(m *Model, fn func(path, prop string)) {
	visit := func(path, display string, meta bool) {
		if display != "" {
			fn(path, "display_name")
		}
		if meta {
			fn(path, "extended_metadata")
		}
	}
	for i := range m.Datasets {
		d := &m.Datasets[i]
		for j, f := range d.Fields {
			visit(fmt.Sprintf("datasets[%d].fields[%d]", i, j), f.DisplayName, f.ExtendedMetadata != nil)
		}
		for j, x := range d.Metrics {
			visit(fmt.Sprintf("datasets[%d].metrics[%d]", i, j), x.DisplayName, x.ExtendedMetadata != nil)
		}
	}
	for i, x := range m.Metrics {
		visit(fmt.Sprintf("metrics[%d]", i), x.DisplayName, x.ExtendedMetadata != nil)
	}
}

// stripPresentation removes display_name and extended_metadata from m.
func stripPresentation(m *Model) {
	metrics := func(ms []Metric) {
		for i := range ms {
			ms[i].DisplayName, ms[i].ExtendedMetadata = "", nil
		}
	}
	for i := range m.Datasets {
		d := &m.Datasets[i]
		for j := range d.Fields {
			d.Fields[j].DisplayName, d.Fields[j].ExtendedMetadata = "", nil
		}
		metrics(d.Metrics)
	}
	metrics(m.Metrics)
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
