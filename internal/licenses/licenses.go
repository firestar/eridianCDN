// Package licenses carries Eridian's own licence and the third-party licence notices of everything a
// release ships: Go modules, the Go standard library and runtime, and the npm
// packages in the embedded console. Packages install the same text.
//
// THIRD-PARTY-NOTICES.txt is generated: go run ./tools/notices (docs/release.md).
package licenses

import _ "embed"

// SPDX is the licence of Eridian itself; Source is where its code is.
const (
	SPDX   = "AGPL-3.0-only"
	Source = "https://github.com/firestar/eridianCDN"
)

// OwnFileName is the name of the licence text in every package.
const OwnFileName = "LICENSE"

// Own is the text of Eridian's licence, a copy of LICENSE in the
// repository's root (embed cannot read above this folder).
//
//go:embed LICENSE.txt
var Own string

// Summary is what `eridian licenses` prints before the notices.
const Summary = "Eridian is free software under the GNU Affero General Public License,\n" +
	"version 3 (" + SPDX + "). It comes without any warranty.\n" +
	"Licence text: the file LICENSE in every package. Source code: " + Source + "\n\n"

// FileName is the name the notices have in every package.
const FileName = "THIRD-PARTY-NOTICES.txt"

// Notices is the text `eridian licenses` prints.
//
//go:embed THIRD-PARTY-NOTICES.txt
var Notices string
