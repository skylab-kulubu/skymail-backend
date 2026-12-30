#!/usr/bin/env bash
# Runs check.sh on a small repository made here: a base branch, and pull requests into it.
set -euo pipefail

check=$(cd "$(dirname "$0")" && pwd)/check.sh
repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
cd "$repo"
git init -q -b main
git config user.name test
git config user.email test@example.invalid
git config commit.gpgsign false

# commit VERSION...: a commit that adds these migrations.
commit() {
  local version
  mkdir -p db/migrations
  for version in "$@"; do
    echo 'SELECT 1;' | tee "db/migrations/${version}_x.up.sql" >"db/migrations/${version}_x.down.sql"
  done
  git add -A
  git commit -q --allow-empty -m "add $*"
}

failed=0
# expect NAME WANT BASE [TEXT]: check.sh BASE exits with WANT and says TEXT.
expect() {
  local name=$1 want=$2 base=$3 text=${4:-} got=0 said
  said=$("$check" "$base" 2>&1) || got=$?
  if [[ $got == "$want" && $said == *"$text"* ]]; then
    echo "ok    $name"
  else
    failed=1
    printf 'FAIL  %s: exit %s, want %s with "%s"\n%s\n' "$name" "$got" "$want" "$text" "$said"
  fi
}

commit
git switch -q -c first && commit 20260101000000
expect "the first migration" 0 main

git switch -q main && commit 20260101000000 20260301000000
git switch -q -c higher && commit 20260401000000 20260402000000
expect "after the base's last one" 0 main

git switch -q -c none main && commit
expect "no new migration" 0 main 20260301000000

git switch -q -c lower main && commit 20260201000000 20260401000000
expect "one of two is before the base's last one" 1 main "Göç numarası 20260201000000, hedef daldaki son göçten (20260301000000) büyük olmalı"

git switch -q -c same main && echo 'SELECT 2;' >db/migrations/20260301000000_other.up.sql && commit
expect "the base's last number again" 1 main 20260301000000_other.up.sql

# Stacked: 20260401 is after main's last one, but not after the base branch's.
git switch -q -c base main && commit 20260501000000
git switch -q -c stacked && commit 20260401000000
expect "a stacked pull request is held to its own base" 1 base "(20260501000000)"
git switch -q -c stacked-higher base && commit 20260601000000
expect "a stacked pull request after its base" 0 base

# The base went on after the pull request was cut: its merge commit is what is checked.
git switch -q -c open main && commit 20260401000000
git switch -q main && commit 20260501000000
git switch -q --detach main && git merge -q --no-edit open
expect "the base's newer migration" 1 HEAD^1 "(20260501000000)"

expect "an unknown base" 2 nowhere "Taban commit bulunamadı"
exit "$failed"
