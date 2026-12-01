# Model metadata

Read the root AGENTS.md.

- Keep metadata static and deterministic. No network or background refresh.
- Never edit `context_windows_gen.go`. Run `go generate ./internal/modelmeta/`.
- Put entries that models.dev lacks in `overrides.json`.
- Run the generator only by hand or in the `modelmeta-refresh` workflow.
- The generator keeps the window and facts of a model that models.dev drops, and marks its info row unlisted. Never delete such an entry.
- Keep zero unavailable for non-chat models. Zero means unknown.
- Keep provider-family matching explicit. Preserve dated variants and aliases.
- An unknown model returns no window. Hold no default window here; the model API backend owns it.
- Guess no capability from a model-name substring.
- Keep Bifrost namespace stripping aligned with context-window lookup.
- Pin refs, variants, near misses, and unknown families with an `e2e/` contract row. Add no test here unless `testdata/test-exceptions.txt` lists the file.
