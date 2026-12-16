#!/bin/sh
# Backs up the database.
set -eu

REMOTE_FOLDER=$1

PATH="$PATH:$HOME/.local/bin"
DB="$HOME/var/jiami/data/sqlite.db"
DST="$REMOTE_FOLDER/sqlite.db.gz"

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

# VACUUM INTO takes a consistent snapshot while jiami keeps running.
# The timeout waits out jiami's write locks instead of failing with SQLITE_BUSY.
sqlite3 -cmd ".timeout 60000" "$DB" "VACUUM INTO '$TMP_DIR/sqlite.db'"
sqlite3 "$TMP_DIR/sqlite.db" "PRAGMA integrity_check" | grep -qx ok
gzip "$TMP_DIR/sqlite.db"

aws s3 cp --only-show-errors "$TMP_DIR/sqlite.db.gz" "$DST"
