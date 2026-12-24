// Package licenses carries the third-party licence notices of everything a
// release ships: Go modules, the Go standard library and runtime, and the npm
// packages in the embedded console. Packages install the same text.
//
// THIRD-PARTY-NOTICES.txt is generated: go run ./tools/notices (docs/release.md).
package licenses

import _ "embed"

// FileName is the name the notices have in every package.
const FileName = "THIRD-PARTY-NOTICES.txt"

// Notices is the text `eridian licenses` prints.
//
//go:embed THIRD-PARTY-NOTICES.txt
var Notices string
