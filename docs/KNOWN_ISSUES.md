# Known issues

Recorded at the time this public snapshot was cut. Nothing here is hidden or skipped.

## Known failing tests (skipped in source)

Verified on Go 1.27.3 / Linux (amd64) and Node 24. These predate the public snapshot. They are skipped in the test source with a pointer to this file, so `go test ./...` and CI are green and any *new* failure shows up. Remove the `t.Skip` lines to see them fail.

| Test | Package | Notes |
| --- | --- | --- |
| `TestClaudeExecMidLineOutcomeSafeguards` (subtest `partial missing delimiters`) | `internal/adapter` | A truncated stream line is reported as a failed result with no error. Open; not yet diagnosed. Only this subtest is skipped. |
| `TestZeroClawACPExecutionServerRequestCancelEvidence` | `internal/adapter` | Flaky (timing-dependent): failed in a repeated run of 10 on the unmodified source. Skipped as a whole. |
| `FRUNSetup web build ...` (4 tests) | `web/test` | These shell out to `/usr/bin/make` and skip themselves when it is absent. They pass where `make` is installed. |

## Security limitations (alpha)

- Native approval confirmation requires macOS with cgo (`internal/server/approval_authority_darwin.go`). On Linux and builds without cgo it fails closed: approval-gated actions return HTTP 403.
- No authentication or authorization. Anyone on localhost can use the API. Do not expose Eyrie to an untrusted network.
- No request-body size limits on the main dashboard API.
- Agent-generated HTML previews are sandboxed but not sanitized.
- The Cursor cloud adapter is fixture-tested only; it has no live HTTP client yet.
