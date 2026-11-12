# Nix/NixOS Installation

## NixOS Module

This repo exposes a NixOS module at `nixosModules.default`.

### Via flake input

```nix
{
  inputs.arabica.url = "github:<you>/arabica";

  outputs = { self, nixpkgs, arabica, ... }: {
    nixosConfigurations.my-host = nixpkgs.lib.nixosSystem {
      system = "x86_64-linux";
      modules = [
        arabica.nixosModules.default
        ({ ... }: {
          services.arabica = {
            enable = true;
            dataDir = "/var/lib/arabica";

            settings = {
              port = 18910;
              logLevel = "info";
              secureCookies = true;
              # publicUrl = "https://arabica.example.com";
            };

            oauth = {
              clientId = "https://arabica.example.com/client-metadata.json";
              redirectUri = "https://arabica.example.com/oauth/callback";
            };
          };
        })
      ];
    };
  };
}
```

### Via local checkout

```nix
{
  imports = [ ./nix/module.nix ];

  services.arabica = {
    enable = true;
    dataDir = "/var/lib/arabica";

    settings = {
      port = 18910;
      logLevel = "info";
      secureCookies = false; # only for local/dev http
    };

    oauth = {
      clientId = "https://arabica.example.com/client-metadata.json";
      redirectUri = "https://arabica.example.com/oauth/callback";
    };
  };
}
```

## Moderation and AI with SOPS

The module can generate both configuration files from one NixOS configuration.
They remain separate JSON files: moderation uses its existing roles format;
AI uses [`ai.example.json`](../ai.example.json). No JSON loader migration is
required. Neither generated file should contain secrets.

With the Arabica and sops-nix NixOS modules imported and
`sops.defaultSopsFile` configured for your encrypted secrets:

```nix
{ config, ... }:
{
  sops.secrets.arabica-ai-api-key = { };
  sops.templates."arabica.env".content = ''
    ARABICA_AI_API_KEY=${config.sops.placeholder.arabica-ai-api-key}
  '';

  services.arabica = {
    enable = true;
    settings.publicUrl = "https://arabica.example.com";
    oauth = {
      clientId = "https://arabica.example.com/client-metadata.json";
      redirectUri = "https://arabica.example.com/oauth/callback";
    };
    moderation.moderators = [
      { did = "did:plc:replace-me"; role = "admin"; }
    ];
    ai.settings = {
      default_provider = "openai-compatible";
      providers.openai-compatible = {
        base_url = "https://api.openai.com/v1";
        model = "replace-with-your-model";
        api_key = "\${ARABICA_AI_API_KEY}";
        timeout_seconds = 30;
        max_request_bytes = 6291456;
        max_response_bytes = 1048576;
        max_tokens = 8192;
      };
    };
    environmentFiles = [ config.sops.templates."arabica.env".path ];
  };
}
```

The backslash in the Nix string preserves the literal `${ARABICA_AI_API_KEY}`
placeholder in generated JSON. The application expands it from the service's
environment once at startup. The API key is not evaluated into the Nix store.
The template is read by systemd, so it can remain root-readable. Store a
single-line API key without whitespace or control characters in SOPS.

For an entire AI JSON file managed by SOPS instead, use a runtime string path:

```nix
sops.secrets.arabica-ai-config = {
  owner = config.services.arabica.user;
  group = config.services.arabica.group;
};
services.arabica.ai.configFile = config.sops.secrets.arabica-ai-config.path;
```

That secret must contain the complete JSON document. `ai.configFile` takes
priority over `ai.settings`. Do not use a Nix path literal or `builtins.readFile`
for credential-bearing files: that can copy their contents into the Nix store.

Without either AI option, the existing application lookup is unchanged:
`ARABICA_AI_CONFIG` from an `environmentFiles` file overrides `./ai.json`.
A missing default disables AI; an explicitly configured missing or invalid file
fails startup. Environment-file values take precedence over module-generated
systemd environment values, so remove a stale `ARABICA_AI_CONFIG` entry when
switching to `ai.settings`. The daily allowance is separate from provider
configuration: set `ARABICA_AI_DAILY_CHARS` (default 50000, `0` disables) and
optional `ARABICA_AI_UNLIMITED_DIDS` in the same `environmentFiles` entry or the
systemd `Environment`; admins are exempt automatically. Restart the service after configuration, allowance or key changes;
configure sops-nix `restartUnits = [ "arabica.service" ];` on secrets/templates
if you want rotations to restart it automatically.

## Optional Tab acquisition service

The module can run Bailey Townsend's [Tab](https://tangled.org/pds.dad/tab)
independently of Arabica. It is **disabled by default**. Enabling Tab alone
does not replace Arabica's Jetstream source or populate its indexes. To consume
it, configure the shared record index and explicitly select that index in each
Arabica instance (below). Tab remains the unchanged upstream acquisition worker.

```nix
services.arabica.tab = {
  enable = true;
  adminPasswordFile = "/run/secrets/arabica-tab-password";
  # Defaults cover all eight current social.arabica.alpha record collections.
  # collections = [ "social.arabica.alpha.brew" "social.arabica.alpha.bean" ];
  # port = 2480;
  # resyncParallelism = 2;
  # environmentFiles = [ "/run/secrets/arabica-tab.env" ];
};
```

The legacy `services.arabica.tab.enable` switch requires
`services.arabica.enable = true`. For an independent Tab deployment, use
`services.arabica-tab.enable` instead. All other `services.arabica.tab.*` options
are backward-compatible aliases of `services.arabica-tab.*`; there is only one
unit, bind address, and state directory, even if both switches are enabled.
The service has:

- Collection discovery and delivery filters injected automatically from the
  app's record collections. Manual runs can print the same Tab environment with
  `arabica-index tab-env`.
- A pinned package, also available as `packages.<system>.tab` (`nix build .#tab`).
- A separate `arabica-tab.service`, dynamic system user, and private persistent
  state in `/var/lib/arabica-tab`. Its SQLite database is **not** Arabica's database.
- A password-protected API bound to `127.0.0.1:2480`; no firewall opening or
  reverse proxy. The password is loaded through systemd credentials, not the Nix
  store, and an empty credential refuses startup.
- Automatic restart even after exit status zero: the pinned upstream sometimes
  reports fatal startup failures without a failing exit code.
- Compressed, collection-filtered Jetstream input and multi-collection discovery
  via Lightrail. Both endpoint URLs are configurable with `jetstreamUrl` and
  `lightRailUrl`. Collection discovery accepts exact NSIDs, not wildcards.
- Acknowledgments and replay enabled, full-network mode disabled, and two
  concurrent backfill workers. Live Jetstream events are not cryptographically
  verified; this is not equivalent to verified relay synchronization.

Tab is a delivery queue, not a queryable record archive. Without an acknowledging
consumer, delivery makes no progress and pending state can grow on disk. Its
outbox capacity setting is not a hard disk quota. Monitor the state directory,
resource usage, and `/stats/outbox-buffer`; keep the service disabled until a
consumer is ready (the shared record index provides that consumer). Discovery depends on Lightrail's coverage and polling; it is
not a promise to find every record immediately. In this pinned build, Jetstream
live auto-discovery does not use the multi-collection Lightrail signals, so new
repositories depend on crawler discovery (successful collection crawls repeat
after 24 hours).

```bash
systemctl status arabica-tab
journalctl -u arabica-tab -f
# Prompts for the password; avoids putting it in shell history or process args.
curl --fail --user admin http://127.0.0.1:2480/health
curl --fail --user admin http://127.0.0.1:2480/stats/outbox-buffer
```

For container development against this stack,
[deploy/compose.sync-dev.yaml](../deploy/compose.sync-dev.yaml) runs the
application container on the host network pointed at the local index; see the
overlay header for usage and the host-networking caveat.

The localhost API includes administrative operations and the event consumer
endpoint. Local processes and potentially browser origins are a trust boundary:
upstream accepts arbitrary WebSocket Origins, so loopback binding alone is not
an authentication mechanism. `tab.adminPasswordFile` is required. It must be a
runtime string path to a root-readable file containing only the password (for
example a sops-nix secret):

```nix
sops.secrets.arabica-tab-password.restartUnits = [ "arabica-tab.service" ];
services.arabica.tab.adminPasswordFile = config.sops.secrets.arabica-tab-password.path;
```

systemd loads the secret for the dynamic user; the source file does not need to
be world-readable. Restart `arabica-tab.service` when it changes. Clients use
HTTP Basic authentication with username `admin`. Do not put passwords in Nix
values or URL strings, and do not expose Tab publicly. Additional environment
files can override `TAB_*` settings except the credential-managed password:
preserve filtering, replay, and acknowledgments.

Changing `collections` does not automatically backfill newly included records
in already tracked repositories. After restart, use Tab's `POST /resync-all`
(or `POST /resync/<did>` selectively); this can be expensive and does not replace
historical records that no longer exist on a PDS. Collections from another app
can be added, but independent app consumers must not share Tab's work queue:
events are distributed between consumers, not broadcast to all of them. Run
one record-index consumer for that queue and connect independent Arabica
instances to its snapshot/replay API instead.

Tab state survives restarts and disabling the unit. Back up its SQLite state
consistently (stop the service before copying the directory), separately from
Arabica's authoritative operational state. Do not delete Arabica's databases
when resetting or replacing Tab.

Run the module/credential and real-binary smoke checks with:

```bash
nix build .#checks.x86_64-linux.tab-module .#checks.x86_64-linux.tab-smoke
```

The smoke check uses an offline outbox-only instance, verifies unauthenticated
HTTP/WebSocket rejection and authenticated access, and checks SQLite integrity.
It does not exercise real network backfill or boot a NixOS VM.

Pin updates and Nix source/vendor hashes live in `nix/tab-package.nix`; verify
its package build and tests before changing the deployed revision.

## Shared Arabica record index

`packages.<system>.arabica-index` builds `/bin/arabica-index` without building
or installing the SPA. The standalone module is exported as
`nixosModules.arabica-record-index`; the default Arabica module imports it too.
It does **not** require enabling the app or configuring OAuth.

The index consumes Tab, stores a rebuildable SQLite record projection, and
serves authenticated snapshots and bounded replay. Each Arabica instance
imports independently and keeps its own application data, moderation, settings,
and progress. The PDS remains authoritative; this is not a shared application
database. Enabling either service does not silently change an existing app's
source: unset `services.arabica.recordIndex.url` retains Jetstream.

### One-command backfill stack

```bash
nix run .#backfill
```

This runs the pinned Tab package and `arabica-index` together in the foreground,
without the Arabica app, SPA build, or OAuth configuration. Both bind only to
loopback: Tab on port 2480 and the reader API on port 2481. On Ctrl+C or either
process exiting, the launcher stops both (30-second shutdown grace period).
It does not restart failures; use the NixOS modules below for unattended services.

State defaults to `${XDG_DATA_HOME:-$HOME/.local/share}/arabica-backfill`.
Two separate random credentials are created on first start, in `tab-password`
and `reader-password`; existing files are reused and empty/equal passwords are
rejected. Password files must use LF (not CRLF) line endings. The directory is created privately, with a lock preventing a second
launcher from using it. Keep this directory private if moving it elsewhere.
Passwords are loaded at runtime, never embedded in the Nix store.

| Variable | Default |
| --- | --- |
| `ARABICA_BACKFILL_STATE_DIR` | XDG data directory above |
| `ARABICA_BACKFILL_TAB_PORT` | `2480` |
| `ARABICA_BACKFILL_INDEX_PORT` | `2481` |
| `ARABICA_INDEX_RETENTION_EVENTS` | `100000` |
| `TAB_RESYNC_PARALLELISM` | `2` |
| `TAB_JETSTREAM_URL` | `https://jetstream1.us-east.bsky.network` |
| `TAB_LIGHT_RAIL_URL` | `https://lightrail.microcosm.blue` |

Incompatible inherited webhook, outbox-only, and single-collection modes are
cleared. Collection filters, ACKs and replay are fixed to the same safe defaults as the
NixOS service. Other index connection/credential environment variables are
replaced with the local stack configuration.

For an Arabica instance on the same host, set `ARABICA_RECORD_INDEX_URL` to
`http://127.0.0.1:2481` and `ARABICA_RECORD_INDEX_PASSWORD_FILE` to the absolute
path of `reader-password`. The API uses Basic auth username `arabica`.
An authenticated `/health` response means the HTTP service and database are
available, **not** that acquisition has finished. See the
[API contract](api/record-index.md) for stats and snapshots. For remote readers,
put the API behind authenticated HTTPS; never expose the Tab admin endpoint.

`tab.db` and `index.db` persist independently. Stop the stack before backing
up the state directory. Never delete only `index.db`: Tab may already have ACKed
records that will not be replayed. The launcher refuses to start when `tab.db`
exists without `index.db`; restore the index backup or choose a fresh directory
for both services. No state is automatically removed; monitor disk usage.

A [Docker Compose alternative](backfill-compose.md) is also available.

### Standalone index with managed local Tab

```nix
services.arabica-record-index = {
  enable = true;
  manageTab = true;
  passwordFile = "/run/secrets/arabica-index-reader-password";
  # listen = "127.0.0.1:2481";
  # retentionEvents = 100000;
};
services.arabica-tab.adminPasswordFile = "/run/secrets/arabica-tab-password";
```

`manageTab` enables the same reusable `arabica-tab.service`, uses its configured
port, and loads its admin password as a separate credential. Customize Tab
through `services.arabica-tab.*` above. Never start another Tab against the
same SQLite database or bind address. The record-index reader password and
Tab admin password must be different secrets in different files.

The index runs as a dynamic user with private state (`0700`, umask `0077`) in
`/var/lib/arabica-record-index`, separate from Tab and the app. Its DB is
`index.db`. Replay retains `retentionEvents` events (1–10000000), not a disk-size
quota; current records persist independently. Monitor disk usage. Its default
HTTP bind is loopback `127.0.0.1:2481`; no firewall ports are opened.

### Existing or remote Tab

Instead of managing local acquisition:

```nix
services.arabica-record-index = {
  enable = true;
  passwordFile = "/run/secrets/arabica-index-reader-password";
  tabUrl = "wss://tab.internal.example/channel";
  tabPasswordFile = "/run/secrets/arabica-tab-password";
};
```

Use `wss://` for remote Tab. Keep its administrative API behind a private
network/authenticated TLS proxy; do not expose it as a public acquisition
endpoint. No local Tab is enabled by this example.

### Connect each Arabica instance

For an already configured app on the index host, explicitly opt in:

```nix
services.arabica.recordIndex.useLocal = true;
```

This requires the local index service to be enabled with a loopback
`host:port` listener. It derives the URL and loads the reader secret for the
app; do not also set explicit `url` or `passwordFile`.

For each independent remote Arabica deployment:

```nix
services.arabica.recordIndex = {
  url = "https://index.example.com";
  passwordFile = "/run/secrets/arabica-index-reader-password";
};
```

The app module rejects non-loopback plain HTTP URLs. Host the index behind a
TLS reverse proxy; the index binary itself serves HTTP. For example, with the
index's default loopback bind:

```nix
services.nginx = {
  enable = true;
  virtualHosts."index.example.com" = {
    enableACME = true;
    forceSSL = true;
    locations."/".proxyPass = "http://127.0.0.1:2481";
  };
};
# Configure ACME terms/email and explicitly open only your proxy's ports.
```

Keep Basic Authorization headers intact and disable proxy caching of index
responses. Use HTTPS even though readers only have read access: their
credentials must not cross the network in plaintext. All readers currently
share one reader credential; they do not receive the Tab admin password.

### Secrets and operations

Every password option is a runtime absolute **string** path, not a Nix path
literal. Do not use `builtins.readFile`, literal passwords, or secrets in URLs.
`LoadCredential` gives the dynamic users access to root-readable files without
copying their contents to the Nix store. The index service loads
`reader-password` and `tab-password`; the app loads `record-index-password`.
Empty/missing credential content fails at runtime; missing required options
fail NixOS assertions. Configure secret-manager restart units for rotation:
restart the index and all readers for a reader-password change; restart Tab
and the index for a Tab-password change.

```bash
systemctl status arabica-record-index arabica-tab
journalctl -u arabica-record-index -f
# Prompts for the reader password; Tab instead uses username admin.
curl --fail --user arabica http://127.0.0.1:2481/health
nix build .#arabica-index
nix build .#checks.x86_64-linux.record-index-module .#checks.x86_64-linux.tab-module
```

The module checks evaluate standalone operation without app/OAuth, disabled
defaults, explicit local/remote selection, runtime credentials, private state,
firewall defaults, and missing-secret/TLS assertions. They do not boot a NixOS
VM. The index package runs its focused Go tests during its build. Back up
SQLite consistently (stop the index before copying its state directory).
Disabling the service preserves state. Never reset an app's operational
SQLite databases when replacing this rebuildable projection.

## Build/Run Manually (flake)

```bash
# Build package
nix build .#arabica

# Run built binary
./result/bin/arabica

# Or run directly
nix run .#arabica
```

The service stores its databases in `dataDir` (`/var/lib/arabica` by default),
with paths set via `ARABICA_DB_PATH` and `ARABICA_FEED_INDEX_PATH`.

### Updating dependency hashes

`nix/default.nix` pins the pnpm dependency store and Go vendor tree separately.
Refresh the pnpm hash when `pnpm-lock.yaml` changes. Refresh `vendorHash` when
Go dependencies or imported packages change, including new imports from an
already-required module.

Temporarily set the affected hash to `lib.fakeHash`, then build its dependency
output to obtain the replacement hash from Nix's `got:` diagnostic:

```bash
nix build --no-link .#arabica.pnpmDeps
nix build --no-link .#arabica.goModules
```

Replace the placeholder with the reported hash and run `nix build .#arabica`
to verify the complete package, including its tests. Keep the offline install
and frozen-lockfile checks enabled.
