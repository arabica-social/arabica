set -euo pipefail
umask 077
if (( $# != 0 )); then
  echo "Usage: nix run .#backfill (configure with ARABICA_BACKFILL_* environment variables)" >&2
  exit 2
fi
state="${ARABICA_BACKFILL_STATE_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/arabica-backfill}"
mkdir -p "$state"
state=$(realpath "$state")
exec 9>"$state/stack.lock"
if ! flock -n 9; then
  echo "Backfill stack already running in $state" >&2
  exit 1
fi
if [[ -e "$state/tab.db" && ! -e "$state/index.db" ]]; then
  echo "Refusing to start: tab.db exists but index.db is missing. Restore the index backup or use a fresh state directory for BOTH services." >&2
  exit 1
fi
tab_port="${ARABICA_BACKFILL_TAB_PORT:-2480}"
index_port="${ARABICA_BACKFILL_INDEX_PORT:-2481}"
for port in "$tab_port" "$index_port"; do
  if [[ ! "$port" =~ ^[1-9][0-9]{0,4}$ ]] || (( port > 65535 )); then
    echo "Backfill ports must be between 1 and 65535" >&2
    exit 2
  fi
done
if [[ "$tab_port" == "$index_port" ]]; then
  echo "Tab and the record index need different ports" >&2
  exit 2
fi
for credential in tab-password reader-password; do
  if [[ ! -e "$state/$credential" ]]; then
    openssl rand -hex 32 > "$state/$credential"
  fi
  if [[ ! -s "$state/$credential" ]]; then
    echo "Empty credential file: $state/$credential" >&2
    exit 1
  fi
done
TAB_ADMIN_PASSWORD=$(<"$state/tab-password")
reader_password=$(<"$state/reader-password")
if [[ "$TAB_ADMIN_PASSWORD$reader_password" == *$'\r'* ]]; then
  echo "Password files must use LF line endings, not CRLF" >&2
  exit 1
fi
if [[ -z "$TAB_ADMIN_PASSWORD" || -z "$reader_password" || "$TAB_ADMIN_PASSWORD" == "$reader_password" ]]; then
  echo "Tab and reader credentials must be nonempty and different" >&2
  exit 1
fi
export TAB_ADMIN_PASSWORD
collections="social.arabica.alpha.bean,social.arabica.alpha.brew,social.arabica.alpha.brewer,social.arabica.alpha.comment,social.arabica.alpha.grinder,social.arabica.alpha.like,social.arabica.alpha.recipe,social.arabica.alpha.roaster"
export TAB_COLLECTION_FILTERS="$collections" TAB_LIGHT_RAIL_SIGNAL_COLLECTIONS="$collections"
export TAB_FULL_NETWORK=false TAB_DISABLE_ACKS=false TAB_NO_REPLAY=false
export TAB_WEBHOOK_URL="" TAB_OUTBOX_ONLY=false TAB_SIGNAL_COLLECTION=""
export TAB_JETSTREAM_URL="${TAB_JETSTREAM_URL:-https://jetstream1.us-east.bsky.network}"
export TAB_LIGHT_RAIL_URL="${TAB_LIGHT_RAIL_URL:-https://lightrail.microcosm.blue}"
export TAB_RESYNC_PARALLELISM="${TAB_RESYNC_PARALLELISM:-2}"
export TAB_FIREHOSE_PARALLELISM=2 TAB_OUTBOX_PARALLELISM=1 TAB_MAX_DB_CONNS=4
export ARABICA_INDEX_LISTEN="127.0.0.1:$index_port"
export ARABICA_INDEX_DB_PATH="$state/index.db"
export ARABICA_INDEX_PASSWORD_FILE="$state/reader-password"
export ARABICA_INDEX_TAB_URL="ws://127.0.0.1:$tab_port/channel"
export ARABICA_INDEX_TAB_PASSWORD_FILE="$state/tab-password"
export ARABICA_INDEX_RETENTION_EVENTS="${ARABICA_INDEX_RETENTION_EVENTS:-100000}"
pids=()
cleanup() {
  trap '' INT TERM
  if (( ${#pids[@]} )); then
    kill -TERM "${pids[@]}" 2>/dev/null || true
    tail_args=()
    for pid in "${pids[@]}"; do tail_args+=("--pid=$pid"); done
    timeout 30 tail "${tail_args[@]}" -f /dev/null || true
    kill -KILL "${pids[@]}" 2>/dev/null || true
    wait "${pids[@]}" 2>/dev/null || true
  fi
}
trap 'cleanup' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
cd "$state"
echo "Backfill state: $state"
echo "Reader API: http://127.0.0.1:$index_port (username arabica; password file $state/reader-password)"
echo "Ctrl+C stops both services; databases and credentials are retained."
tab run --bind "127.0.0.1:$tab_port" --db-url "sqlite://$state/tab.db" --ident-cache-size 10000 &
pids+=("$!")
arabica-index &
pids+=("$!")
status=0
wait -n "${pids[@]}" || status=$?
echo "Backfill service exited (status $status); stopping the stack" >&2
if (( status == 0 )); then status=1; fi
cleanup
trap - EXIT
exit "$status"
