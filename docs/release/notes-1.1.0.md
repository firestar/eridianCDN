## Eridian 1.1.0

1.1.0 upgrades 1.0.2 in place. Controllers and nodes keep their data.

## The controller never needs inbound connections

The controller can now sit on a private network with outbound internet access
only. Nothing has to connect into it from outside.

- **Cloud servers without a callback.** When you create a server on AWS, Azure
  or GCP, the controller places a one-time SSH key (WinRM on Windows) on it,
  connects out to it, copies the package from its own store, installs and
  enrolls it. The server never downloads from a public URL and never connects
  back. If the controller cannot reach a new server, creation fails fast and
  the server is removed.
- **Controller-opened control connections.** Each server is set to either
  connect to the controller (servers on the controller's network) or be
  connected to by the controller (cloud and other off-site servers). Settings,
  rollouts, purges, node actions and certificate challenges work the same in
  both modes.
- **Server addresses are explicit.** Each server has a LAN and a public address
  per role, set in the console or MCP, instead of being guessed from where its
  connection came from.
- **Replication works across the boundary.** When a server cannot reach the
  one that holds the files, the holder connects out and the other side pulls
  over that connection. Shares that start on the LAN reach cloud copies.
- **Internal and public edges.** Edges and sites can be marked internal;
  lookups never send public visitors to internal-only edges.
- **Remote enroll** over SSH or WinRM no longer needs a callback address.
- **Add server** asks whether the server is on the controller's network or
  elsewhere and shows the matching steps.
- **Cloud firewall rules** open the server's control and SSH/WinRM ports only to
  the controller's outgoing IP.
- **Console addresses.** The console accepts several addresses (for example a
  LAN http address and a public https one), and sign-in works on each.
- The cloud `callback_url` setting is gone; existing values are ignored on
  upgrade.

## Certificates

- ACME DNS-01 with Cloudflare, Route 53, Azure DNS, Google Cloud DNS and
  RFC2136. The controller only makes outbound calls to the CA and DNS API.
- HTTP-01 still works for edges reachable on public port 80. Cloud firewall
  rules can open 80/443 for edge servers.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: a `.zip` with `eridian.exe`.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
- The Windows MSI node installer is not part of 1.1.0 yet. It will follow
  once it has been tested on a Windows device.
