Conformance fixtures from https://github.com/apache/ossie (licensed to the
Apache Software Foundation under the Apache License 2.0):

- `upstream/` holds the semantic-model examples of `examples/` at commit
  `66438e7743da79b1552451c804a28795091598fe` (2026-12-07), copied unchanged.
  Each must parse, validate without errors and round-trip
  (`TestUpstreamExamples`). The ontology and mapping documents of
  `examples/` are not semantic models and are not copied.
- `tpcds_semantic_model-0.2.0.dev0.yaml` is `examples/tpcds_semantic_model.yaml`
  as it was in 0.2.0.dev0, before apache/ossie#691. It tests reading and
  upgrading legacy documents.
