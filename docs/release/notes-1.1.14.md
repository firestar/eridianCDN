## Eridian 1.1.14

1.1.14 upgrades 1.1.13 in place. Controllers and nodes keep their data.
Upgrade the controller first, then the nodes. Most fixes are in the edge and
lookup servers, so they take effect on a server once it is upgraded.

This release fixes problems found by testing every delivery flow end to end.
There are no new settings.

## Origins and cache

- A response the origin breaks off is no longer passed on as a complete file.
  The client sees a failed download.
- An origin endpoint that keeps breaking off files is marked down, and the next
  endpoint takes over. An origin that stalls while a file is being cached also
  fails over.
- Purging `/dir/` now also purges its index document (`/dir/index.html`), and
  the other way round.
- A request made after a purge no longer gets the old content from a download
  that was already running.
- Range requests and resumed downloads work for files that are not cached, for
  example above `max_object_bytes`, when the origin supports ranges.
- `%2F` in a URL reaches upstream origins unchanged and has its own cache entry.
- Uncached downloads end after 10 minutes without data from the origin. Slow
  clients are not affected.

## Servers

- An edge or lookup that restarts while the controller is down keeps serving
  for the rest of the policy lifetime. Before, it could refuse every request
  until the controller was back.
- After a drain or the start of maintenance, an edge serves clients already
  sent to it for 10 more seconds, so the change does not cause errors. Hold
  still stops new requests at once.

## Console

- "Ready edges" and the service status count only edge servers that are meant to
  serve. Lookup servers and excluded servers no longer cause "Partly serving".
- When a domain or another list entry is refused, the form opens the right step
  and marks the field.
- A refused name or domain no longer shows the ID of a service the user may not
  see.
- A rolled back rollout shows the stage it reached. The plan warns when the
  first stage contains only servers that serve no clients.
- The review step says clearly when a new proxy service caches nothing.
- Phone layout: row actions and the service status stay on screen.
- Testing a URL of a proxy zone no longer shows an error about missing files.
- Cancelling a trial listen address waits until the address is really closed.

## API

- `GET /api/v1/services` has a new field `rollouts`: the latest rollout ID per
  listed service.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.14. It will follow once it
  has been tested on a Windows device.
