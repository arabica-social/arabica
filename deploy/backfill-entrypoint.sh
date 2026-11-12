#!/bin/sh
set -eu
umask 077
read_password() {
    password=$(cat "$1")
    cr=$(printf '\r')
    case "$password" in
        *"$cr"*) echo "Password files must use LF line endings, not CRLF" >&2; exit 1 ;;
    esac
    printf '%s' "$password"
}
if [ "$1" = tab ]; then
    TAB_ADMIN_PASSWORD=$(read_password /run/secrets/tab-admin-password)
    if [ -z "$TAB_ADMIN_PASSWORD" ]; then
        echo "Tab admin password must not be empty" >&2
        exit 1
    fi
    export TAB_ADMIN_PASSWORD
elif [ "$1" = arabica-index ]; then
    tab_password=$(read_password /run/secrets/tab-admin-password)
    reader_password=$(read_password /run/secrets/index-reader-password)
    if [ -n "$tab_password" ] && [ "$tab_password" = "$reader_password" ]; then
        echo "Tab admin and index reader passwords must be different" >&2
        exit 1
    fi
fi
exec "$@"
