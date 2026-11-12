# Run the shared backfill with Docker Compose

This standalone stack runs pinned [Tab](https://tangled.org/pds.dad/tab) and
`arabica-index`, not the Arabica web application. It needs Docker with Compose
and outbound HTTPS/WebSocket access to Jetstream, Lightrail, and public PDSes.
The first build compiles both Go services; no Node or SPA build is needed.

## Start

From the repository root, create two **different** runtime password files outside
the checkout. The directory protects their contents on the host; readable files
inside it let the non-root containers read Compose's bind-mounted secrets.
Do not put passwords in `.env`, build arguments, or the YAML.

```sh
secrets="$HOME/.config/arabica-backfill"
mkdir -p "$secrets"
chmod 700 "$secrets"
(umask 077; test -e "$secrets/tab-password" || openssl rand -hex 32 > "$secrets/tab-password")
(umask 077; test -e "$secrets/reader-password" || openssl rand -hex 32 > "$secrets/reader-password")
chmod 444 "$secrets/tab-password" "$secrets/reader-password"
export TAB_ADMIN_PASSWORD_FILE="$secrets/tab-password"
export ARABICA_INDEX_PASSWORD_FILE="$secrets/reader-password"
docker compose -f deploy/compose.backfill.yaml up --build -d
```

The setup preserves existing secrets. Keep each file to one nonempty LF-terminated line (CRLF is rejected)
(the generated hexadecimal passwords satisfy this). Local Compose secrets are
bind mounts, not an encrypted secret store. If using custom paths, ensure their
parent directories are private and both files are readable by container UID
10001. These credentials are unrelated to the main web application's secrets.

The reader API is published only on `127.0.0.1:2481`; Tab has **no published
port**. Both services share a network namespace so the index reaches Tab
on loopback (its plaintext WebSocket policy rejects non-loopback addresses).
Set `ARABICA_INDEX_HOST_PORT` before starting to choose another local port.
All following Compose commands need the same exported secret paths.

```sh
docker compose -f deploy/compose.backfill.yaml logs -f
curl --fail --user "arabica:$(cat "$ARABICA_INDEX_PASSWORD_FILE")" \
  http://127.0.0.1:2481/health
curl --fail --user "arabica:$(cat "$ARABICA_INDEX_PASSWORD_FILE")" \
  http://127.0.0.1:2481/v1/stats
```

`/health` checks the index server and database, not upstream completeness. Initial
backfill takes time. The index reconnects if Tab is not ready at startup. Tab
uses the same eight exact Arabica collection filters, acknowledgments, replay,
and conservative parallelism defaults as the NixOS service. The source revision
is pinned to `7ede8e692a46f63bdbc5ee8e35666d5c5ac90eec`, matching
`nix/tab-package.nix`. Live Jetstream events are not cryptographically verified.

## Connect Arabica

For a remote reader, put an HTTPS reverse proxy in front of the loopback index
port and configure the web application with `ARABICA_RECORD_INDEX_URL` and
`ARABICA_RECORD_INDEX_PASSWORD_FILE` (a local copy of the **reader** password).
The client requires HTTPS. Do not expose Basic authentication over public HTTP,
do not publish Tab, and do not give readers the Tab admin password.
A web application in another container cannot reach the host using its own
`127.0.0.1`; use a properly routed HTTPS reverse proxy instead.

See [the record index API](api/record-index.md) and
[Nix installation](nix-install.md) for service/client details.

## Stop, update, and back up

Both services share a network namespace: update/recreate the **whole stack**,
not just the index container. Stop/down/start both together as shown below.

```sh
docker compose -f deploy/compose.backfill.yaml down
docker compose -f deploy/compose.backfill.yaml up --build -d
```

`down` preserves both named volumes: `arabica-backfill_tab-data` and
`arabica-backfill_index-data`. Keep the Compose project name stable (the default
is `arabica-backfill`); changing it selects different volumes, not the old data.
Do **not** use `down -v` or prune these volumes unless deliberately destroying
the stack. Rebuilding images never resets the databases.

Stop both services before backing up the complete volumes, including any SQLite
sidecars. Back up Tab acquisition state and the retained index separately and
restore a consistent pair. **Never restart an empty index against an old Tab
volume:** Tab has already acknowledged delivered events, and resync emits only
differences. Restore the index backup or deliberately create a fresh pair of
volumes and re-snapshot consumers. Collection allowlist changes also require an
explicit fresh-index migration; startup does not reset incompatible databases.
The retained change window defaults to 100000 events; slow readers re-snapshot.

## Smoke test

```sh
python3 deploy/test-backfill-compose.py
```

This builds the images and checks authentication, non-root execution, SQLite
integrity, persistence across full stack recreation, and rejected empty/equal
credentials. It uses a random project name, ephemeral secret files and host port,
and removes **only its own** test volumes afterward. Use `--no-build` to reuse
already-built images. The test starts normal upstream acquisition briefly; it
does not assert that network backfill completes.

