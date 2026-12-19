// Package console embeds the built React/TypeScript Graphite console (source
// in web/, built with `npm --prefix web run build` into dist/) and serves it
// from the controller listener. Everything is same-origin and embedded, so the
// console loads with no network access beyond the controller itself.
package console
