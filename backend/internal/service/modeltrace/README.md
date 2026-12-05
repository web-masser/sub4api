# ModelTrace V6 in the Go service

`fingerprint-core.js.gz` contains the unmodified upstream UTF-8 scorer from
`xqy2006/ModelTrace`, commit `09a0ae5009d943aa6cb5dd3c914b83b7e70826ac`,
`static/fingerprint-core.js`. The MIT notice is in `../modeltrace_LICENSE`.
`go generate -run vendorcore` from the service package regenerates the asset
and verifies the upstream SHA-256. Normal builds and deployment do not need
the generator, Node.js or a network connection to load the scorer.

The updater fetches `refs/heads/main` and downloads the bank by the returned
immutable Git revision. It does not need the commit's file list or patches.
The supported contract is `absolute-dominance-v6-bank` with
`absolute_dominance_v6.portable.1`. Only bank **data** is hot-updated. A new
scoring algorithm requires review and a server build, not a remote script.

The gateway uses one response per diagnostic. With a V6 bank, it draws a
single challenge of 308–342 integers from the upstream V6 prompt pool; legacy
banks keep their existing prompt distribution. Compare against
`analyzeGlobalOutputs([answer], bank)` with the default operating point, not
the three-answer result or a softmax over in-library classes. A rejected
candidate is not a model attribution.

Existing V1 banks can still be restored. If a V6 download is malformed, its
portable schema is unknown, or its preflight score is invalid, the updater
does not replace the current snapshot or persist the rejected download.

The Windows release includes the existing gateway, admin UI and updater; it
does not restrict the gateway to API-key accounts or change OAuth account
scheduling. The Windows distribution preserves optional ticket harvesting.
When the active bank is V6, ticket issuance uses the same immutable bank selected
by its upstream challenge and only accepts a reference scorer `accept` decision
for the requested model before storing returned credentials. Rejected or
ambiguous V6 samples never yield reusable tickets. The feature remains governed
by its existing independent global, account, and model opt-ins.
The updater needs neither a new settings key nor a database migration.

For the offline integration test, set `MODELTRACE_V6_REFERENCE_BANK` to this
revision's `data/unified_bank.json` and run
`go test ./internal/service -run TestModelTraceV6ReferenceUpdateAndReload -count=1`
from the backend module. The test exercises refresh, persistence, offline
restore and both accepted and rejected reference outputs.
With the same fixture, `go test ./internal/handler/admin/modeltraceintegration -count=1`
checks the HTTP refresh action, the unchanged revision and the offline error
without contacting an external model, modifying a deployment or using credentials.
