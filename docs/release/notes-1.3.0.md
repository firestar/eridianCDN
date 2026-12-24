## Eridian 1.3.0

1.3.0 upgrades 1.2.1 in place. Controllers and nodes keep their data.
**Upgrade the controller first, then the servers that should answer DNS.**
A server still on 1.2.x cannot be chosen as a nameserver.

A controller on 1.3.0 cannot go back to an older version with the same
database. Make a backup before you upgrade.

Nothing changes for existing services, shares or zones. The nameserver is off
on every server until you turn it on.

## DNS editor and your own nameservers

- **One place for your DNS records.** Edit A, AAAA, CNAME, MX, TXT, NS, SRV
  and CAA records of domains at Cloudflare, Route 53, Azure DNS, Google Cloud
  DNS or an RFC 2136 server, through their APIs. Records Eridian keeps for
  zones and certificates are shown and protected from edits.
- **Host a domain on your own servers.** Any server can answer DNS for your
  domains: turn on the nameserver, give it a name such as `ns1.example.com`,
  and choose it for a domain. Each server keeps the last good copy of its
  domains and keeps answering while the controller is away.
- **Every change is previewed** with what it adds, changes and deletes, and
  applies only against the version you saw. Hosted domains keep a history;
  any change can be undone.
- **Import and export** zone files, or copy every record of a domain from
  your current DNS provider.
- **Registrar help.** Eridian lists the names and glue addresses to enter at
  your registrar, checks the delegation, and compares the answers of your
  current provider with Eridian's before you switch (move check).
- **ALIAS** at the apex of hosted domains: answered with the addresses of
  another name.
- Alerts when a nameserver stops answering, serves an old copy, or the
  registrar's delegation is wrong.

## What hosted DNS does not do yet

Please read this before you move a domain:

- **No DNSSEC signing.** If DNSSEC is on at your registrar, turn it off
  (remove the DS records) before you point the domain at Eridian, or the
  domain stops resolving for many users. Keep signed domains at a provider
  that signs.
- **No secondary nameservers and no zone transfers** to or from other
  servers.
- **No location-aware answers.** Every nameserver gives the same answer.
- **No DDoS protection.** Each nameserver limits how fast it answers one
  network (200 answers a second); that is not protection against attacks.
- You need **at least two nameservers with fixed public addresses**, reachable
  on UDP and TCP port 53.

**Start with a subdomain**, such as `cdn.example.com`: your main domain, its
mail and its DNSSEC stay where they are, and you can go back by removing one
record at your current provider.

## Servers

- On Linux the service may now bind ports below 1024 (capability
  `CAP_NET_BIND_SERVICE` only), so the nameserver can use port 53.
- If systemd-resolved already uses port 53, Eridian says so and tells you how
  to fix it: listen on the public address only, or turn off the resolver's
  stub listener.
- Cloud servers that Eridian creates for DNS get UDP and TCP 53 opened in
  their firewall.
- **Windows servers stay on 1.2.1 for now.** They keep working with a 1.3.0
  controller, but cannot be nameservers yet.

## Console and AI assistants

- New **DNS** area: domains, records, history, import and export, registrar
  and nameservers.
- 133 MCP tools (122 in 1.2.x): 11 DNS tools for domains, records, changes,
  history and undo, import and export, registrar data, checks and the
  nameserver switch. Deletes and changes that take a nameserver out of
  service ask for confirmation, as in the console.
- Three new guide topics: hosting a domain on your own servers (including
  moving a domain and moving back), the DNS editor, and troubleshooting DNS.
- New permissions `dns.read` (viewers and up) and `dns.edit` (operators and
  owners). `dns.edit` changes every record of a hosted domain and of every
  zone your DNS providers list (1.2.x only wrote the managed zone address
  records and certificate challenges there). A DNS provider of kind
  `eridian` needs `dns.edit` as well as `cluster.edit`, and so does adopting
  a record through one (zone DNS adopt, or a zone route with `dns.adopt`),
  because it replaces a record set someone made in the hosted domain. Once
  such a provider exists, `cluster.edit` alone can still point zone routes
  at it (records only where no set exists yet) and `service.edit` can issue
  certificates whose DNS-01 challenges go through it. Review API
  credentials and MCP grants before handing out `dns.edit`.

## Packages

- Linux amd64 / arm64: `.deb`, `.rpm` and `.tar.gz`.
- Windows x64: not part of 1.3.0. Use the 1.2.1 `.zip`; a new version follows
  once the nameserver has been tested on a Windows device.
- Every file has a `.sig` (eridian.package/v1) and a raw Ed25519
  `.ed25519.sig`. You can check the raw signature with
  `openssl pkeyutl -verify -pubin -inkey eridian-release.pem -rawin -in FILE -sigfile FILE.ed25519.sig`.
