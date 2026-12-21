## Eridian 1.1.9

1.1.9 upgrades 1.1.8 in place. Controllers and nodes keep their data.
Upgrade the controller first, then the edge servers that should use the
new cache-to-share option.

## New: save cached files to a share

Proxy services can save the files their edges cache into a share
(`cache.share`). When an edge fetches a cacheable response from the
origin, it also writes the file and a small metadata file into its share
folder. The share replicates them to the other members, so other zones
already have a copy. On a cache miss an edge serves its share copy when it
is still fresh (`X-Cache: HIT`, `X-Cache-Fill: share`) and revalidates it
with the origin when it is stale.

- The same responses as cache sync are never saved: cookies, private or
  no-store, requests with Authorization, non-200 answers and large files.
- Purges delete the matching share files, and the deletion replicates.
  Copies older than a purge are never served.
- A cap per edge (default 4 GiB) evicts the least recently used files that
  edge wrote.
- Set it in the service editor ("Save cached files to a share") or with
  `cache.share` in `eridian_delivery_draft_save`. The service page shows
  Written, Share hits, Dropped and Evicted counters, and the share page
  shows which service fills it.
- Edges that are not members of the share, or lack the agent role, are
  listed as warnings in the draft preview.
- Using it together with cache sync copies each file across regions twice;
  turn cache sync off for a service that saves to a share.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.9. It will follow once it
  has been tested on a Windows device.
