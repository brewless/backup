# The contract (copy)

These files are a **copy**. The source of truth is `docs/backups/` in the private repository `brewless/app`. There it is built against by the control plane, and changes there are reviewed together with both sides.

| File | What it is |
| --- | --- |
| `contract.md` | The agreement between the control plane and the runner: commands, variables, state bucket, reports, keys, retention rules |
| `threat-model.md` | Threats and their mitigations; tests refer to the ids (T-K1, T-P2, …) |
| `schemas/*.schema.json` | JSON Schema (draft-07) of `plan.json`, `env-snapshot.json`, `status.json`, the webhook reports, the requests and `recovery.json`. Where the text and a schema disagree, the schema wins |
| `examples/` | Valid documents; `examples/invalid/` holds documents each schema must refuse |

Copied from `brewless/app` at commit `a25df452` (branch `claude/bl-398-runner-per-environment`, 2 December 2026).

`go test ./internal/contract/` checks that every example passes or fails its schema as it should. The runner's own tests check that everything it writes matches the schemas: `status.json`, every report, `runs/*.json` and `recovery.json`. When the contract changes in `brewless/app`, copy the directory again and update the commit above. A change that breaks these tests is a change to the runner too.

If this copy and `brewless/app` differ, `brewless/app` is right, and this copy is out of date.

The section "Restore tests" of `contract.md`, T-R3 in `threat-model.md`, the `restore-test` and `restore.tested` parts of the schemas and their examples are from `brewless/app` at commit `a28994a0` (BL-402).
