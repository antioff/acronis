#!/bin/sh -eu
# Собрать acronis для ALT p8 i586 (ISO для старых ПК) и положить в ~/aflinux/repo-p8.
# Собирается последний коммит. Программы на Go собираются в hasher p11 (в p8
# старый Go), пакет и проверка окна в hasher p8: подробности в p8/acronis.spec.
cd "$(dirname "$0")"
P11="${P11:-/srv/a_zamilov/hasher_p11}"
P8="${P8:-/srv/a_zamilov/hasher_p8_i586}"
REPO="${REPO:-$HOME/aflinux/repo-p8}"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP:?}"' EXIT
ver="$(sed -n 's/^Version: //p' .gear/acronis.spec)"
rel="$(sed -n 's/^Release: //p' .gear/acronis.spec)"
top="$TMP/acronis-$ver"
mkdir -p "$top/bin" "$TMP/SRPMS"
git archive HEAD | tar -C "$top" -x

echo "== Go в $P11"
hsh --number=0 --initroot-only --apt-config="$HOME/apt/apt.conf.p11.x86_64" "$P11"
hsh-install --number=0 "$P11" golang >/dev/null
tar -C "$top" -cf "$P11/chroot/.in/src.tar" .
cat > "$P11/chroot/.in/go386.sh" <<'X'
set -e
rm -rf ~/go386; mkdir ~/go386; cd ~/go386; tar xf /.in/src.tar
cp -r vendor untib/; mkdir untib/cmd/acronis-helper; cp helper/*.go untib/cmd/acronis-helper/
cp -r ext used tibw untib/internal/; patch -s -d untib -p1 < patches/untib-ext.patch; cd untib
export GOARCH=386 GO386=softfloat CGO_ENABLED=0 GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local GOCACHE=$HOME/go386/cache GOPATH=$HOME/go386/path
go build -trimpath -ldflags "-s -w" -o /.out/acronis-helper-386 ./cmd/acronis-helper
go build -trimpath -ldflags "-s -w -X main.version=git.$(head -c 7 ../untib.commit)" -o /.out/untib-386 ./cmd/untib
rm -rf ~/go386
X
hsh-run --number=0 --mountpoints=/proc "$P11" -- sh /.in/go386.sh
cp "$P11/chroot/.out/acronis-helper-386" "$top/bin/helper"
cp "$P11/chroot/.out/untib-386" "$top/bin/untib"

echo "== пакет в $P8"
cp "$top/untib/LICENSE" "$top/LICENSE.untib"; cp "$top/untib/NOTICE" "$top/NOTICE.untib"
mv "$top/untib/testdata" "$TMP/testdata"
rm -rf "$top/vendor" "$top/untib" "$top/.gear" "$top/p8"
mkdir "$top/untib"; mv "$TMP/testdata" "$top/untib/"
tar -C "$TMP" --owner=root --group=root -cf "$TMP/acronis-$ver.tar" "acronis-$ver"
{ sed "s/@VERSION@/$ver/; s/@RELEASE@/$rel/" p8/acronis.spec; sed -n '/^%changelog/,$p' .gear/acronis.spec; } > "$TMP/acronis.spec"
rpmbuild -bs --nodeps --define "_sourcedir $TMP" --define "_srcrpmdir $TMP/SRPMS" --define "_topdir $TMP" \
	--define "_source_payload w9.gzdio" --define "_source_filedigest_algorithm 1" "$TMP/acronis.spec"
touch "$TMP/mark"
hsh --number=0 --apt-config="$HOME/apt/apt.conf.p8.i586" --target=i586 --no-sisyphus-check "$P8" "$TMP"/SRPMS/*.src.rpm
new="$(find "$P8/repo/i586/RPMS.hasher" -name 'acronis-[0-9]*.rpm' -newer "$TMP/mark")"
[ -n "$new" ] || { echo "нет нового rpm" >&2; exit 1; }
rm -f "$REPO"/i586/RPMS.aflinux/acronis-[0-9]*.rpm "$REPO"/srpm/acronis-[0-9]*.src.rpm
cp -v $new "$REPO/i586/RPMS.aflinux/"
cp -v "$TMP"/SRPMS/*.src.rpm "$REPO/srpm/"
genbasedir --bloat --topdir="$REPO" i586 aflinux
echo "готово: $REPO"
