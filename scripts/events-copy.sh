#!/usr/bin/env bash
# internal/events is core-backend's consumer, copied (ADR-0071's 2026-12-04
# addendum: the same pattern): until a shared module exists, the copy must
# stay what core has at the commit internal/events/UPSTREAM names.
#
#   scripts/events-copy.sh check <core-backend checkout>   CI: fails on any difference
#   scripts/events-copy.sh sync  <core-backend checkout>   writes the copy anew
#
# The checkout must be at UPSTREAM's commit. Only the production files are
# compared; the tests are adapted (Keycloak's parts left out, SkyMail's
# migrations) and config.go is SkyMail's own.
set -euo pipefail

mode=${1:-}
core=${2:-}
[[ ( "$mode" == check || "$mode" == sync ) && -d "$core/internal/events" ]] || {
  echo "usage: $0 check|sync <core-backend checkout>" >&2
  exit 2
}
root=$(cd "$(dirname "$0")/.." && pwd)
upstream=$(tr -d '[:space:]' < "$root/internal/events/UPSTREAM")
sha=${upstream##*@}
have=$(git -C "$core" rev-parse HEAD)
[[ "$have" == "$sha" ]] || { echo "the core-backend checkout is at $have, UPSTREAM names $sha" >&2; exit 1; }

files=(consumer.go deliver.go envelope.go handler.go metrics.go postgres.go publish_conn.go retention.go retry.go)

# expected is the copy of core's file $1: the copy's header, then core's text
# with SkyMail's names.
expected() {
  printf '%s\n%s\n\n' \
    "// Bu dosya skylab-kulubu/core-backend@${sha:0:8} internal/events/$1 dosyasından kopyalanmıştır" \
    "// (core'un tüketicisi; scripts/events-copy.sh, ADR-0071 eki 2026-12-04: aynı kalıp)."
  sed -e 's#github.com/skylab-kulubu/core-backend/#github.com/skylab-kulubu/skymail-backend/#g' \
      -e 's/skylab_events_/skymail_events_/g' \
      -e 's/RetryExchange = "core.retry"/RetryExchange = "skymail.retry"/' \
      -e 's/"core-backend-publisher"/"skymail-backend-publisher"/g' \
      -e 's/"core-backend")/"skymail-backend")/' \
      -e 's/"core-backend" in the management UI/"skymail-backend" in the management UI/' \
      "$core/internal/events/$1"
}

status=0
for f in "${files[@]}"; do
  if [[ "$mode" == sync ]]; then
    expected "$f" > "$root/internal/events/$f"
    continue
  fi
  if ! diff -u <(expected "$f") "$root/internal/events/$f"; then
    echo "internal/events/$f differs from core-backend@${sha:0:8} (scripts/events-copy.sh sync)" >&2
    status=1
  fi
done
exit $status
