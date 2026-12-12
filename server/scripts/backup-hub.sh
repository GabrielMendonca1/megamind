#!/usr/bin/env bash
# Run on the Docker host with access to the PocketBase volume.
set -euo pipefail
export LC_ALL=C
umask 077

missing=()
for tool in sqlite3 flock realpath sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || missing+=("$tool")
done
if (( ${#missing[@]} )); then
  printf 'Missing required host tools: %s (install sqlite3, util-linux and GNU coreutils).\n' "${missing[*]}" >&2
  exit 1
fi

if (( $# < 2 || $# > 3 )); then
  echo "Usage: $0 /absolute/path/to/data.db /absolute/backup/directory [keep=7]" >&2
  exit 2
fi
source_db=$1
backup_dir=$2
keep=${3-7}
if [[ $source_db != /* || $backup_dir != /* || ! $keep =~ ^[1-9][0-9]{0,8}$ ]]; then
  echo 'Use absolute paths and a positive retention count (up to 9 digits).' >&2
  exit 2
fi
if [[ ! -f $source_db || ! -s $source_db ]]; then
  echo "Missing or empty source database: $source_db" >&2
  exit 1
fi

# Each source database gets its own subdirectory, so retention never touches
# snapshots of another database sharing the same backup directory.
# Docker volume paths (.../volumes/<name>/_data/...) use the volume name; the
# hash of the canonical source path keeps distinct sources apart.
source_db=$(realpath -e -- "$source_db")
if [[ $source_db =~ /volumes/([^/]+)/_data/ ]]; then
  label=${BASH_REMATCH[1]}
else
  label=${source_db%/*}
  label=${label##*/}
fi
label=$(printf '%s' "$label" | tr -c 'A-Za-z0-9._-' '_')
label=${label#.}
hash=$(printf '%s' "$source_db" | sha256sum)
origin_dir="$backup_dir/${label:-root}-${hash:0:12}"

mkdir -p -- "$origin_dir"
# Serialize publication and retention for this source.
exec 9>"$origin_dir/.backup.lock"
if ! flock -n 9; then
  echo "Cannot acquire backup lock in $origin_dir" >&2
  exit 1
fi

staging=$(mktemp -d "$origin_dir/.pending.XXXXXXXX")
trap 'rm -rf -- "$staging"' EXIT
trap 'exit 1' HUP INT TERM

sqlite() {
  sqlite3 -batch -bail -readonly -init /dev/null "$@"
}

# The shell's .backup uses the SQLite online backup API, including committed WAL data.
(
  cd "$staging"
  sqlite "$source_db" '.timeout 10000' '.backup data.db'
)
integrity=$(sqlite "$staging/data.db" 'PRAGMA integrity_check;')
if [[ $integrity != ok ]]; then
  printf 'Backup integrity_check failed: %s\n' "$integrity" >&2
  exit 1
fi

stamp=$(date -u +%Y%m%dT%H%M%S.%NZ)
snapshot="$origin_dir/hub-data-$stamp-${staging##*.}.db"
mv -- "$staging/data.db" "$snapshot"

# Bash expands this glob in chronological order (UTC timestamp, C locale).
shopt -s nullglob
snapshots=("$origin_dir"/hub-data-????????T??????.?????????Z-????????.db)
for ((i = 0; i < ${#snapshots[@]} - keep; i++)); do
  rm -f -- "${snapshots[i]}"
done
printf 'Verified SQLite backup: %s\n' "$snapshot"
