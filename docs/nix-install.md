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

## Optional Tab sidecar (scaffold)

The module can run Bailey Townsend's [Tab](https://tangled.org/pds.dad/tab)
independently of Arabica. It is **disabled by default**. This currently deploys
Tab only: **Arabica does not consume its events yet**, and enabling it does not
replace Jetstream or populate Arabica's feed/witness/Explore indexes. Do not
turn it on expecting application backfill to work. The remaining integration
is tracked in [the Tab ingestion plan](plans/tab-ingestion.md).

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

This requires `services.arabica.enable = true`. The sidecar has:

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
consumer is ready. Discovery depends on Lightrail's coverage and polling; it is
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
events are distributed between consumers, not broadcast to all of them.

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
