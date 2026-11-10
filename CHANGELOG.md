# Changelog

All notable changes to `nebula` and `internal/nodegraph` are documented in this file.

## [Unreleased]

### Added (2026-11-10 — Milestone 1: Spec and Model)
- `internal/nodegraph`: declarative `Spec` v1 model (`nodes`, `edges`, `groups`, reserved `inlets`/`outlets` and `graph/` namespace for flatten-at-load subgraphs).
- `internal/nodegraph`: static port type system (`bytes`, `string`, `number`, `bool`, `json`, `table`, `document`, `frame`, `texture`, `event`, `any`, plus `<param>` specializations) and explicit conservative `CheckCompatibility` coercion table.
- `internal/nodegraph`: `Registry`, `TypeDef`, `CapabilityRule` (including `HostFromURLParam` hostname scope checks and `ntbrowser`-aligned wildcard rules), and `BackendProfile` validation with deterministic Kahn topological sorting and cycle reporting.
- `internal/nodegraph`: strict, bounded YAML and JSON parsers and diff-stable canonical encoders, embedded Draft 2020-12 JSON Schema (`SchemaV1JSON`), transactional headless editing API (`ApplyEdits`), and runtime-aware `Diff`.
- `cmd/nebula`: `fmt`, `diff`, `schema`, and `version` subcommands.
- `examples/m1-hn-spec`: runnable Hacker News spec validation, headless edit, and structural diff demonstration.
