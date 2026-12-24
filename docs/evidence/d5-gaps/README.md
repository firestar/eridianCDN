# DNS D5 gaps: evidence (branch r16-d5g, 2026-12-24)

- `aws-guide-optional-desktop.png` (1280x720), `aws-guide-optional-mobile.png`
  (375x812): console Accounts → Add cloud account → AWS → Prepare access, run
  against `tools/cloudfixture` (no cloud calls). "Optional permissions (1)"
  lists `ec2:ModifyNetworkInterfaceAttribute` "(optional, needed for
  nameserver servers)"; the IAM policy has a separate statement
  `EridianNameserver`; the notes explain it.
- Tests: `go test ./... -count=1` green; `vitest run src/cloud` 98 passed
  (`guides.test.ts` checks optional permissions against
  `permissions.json`, generated from `aws.NameserverPermissions()`);
  `internal/cloud` `TestReachAddressesNameserver` (reach role `dns` at
  `<host>:53` for planned nameservers).
- Windows MSI port 53 evidence: not recorded here; the Windows device was
  offline (last seen 2026-12-19). See the card's handoff.
