#!/usr/bin/env bash
# Smoke test of an installed db-branch node: load, clone, checkpoint, restore,
# pause/resume, reset and delete, for MySQL and PostgreSQL. It creates only its
# own bases and branches (prefix vfy<time>) and removes them on exit.
# Usage (on the node, as a db-branch-admin member): bash smoke.sh [mysql postgres]
set -euo pipefail

prefix="vfy$(date +%H%M%S)"
engines=("${@:-mysql postgres}")
read -ra engines <<<"${engines[*]}"
branches=()
bases=()

cleanup() {
  rc=$?
  for b in "${branches[@]}"; do db-branch branch delete "$b" >/dev/null 2>&1 || echo "LEFTOVER branch $b"; done
  for b in "${bases[@]}"; do db-branch base delete "$b" >/dev/null 2>&1 || echo "LEFTOVER base $b"; done
  [ "$rc" -eq 0 ] && echo "SMOKE OK" || echo "SMOKE FAILED (rc=$rc)"
}
trap cleanup EXIT

# query <engine> <branch> <sql>: prints the bare result. The DSN is never echoed.
query() {
  local dsn userinfo hostport user pass host port
  dsn=$(db-branch branch dsn "$2")
  userinfo=${dsn#*://}; userinfo=${userinfo%@*}
  hostport=${dsn##*@}; hostport=${hostport%%/*}
  user=${userinfo%%:*}; pass=${userinfo#*:}
  host=${hostport%:*}; port=${hostport##*:}
  if [ "$1" = mysql ]; then
    MYSQL_PWD=$pass mysql -h "$host" -P "$port" -u "$user" -N -B shop -e "$3"
  else
    PGPASSWORD=$pass LD_LIBRARY_PATH=$pglib "$psql" -h "$host" -p "$port" -U "$user" -d postgres -v ON_ERROR_STOP=1 -q -t -A -c "$3"
  fi
}

expect() { # expect <what> <want> <got>
  [ "$2" = "$3" ] || { echo "NG $1: want $2, got $3"; exit 1; }
  echo "ok $1"
}

# The runtime's psql needs the libpq of the same version (…/usr/lib/<triplet>).
psql=$(command -v psql || true)
pglib=""
if [ -z "$psql" ]; then
  psql=$(sudo -n find /var/lib/db-branch/runtimes/postgres -name psql -path '*/bin/*' | sort -V | tail -1)
  pglib="${psql%/postgresql/*}/$(uname -m)-linux-gnu"
fi

db-branch version
for engine in "${engines[@]}"; do
  base="$prefix-${engine:0:2}" br="$prefix-${engine:0:2}-b"
  bases+=("$base")
  db-branch base create-sample --engine "$engine" --name "$base" >/dev/null
  branches+=("$br")
  db-branch branch create "$br" --base "$base" --ttl 1h >/dev/null

  expect "$engine load" 50000 "$(query "$engine" "$br" 'SELECT COUNT(*) FROM orders')"
  db-branch branch checkpoint "$br" --name before >/dev/null
  query "$engine" "$br" 'DELETE FROM order_items'
  expect "$engine write" 0 "$(query "$engine" "$br" 'SELECT COUNT(*) FROM order_items')"
  db-branch branch restore "$br" before >/dev/null
  expect "$engine restore" 50000 "$(query "$engine" "$br" 'SELECT COUNT(*) FROM order_items')"
  db-branch branch pause "$br" >/dev/null
  db-branch branch resume "$br" >/dev/null
  expect "$engine resume" 100 "$(query "$engine" "$br" 'SELECT COUNT(*) FROM products')"
  query "$engine" "$br" 'DELETE FROM order_items'
  db-branch branch reset "$br" >/dev/null
  expect "$engine reset" 50000 "$(query "$engine" "$br" 'SELECT COUNT(*) FROM order_items')"
done
