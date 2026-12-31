#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"

POD=$(kubectl -n juicefs-system get pods \
  --field-selector=status.phase=Running -o name \
  | grep '/juicefs-.*-juicefs-files-' | head -n 1 | cut -d/ -f2)
test -n "$POD" || { echo "JuiceFS mount pod not found" >&2; exit 1; }
echo "Using mount pod: $POD"

kubectl -n juicefs-system exec "$POD" -- sh -s <<'EOF'
set -eu
MNT=/jfs/juicefs-files
LOG=/tmp/juicefs-stats-$(date +%s).log

juicefs stats -c 900 "$MNT" >"$LOG" 2>&1 &
STATS_PID=$!
trap 'kill "$STATS_PID" 2>/dev/null || true' EXIT
sleep 2

echo "=== 4-thread benchmark (4 x 1 GiB big files, 4 x 200 small files) ==="
juicefs bench "$MNT" -p 4 --small-file-count 200

kill "$STATS_PID" 2>/dev/null || true
wait "$STATS_PID" 2>/dev/null || true
trap - EXIT

CONVERTED=$(mktemp)
tr '|' ' ' <"$LOG" >"$CONVERTED"

echo "=== samples with object/blockcache I/O or meta ops ==="
awk '
  NR <= 2 { print; next }
  $8+0 > 0 || $10+0 > 0 || $11+0 > 0 || $12+0 > 0 || $13+0 > 0 { print }
' "$CONVERTED" | tail -n 80

echo "=== averages over captured samples ==="
awk '
  NR > 2 && NF >= 13 {
    n++
    fops += $4; flat += $5; mops += $8; mlat += $9
    bcrd += $10; bcwr += $11; get += $12; put += $13
    if ($1+0 > cpu) cpu = $1+0
  }
  END {
    if (n == 0) { print "no samples"; exit }
    printf "samples=%d fuse_ops/s=%.1f fuse_lat_avg=%.1f meta_ops/s=%.1f meta_lat_avg=%.1f cache_read/s=%.1f cache_write/s=%.1f object_get/s=%.1f object_put/s=%.1f cpu_peak=%.1f%%\n", \
      n, fops/n, flat/n, mops/n, mlat/n, bcrd/n, bcwr/n, get/n, put/n, cpu
  }
' "$CONVERTED"
rm -f "$CONVERTED"
echo "Full raw stats log is at $LOG (inside the mount pod)"
EOF
