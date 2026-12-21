# Every region by default; credential region lists ignored (2026-12-21)

Fixture: `go run ./tools/cloudfixture -dir .fixture/cloud-regions -listen
127.0.0.1:7591 -mock-apis` (real adapters against the in-process mocks).
The mock-format credential files still name regions (AWS `regions`
`us-east-1, eu-central-1`, GCP `zones`), as an older install would; the
AWS mock offers 5 regions (3 enabled, 2 opt-in not enabled).

| Screen | File | Shows |
| --- | --- | --- |
| Cloud accounts, desktop 1280 | `desktop-accounts-list.png` | AWS Allow-lists: "all regions · m7i.large, t3.medium" |
| Account Settings, desktop | `desktop-aws-settings-legacy-note.png` | note: sizes copied into Allowed sizes; regions eu-central-1, us-east-1 are ignored; credential lists no longer read; "5 regions this account sees" |
| Allowed regions picker, desktop | `desktop-aws-all-regions.png` | all 5 regions (incl. us-west-2, af-south-1, ap-southeast-9) although the credential lists 2 |
| Add cloud account → Credentials, AWS / Azure / GCP, desktop | `desktop-add-{aws,azure,gcp}-credentials.png` | no Regions / Locations / Zones field; "Every region/location/zone the provider offers is available …" |
| Same, mobile 375 | `mobile-add-azure-credentials.png`, `mobile-add-gcp-credentials.png` | same, phone layout |
| Account Settings, mobile 375 | `mobile-aws-settings-legacy-note.png` | legacy note wraps cleanly |

Not shown in the browser: the one-time release of an `allowed_regions`
copy made by an older controller (needs a pre-1.1.1 store) and the Azure
Server options editor (fixture Azure account uses a configuration-file
credential). Both are covered by tests: `TestReleaseLegacyRegions`,
`TestCredentialRegionsIgnored`, `TestAzureOptionsVMSizesMoved`
(internal/cloud) and `azureOptions.test.ts`.
