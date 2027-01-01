# Review rules

This is a Terraform provider for Hyper-V, built on `terraform-plugin-framework`. It runs PowerShell on the host, and that code must work on PowerShell 5.1 and 7.4. A schema or state fault reaches the state files of users.

Report as important:

- A CRUD method or `Configure` that breaks the framework contract: it does not remove a missing resource from state in `Read`, it does not guard `req.ProviderData == nil`, or it keeps per-call state on the resource struct.
- A renamed, removed, retyped, or restructured attribute without a new schema version and an `UpgradeState` step. If you are not sure that a change is breaking, report it.
- A secret attribute without `Sensitive: true`, or a new secret field name that the `tflog` mask in `internal/provider/provider.go` does not cover.
- A secret, a request or response body, or script input or output in a log field.
- A secret or script input in an error message. Script output (stdout and stderr) in an error is deliberate.
- Provider code that reads a credential from the environment outside `internal/provider/backend_select.go`. `internal/acctest`, `_test.go` files, and `hack/` read credentials by design.
- `log.Printf` or `fmt.Println` in provider code, which corrupts the plugin protocol.
- In `internal/scripts`: syntax or a cmdlet that PowerShell 5.1 does not have, a `DateTime` in JSON output without `.ToString('o')`, `ConvertTo-Json` without `-Depth`, `Write-Host` or other text on stdout besides the JSON, and input stored in `$args`.
- A script that expects `New-*`, `Set-*`, or `Remove-*` to succeed when run twice, with no explicit check.
- Drift or partial failure: `Create` that fails without saving the ID, `Delete` that fails when the resource is already gone, `Read` or import that leaves computed attributes unset.
- `RequiresReplace` that is missing on an attribute that cannot change in place, or present on one that can.
- A hand edit of `docs/resources`, `docs/data-sources`, or `docs/index.md`. `task generate` writes these files.

Report as a nit:

- A new resource without a test sweeper, or an acceptance test without `CheckDestroy` or with a host-wide name that is not random.
- A new attribute without `MarkdownDescription`.

Scripts do not set `StrictMode`, error preferences, or encoding. The provider prepends `internal/scripts/common/preamble.ps1` to each one, so do not report these as missing.

The shared workflow that `claude-code-review.yaml` calls sets the job conditions, permissions, concurrency, and credential scan. Do not report one as missing from the caller.

Do not report style, refactoring ideas, or what `golangci-lint`, PSScriptAnalyzer, or `task lint:comments` checks in CI.
