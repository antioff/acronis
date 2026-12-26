#!/bin/sh -eu
# Обновить untib (github.com/atdt/untib) и его зависимости.
#
#   ./update-sources.sh [-n] [-c] [-r КОММИТ]
#     -n  только сравнить, ничего не менять
#     -r  взять этот коммит, тег или ветку вместо новейшего выпуска
#     -c  коммит, тег и сборка (../build-gear.sh)
URL=https://github.com/atdt/untib.git
CHECK=0 COMMIT=0 REV=""
while getopts ncr: o; do
	case "$o" in
	n) CHECK=1 ;; c) COMMIT=1 ;; r) REV="$OPTARG" ;;
	*) sed -n '2,8p' "$0"; exit 2 ;;
	esac
done
cd "$(dirname "$(readlink -f "$0")")"
G="$PWD" SPEC=.gear/acronis-extract.spec OLD="$(cat untib.commit)"
if [ "$COMMIT" = 1 ] && [ -n "$(git status --porcelain)" ]; then echo "есть незакоммиченные изменения" >&2; exit 1; fi
T="$(mktemp -d "${TMPDIR:-/tmp}/untib.XXXXXX")"
trap 'rm -rf "$T"' EXIT
git clone -q "$URL" "$T/src"
# новейший выпуск vX.Y.Z, без -rc
[ -n "$REV" ] || REV="$(git -C "$T/src" tag -l 'v*' | grep -E '^v[0-9.]+$' | sort -V | tail -1)"
NEW="$(git -C "$T/src" rev-parse -q --verify "origin/$REV^{commit}" || git -C "$T/src" rev-parse --verify "$REV^{commit}")"
echo "untib: сейчас $(echo "$OLD" | head -c 7), $REV: $(echo "$NEW" | head -c 7)"
if git -C "$T/src" merge-base --is-ancestor "$NEW" "$OLD"; then
	echo "обновлять нечего"
	exit 0
fi
[ "$CHECK" = 0 ] || exit 0
git -C "$T/src" -c advice.detachedHead=false checkout -q "$NEW"
# go.mod может требовать golang новее, чем в p11: GOTOOLCHAIN=local это покажет
(cd "$T/src" && GOTOOLCHAIN=local GOFLAGS=-mod=mod go mod vendor)
rm -rf untib vendor
mv "$T/src/vendor" vendor
mkdir untib
git -C "$T/src" archive "$NEW" | tar -x -C untib
echo "$NEW" > untib.commit
R="$(sed -n 's/^Release: *alt//p' "$SPEC" | head -1)"
sed -i "0,/^Release:.*/s//Release: alt$((R + 1))/" "$SPEC"
add_changelog -e "- untib updated to $REV ($(echo "$NEW" | head -c 7))." "$SPEC"
git add -A
git add -f untib vendor
[ "$COMMIT" = 1 ] || { echo "дальше: git commit, gear-create-tag, ../build-gear.sh acronis-extract"; exit 0; }
git commit -q -m "untib $REV"
gear-create-tag
"$G/../build-gear.sh" acronis-extract
