#!/usr/bin/env bash
# check.sh BASE [HEAD]: every migration HEAD adds to BASE is numbered after BASE's last one.
#
# golang-migrate keeps one version for the whole database: on a database that already ran BASE's
# last migration, a lower number merged later is skipped without a word.
set -euo pipefail

base=${1:?kullanım: check.sh TABAN [UÇ]}
head=${2:-HEAD}
dir=db/migrations

# versions REF: the up migrations of the tree, "<14 digits> <path>" a line.
versions() {
  git ls-tree -r --name-only "$1" -- "$dir/" | sed -nE 's,^.*/([0-9]{14})_[^/]*\.up\.sql$,\1 &,p' | LC_ALL=C sort
}

git rev-parse --verify --quiet "$base^{commit}" >/dev/null || { echo "Taban commit bulunamadı: $base" >&2; exit 2; }
git rev-parse --verify --quiet "$head^{commit}" >/dev/null || { echo "Uç commit bulunamadı: $head" >&2; exit 2; }
at_base=$(versions "$base")
at_head=$(versions "$head")
last=$(tail -n 1 <<<"$at_base")
last=${last%% *}

wrong=0
while read -r version path; do
  [[ -n $version ]] || continue
  if [[ $version == "$last" || $version < $last ]]; then
    wrong=1
    echo "::error file=$path::Göç numarası $version, hedef daldaki son göçten ($last) büyük olmalı. Küçük numara, son göçü çalıştırmış veritabanında sessizce atlanır. Dosyaları (.up.sql ve .down.sql) daha büyük bir numarayla yeniden adlandırın."
  fi
done < <(LC_ALL=C comm -13 <(printf '%s\n' "$at_base") <(printf '%s\n' "$at_head"))

((wrong == 0)) || exit 1
echo "Göç sırası doğru: hedef daldaki son göç ${last:-yok}."
