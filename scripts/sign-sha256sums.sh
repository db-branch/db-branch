#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo "usage: $0 <sha256sums-file> [fpr-file]" >&2
  exit 1
fi

sums_file="$1"
script_dir="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "$script_dir/.." && pwd)"
fpr_file="${2:-$repo_root/packaging/apt-signing-key.fpr}"
asc_file="${sums_file}.asc"

if [ -z "${APT_SIGNING_KEY:-}" ] || [ ! -s "$fpr_file" ]; then
  rm -f "$asc_file"
  echo "::warning::APT_SIGNING_KEY not set; skipping $(basename "$asc_file") signature"
  exit 0
fi

gnupghome="$(mktemp -d /tmp/dbb-gpg.XXXXXX)"
chmod 700 "$gnupghome"
cleanup() {
  GNUPGHOME="$gnupghome" gpgconf --kill gpg-agent >/dev/null 2>&1 || true
  rm -rf "$gnupghome"
}
trap cleanup EXIT
export GNUPGHOME="$gnupghome"

printf '%s\n' "$APT_SIGNING_KEY" | gpg --batch --import
fpr="$(gpg --list-secret-keys --with-colons | awk -F: '/^fpr/ {print $10; exit}')"
want="$(tr -d ' \r\n' < "$fpr_file")"
if [ "$fpr" != "$want" ]; then
  rm -f "$asc_file"
  echo "::warning::imported GPG key $fpr does not match $want; skipping $(basename "$asc_file")"
  exit 0
fi

if ! printf '%s\n' "${GPG_PASSPHRASE:-}" | gpg --batch --yes --pinentry-mode loopback --passphrase-fd 0 --armor --detach-sign -u "$fpr" -o "$asc_file" "$sums_file"; then
  rm -f "$asc_file"
  echo "::warning::GPG signing of $(basename "$sums_file") failed (missing or invalid APT_SIGNING_PASSPHRASE?); continuing without $(basename "$asc_file")"
fi
