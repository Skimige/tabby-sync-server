# tabby-sync-server

English | [简体中文](README.zh-CN.md)

A self-hosted config sync server for the [Tabby](https://github.com/Eugeny/tabby) terminal. Shipped as a single self-contained Go binary, it is a drop-in replacement for [tabby-web](https://github.com/Eugeny/tabby-web) config sync with no Tabby client changes required.

## Features

- **Zero-dependency SQLite storage**: Persists users, configs, and version history in a local SQLite database (WAL mode) via a pure-Go driver, with no CGO or external database service.
- **Multi-user with hashed tokens**: Supports multiple users and multiple configs per user; only SHA-256 token hashes are stored, and plaintext tokens are printed once on creation or rotation.
- **Automatic version history & CLI rollback**: Snapshots previous content on every content change (default 50 versions per config) so overwritten configs can be inspected or restored while the server is running.
- **No-op upload deduplication**: Identical uploads do not advance `modified_at`, preventing unnecessary client re-download loops.
- **YAML validation**: Rejects uploads that are not valid YAML mappings by default so malformed content cannot break synced clients.
- **Direct HTTPS or reverse proxy**: Serves TLS 1.2+ directly with automatic certificate reload on renewal, or runs behind a reverse proxy with safe client IP logging (loopback proxies trusted by default; configurable via `-trust-proxy`).
- **Verifiable releases**: Prebuilt GitHub Release archives include SHA-256 checksums and SLSA build provenance attestations.

## Installation

### Linux (systemd)

Install or upgrade the latest release with [`deploy/install.sh`](deploy/install.sh):

```sh
curl -fsSL https://raw.githubusercontent.com/Skimige/tabby-sync-server/main/deploy/install.sh | sudo bash
```

To pin a specific tag or require build provenance verification during install (requires an authenticated `gh` CLI):

```sh
curl -fsSL https://raw.githubusercontent.com/Skimige/tabby-sync-server/main/deploy/install.sh \
  | sudo env VERSION=v1.0.0 VERIFY_ATTESTATION=1 GH_TOKEN="$(gh auth token)" bash
```

First-time installs do not auto-start the service; see [Deployment](#deployment) to create a user and start it.

### Prebuilt binaries

Download an archive for Linux (`amd64`/`arm64`), macOS (`amd64`/`arm64`), or Windows (`amd64`) from [GitHub Releases](https://github.com/Skimige/tabby-sync-server/releases). Verify checksums against `SHA256SUMS.txt`, or verify build provenance with an authenticated `gh` CLI:

```sh
gh attestation verify tabbysync_v1.0.0_linux_amd64.tar.gz --repo Skimige/tabby-sync-server
```

### Go install or build from source

```sh
go install github.com/Skimige/tabby-sync-server/cmd/tabbysync@latest
# or build from a local checkout
go build -o tabbysync ./cmd/tabbysync
```

## Quick Start

For standalone runs (for systemd installs, see [Deployment](#deployment)):

1. Create a user and save the printed sync token:

   ```sh
   tabbysync user add alice
   ```

2. Start the server behind a TLS reverse proxy (recommended, see [`deploy/Caddyfile`](deploy/Caddyfile)) or with direct HTTPS:

   ```sh
   # Behind a TLS reverse proxy (uses tabbysync.db by default)
   tabbysync serve -listen 127.0.0.1:8080

   # Or serve HTTPS directly
   tabbysync serve -listen :8443 -tls-cert fullchain.pem -tls-key privkey.pem
   ```

   > **Note:** Tabby requires `https://` and refuses plain HTTP sync hosts. If you use a self-signed certificate on a LAN, add it to each client's system trust store.

3. In Tabby, open **Settings → Config sync**, set **Sync host** to `https://sync.example.com` and **Secret sync token** to the token from step 1. Once connected, choose **Upload as a new config** (or download an existing config) and enable **Sync automatically**.

## CLI & Configuration

### Commands

```text
tabbysync serve   [flags]                  Run the HTTP(S) server
tabbysync user    add <name>               Create a user and print its sync token
tabbysync user    list                     List users
tabbysync user    rotate <name>            Replace a user's token (old token is invalidated immediately)
tabbysync user    delete <name>            Delete a user and all their configs
tabbysync config  list [<user>]            List configs (for one user or all)
tabbysync config  show <id> [<version>]    Print the current or a historical config
tabbysync config  history <id>             List saved previous versions of a config
tabbysync config  restore <id> <version>   Restore a historical version as current
tabbysync version                          Print the binary version
```

All `user` and `config` subcommands accept `-db <path>` (or `TABBYSYNC_DB`, default `tabbysync.db`) after the subcommand, either before or after positional arguments (e.g., `tabbysync user add -db data.db alice` or `tabbysync user add alice -db data.db`), and are safe to run while the server is active. Restoring a version saves the replaced content to history as well; auto-syncing clients pick up the restored config on their next poll (within a minute).

### Server Options

Every server flag can also be set via environment variables (see [`.env.example`](.env.example)):

| Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `-db` | `TABBYSYNC_DB` | `tabbysync.db` | SQLite database path |
| `-listen` | `TABBYSYNC_LISTEN` | `:8080` | Listen address |
| `-tls-cert` / `-tls-key` | `TABBYSYNC_TLS_CERT` / `TABBYSYNC_TLS_KEY` | *(empty)* | Serve HTTPS directly when both are set |
| `-history` | `TABBYSYNC_HISTORY` | `50` | Previous versions kept per config (`0` disables history) |
| `-max-body-mb` | `TABBYSYNC_MAX_BODY_MB` | `32` | Maximum request body size in MiB |
| `-validate-yaml` | `TABBYSYNC_VALIDATE_YAML` | `true` | Reject uploads that are not a YAML mapping |
| `-trust-proxy` | `TABBYSYNC_TRUST_PROXY` | `false` | Trust `CF-Connecting-IP`, `X-Real-IP`, and `X-Forwarded-For` from non-loopback proxies for request logging (loopback is always trusted) |
| `-log-json` | `TABBYSYNC_LOG_JSON` | `false` | Output structured logs as JSON |

## Deployment

The hardened [`deploy/tabbysync.service`](deploy/tabbysync.service) unit runs as the dedicated `tabbysync` system user with the binary at `/opt/tabbysync/tabbysync` (not on `$PATH`), SQLite data at `/opt/tabbysync/data/tabbysync.db` (owned by `tabbysync:tabbysync`), and environment settings in `/etc/tabbysync/tabbysync.env`.

After a first-time systemd install, review `/etc/tabbysync/tabbysync.env`, create a user as `tabbysync` (never as `root`, which can leave root-owned SQLite WAL/SHM files that break the service), and start the unit:

```sh
sudo -u tabbysync /opt/tabbysync/tabbysync user add alice -db /opt/tabbysync/data/tabbysync.db
sudo systemctl enable --now tabbysync.service
```

The server shuts down gracefully on `SIGINT`/`SIGTERM` and exposes unauthenticated health probes at `GET /health` and `GET /api/health` (`200 ok` when SQLite is reachable, `503` otherwise).

## Caveats

These limitations come from the Tabby desktop client itself and cannot be solved server-side:

- **Last-write-wins**: Tabby does not merge concurrent edits; if two devices edit within the same sync window, the later upload overwrites the earlier one. Use `tabbysync config history` and `tabbysync config restore` to recover overwritten configs.
- **Startup overwrite**: Tabby initializes its last-synced timestamp to `0` on startup, so its first sync poll downloads the remote config and overwrites any un-uploaded offline edits.

## License

MIT — see [`LICENSE`](LICENSE).
