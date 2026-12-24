# Eridian

Self-hosted file replication and CDN in one executable, `eridian`. A cluster
has one controller and any number of nodes. Nodes run any mix of three roles:
`agent` replicates shares between servers, `lookup` answers client requests
with a redirect to a healthy edge, and `edge` serves the content. Content
traffic never goes through the controller. No Docker, Node runtime, external
database or message broker is needed.

| Role | What it does | Default port |
| --- | --- | --- |
| `controller` | console, API, cluster CA, SQLite state | 7400 (console/API), 7404 (LAN nodes that dial it, mutual TLS; optional) |
| `agent` | replicates shares with its peers | 7401 |
| `lookup` | zone routing, `307` to an edge | 7402 |
| `edge` | serves published content, cache, TLS | 7403 |

The controller may sit on a private network with outbound access only:
nothing needs to connect into it. LAN servers may dial it on 7404; cloud and
other-site servers run a control listener (7405) and the controller dials
them (Add server → "Elsewhere", or cloud provisioning over SSH/WinRM).

Platforms: Linux amd64/arm64 (all roles, `.deb`/`.rpm`, systemd) and Windows
x64 (node roles only, MSI).

## Install and first run (Linux, one host)

```sh
sudo apt install ./eridian_<version>_amd64.deb     # or: sudo dnf install ./eridian-<version>.x86_64.rpm
sudo cat /var/lib/eridian/controller/bootstrap-token   # one-time owner token
eridian setup-url                                      # e.g. http://host:7400/
```

The console listens on `127.0.0.1:7400`. Reach it with
`ssh -L 7400:127.0.0.1:7400 user@host`, open `http://127.0.0.1:7400/`, create
the owner with the token, and follow the `/setup` wizard (cluster name → first
server → share → finish).

Check the install:

```sh
eridian version
eridian config validate        # reads /etc/eridian/eridian.json
systemctl status eridian
```

Full guide, including ports, DNS, certificates, accounts, cloud provisioning
and a worked two-host example: [docs/operator-guide.md](docs/operator-guide.md).
Linux package details: [packaging/linux/README.md](packaging/linux/README.md).
Windows nodes: [docs/windows-installer.md](docs/windows-installer.md).

## Add a server

On the controller, create an invitation in the console (Servers →
Enrollment). On the new server:

```sh
sudo -u eridian env ERIDIAN_ENROLL_TOKEN=<token> eridian enroll --name sfo1
sudo systemctl start eridian
eridian node status            # exit 0 when approved and ready
```

A new server is held and receives nothing until an operator approves it after
comparing the fingerprint in the console with the one printed on the server.

Unattended package installs for a node-only host:

```sh
sudo ERIDIAN_NO_START=1 ERIDIAN_ROLES=agent,edge \
     ERIDIAN_CONTROLLER_URL=https://ctl.example.net:7404 \
     apt-get install -y ./eridian_<version>_amd64.deb
```

## Command line

```
eridian run [--config PATH] [--role ROLE[,ROLE]]    run the configured roles
eridian enroll --token TOKEN [--name NAME] [--force]   enroll this node (also --token-file, $ERIDIAN_ENROLL_TOKEN)
eridian identity                                    print this node's key fingerprint
eridian node status [--json]                        enrollment, certificate and cluster state
eridian config validate [--json]                    check a configuration
eridian config example --role ROLE[,ROLE]           print a starter configuration
eridian configure --roles ROLES --controller-url URL   write a node configuration (installers)
eridian service install|uninstall|start|stop|status|run   Windows service
eridian backup create|verify|restore                controller backup (see below)
eridian upgrade check [--json]                      can this build run on the existing data?
eridian setup-url                                   console URL for first-time owner setup
eridian mcp stdio                                   MCP server on stdin/stdout
eridian version [--json]
```

Config path: `--config`, else `$ERIDIAN_CONFIG`, else `/etc/eridian/eridian.json`
(Windows `C:\ProgramData\Eridian\eridian.json`). Exit codes: 0 ok, 1 runtime
error, 2 usage, 3 invalid configuration. `eridian help` lists every flag.

Generate and check a configuration:

```sh
eridian config example --role controller > eridian.json
eridian config validate --config eridian.json
```

Ready-made examples: [docs/examples/sfo/](docs/examples/sfo/) (controller and
site node), [docs/examples/mcp/controller.json](docs/examples/mcp/controller.json)
(remote MCP enabled). Config keys are described in
[docs/architecture.md](docs/architecture.md#configuration-eridianconfigv1-json)
and, per key, by the `eridian_help` MCP tool.

## Where things live

| What | Path |
| --- | --- |
| Config | `/etc/eridian/eridian.json` |
| State (database, CA, node identity) | `/var/lib/eridian` |
| Share content (default write location for the service) | `/srv/eridian` |
| systemd unit | `eridian.service` |

## Backup and upgrade

```sh
eridian backup create --out /var/backups/eridian-$(date -u +%Y%m%dT%H%M%SZ).mbak \
    --passphrase-file /root/eridian-backup.pass
eridian backup verify --in <file> --passphrase-file /root/eridian-backup.pass
eridian upgrade check          # run with the new binary before upgrading
```

Back up before every upgrade and keep the CA key backup: it is the cluster
identity. Procedures for upgrade, rollback and controller replacement:
[docs/backup-upgrade-recovery.md](docs/backup-upgrade-recovery.md).

## MCP server for AI assistants

`eridian` serves MCP (51 `eridian_*` tools for fleet, shares, delivery and
cloud) in two ways. Each user's API credential or OAuth grant limits what the
assistant can see and do; writes show a preview and need a confirmation.

- **Local stdio.** Create an API credential in the console (My account → API
  credentials), save it to a `chmod 600` file, and add to the client:

  ```json
  {"mcpServers": {"eridian": {
    "command": "eridian", "args": ["mcp", "stdio"],
    "env": {"ERIDIAN_API_URL": "https://eridian.example.net",
            "ERIDIAN_API_CREDENTIAL_FILE": "/home/me/.config/eridian/mcp.credential"}}}}
  ```

- **Remote (Streamable HTTP + OAuth).** Set `controller.mcp.enabled` and
  `controller.public_url` in the controller config, restart, and add
  `https://eridian.example.net/mcp` to the client.

Start with the `eridian_help` tool or the `eridian://guide/index` resource.
Details: [docs/mcp.md](docs/mcp.md), [docs/mcp-remote.md](docs/mcp-remote.md),
[docs/mcp-guide.md](docs/mcp-guide.md), [docs/mcp-fleet.md](docs/mcp-fleet.md),
[docs/mcp-delivery.md](docs/mcp-delivery.md),
[docs/api-credentials.md](docs/api-credentials.md). Client sample files:
`docs/mcp-clients/`.

## Build from source

Needs Go 1.26 and, to rebuild the console, Node 20.19+.

```sh
npm --prefix web ci && npm --prefix web run build   # console, embedded into internal/console/dist
go build -trimpath -o bin/eridian ./cmd/eridian
scripts/build.sh                                    # dist/eridian-<ver>-<os>-<arch> for linux/amd64, linux/arm64, windows/amd64
scripts/package-linux.sh                            # .deb and .rpm into dist/
scripts/package-archives.sh dist                    # .tar.gz and .zip from the executables in dist/
scripts/check.sh                                    # gofmt, vet, go test -race, frontend typecheck
```

Release candidates (reproducible builds, SBOM, signatures):
[docs/release.md](docs/release.md).

## Licence

Eridian is free software under the
[GNU Affero General Public License, version 3](LICENSE) (`AGPL-3.0-only`). You
may use, change and share it. Whoever offers a changed version to others,
also as a service over a network, must give them its source code. It comes
without any warranty.

Third-party licences:
[THIRD-PARTY-NOTICES.txt](internal/licenses/THIRD-PARTY-NOTICES.txt), in every
package and printed by `eridian licenses`. After a dependency change run
`go run ./tools/notices`.

## Documentation

| Topic | Page |
| --- | --- |
| Install, ports, DNS/TLS, accounts, cloud, SFO example | [docs/operator-guide.md](docs/operator-guide.md) |
| Backup, upgrade, rollback, recovery | [docs/backup-upgrade-recovery.md](docs/backup-upgrade-recovery.md) |
| Linux packages | [packaging/linux/README.md](packaging/linux/README.md) |
| Windows MSI | [docs/windows-installer.md](docs/windows-installer.md) |
| Where each workflow is in the console | [docs/console-parity.md](docs/console-parity.md) |
| Architecture, configuration, APIs | [docs/architecture.md](docs/architecture.md) |
| API credentials | [docs/api-credentials.md](docs/api-credentials.md) |
| Fleet scale limits (500 nodes) | [docs/fleet-scale.md](docs/fleet-scale.md) |
| Security and tenant boundaries | [docs/security-review.md](docs/security-review.md) |
| End-to-end test | [docs/milestone-18.md](docs/milestone-18.md) |
