## Eridian 1.2.0

1.2.0 upgrades 1.1.14 in place. Controllers and nodes keep their data.
**Upgrade in this order: controller, lookups, edges. Only then turn on signed
links or access rules.** A server that is not upgraded stops serving a protected
service, and also the service above it on the same domain. The preview names
these servers before you publish.

A controller on 1.2.0 cannot go back to an older version with the same database.
Make a backup before you upgrade.

Everything new is off for existing services. New services made in the console
start with compression on, and proxy services also pass on the security headers
of the origin.

## New for services

- **Compression.** Text files are sent as gzip or Brotli to browsers that
  support it. The first request gets the plain file, later ones the small copy.
  Archives are never changed.
- **Response headers and CORS.** Set or remove headers, pass on the origin's
  security headers, HSTS, and answer CORS preflight requests at the edge.
- **Kept 404s and permanent redirects**, for as long as you choose. They are
  held in memory only.
- **Signed links** that expire, for one file or a folder, with two keys so that
  you can change the key without breaking links. Create them in the console,
  through the API or MCP, with `eridian sign-url`, or in your own application.
- **IP and country rules**, and a **rate limit** per client. The limit is counted
  on each server separately; it is not DDoS protection.
- **Path rules**: another cache time, no caching, headers or a redirect by path.
- **Access logs** per service, off by default. They stay on the edge, shorten
  client addresses and never contain query strings. Reading them needs the new
  permission `service_log.read` and is recorded in the audit log.
- **Check a request** explains what an edge would answer and why.

## Console and AI assistants

- The service form has the sections Delivery, Access, Path rules and Logs. The
  service page has Create link, Check a request and Access log.
- A change that removes or empties a protection must be confirmed. The console
  and MCP say what becomes public.
- 122 MCP tools (119 in 1.1.14) and three new guide topics.
- The API refuses settings under a wrong name, such as `deny_ips` at the top
  level, and reports unknown ones instead of ignoring them.

## Changes for existing services

- A file that the origin compressed is now sent readable to browsers that name
  other encodings but not this one.
- Origin answers with `Vary: Origin` are now cached.
- Requests with unusual path spellings are refused on signed services.

## Fixes

- When an origin is unreachable, the visitor's query string no longer appears in
  the server log.
- A refused domain or certificate name no longer shows the ID of another
  customer or of its certificate.
- Windows servers: a file is served only under its real name, not under its
  short 8.3 name. Before, a short name could get around share exclusions.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- All packages contain the licence notices of the open source software in
  Eridian. `eridian licenses` prints them.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.2.0. It will follow once it
  has been tested on a Windows device.
