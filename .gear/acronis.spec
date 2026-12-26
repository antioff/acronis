# acronis.spec - viewer and extractor of Acronis backup archives
# (.tib and .tibx) with a window, packaged for ALT Linux p11 (AltLinux).
#
# NOTE (ASCII header): rpmbuild in ALT checks the beginning of a spec file
# and refuses it ("does not appear to be a specfile") when it contains
# non-ASCII bytes. This English header is therefore kept longer than 1 KiB
# and all detailed comments in Russian follow below it. Do not shorten it
# and do not put Russian text above the line of dashes.
#
# Package summary: a PyQt6 window that opens Acronis True Image and Acronis
# Cyber Protect archives read-only, shows the files of every backup in the
# chain, searches, extracts files and folders, saves a disk or a partition
# as a raw image and verifies checksums. The formats are read by untib
# (https://github.com/atdt/untib, MIT), its command line tool is included.
# No Acronis code or files are used, the project is not affiliated with
# Acronis.
#
# Sources: untib/ is the upstream tree at the commit in untib.commit,
# vendor/ holds the Go modules (go mod vendor). The build needs no network.
#
# Build: ~/aflinux/git/RPM/build-gear.sh acronis (hasher p11).
# Update: ./update-sources.sh [-c]. Maintainer notes: README.md.
# -------------------------------------------------------------------------
# Окно (gui/) запускает помощника (helper/main.go) и общается с ним строками
# JSON. Помощник собирается внутри дерева untib: internal/tib доступен только
# оттуда. Туда же копируется ext/ (чтение ext2/3/4), patches/ подключает его.
# Каталог untib/ в git остаётся без изменений.
#
# До 0.2 пакет назывался acronis-extract.

Name: acronis
Version: 0.2
Release: alt1
Summary: Viewer and extractor of Acronis archives (.tib, .tibx)
Summary(ru_RU.UTF-8): Просмотр архивов Acronis (.tib, .tibx) и извлечение файлов
# untib, acronis-tib, tib-recover: MIT; klauspost/compress, golang.org/x: BSD
License: MIT and BSD-3-Clause and Apache-2.0
Group: Archiving/Backup
Url: https://github.com/atdt/untib
Packager: antioff <nobody@altlinux.org>

Source0: %name-%version.tar
Source1: untib-%version.tar
Source2: vendor-%version.tar

BuildRequires(pre): rpm-build-python3
BuildRequires: golang
# для %%check: окно проверяется без экрана
BuildRequires: python3-module-PyQt6 fonts-ttf-dejavu
# для %%check: тома ext2/3/4 создаются mke2fs и сверяются с исходными файлами
BuildRequires: e2fsprogs
Requires: icon-theme-hicolor
Provides: acronis-extract = %EVR
Obsoletes: acronis-extract < %EVR

%description
A window for Acronis backup archives (.tib and .tibx). It shows the files of
file-level backups and of NTFS, FAT, exFAT and ext2/3/4 partitions in disk images, for
every backup in an incremental chain, extracts files and folders, saves a disk
or a partition as a raw image and verifies the archive. Split and encrypted
archives are supported. Archives are opened read-only. The command line tool
untib is included. This is an independent open source program, it is not
affiliated with Acronis.

%description -l ru_RU.UTF-8
Окно для резервных копий Acronis (.tib и .tibx). Показывает файлы в копиях
файлов и папок и в образах дисков (разделы NTFS, FAT, exFAT, ext2/3/4) для каждой копии
в цепочке, извлекает файлы и папки, сохраняет диск или раздел в файл образа,
проверяет архив. Понимает архивы из нескольких частей и зашифрованные (нужен
пароль). Архивы открываются только на чтение. В пакете есть и команда untib.
Это независимая открытая программа, с компанией Acronis она не связана.

%prep
%setup -a1 -a2
mv vendor untib/
mkdir untib/cmd/acronis-helper
cp helper/*.go untib/cmd/acronis-helper/
cp -r ext used tibw untib/internal/
patch -d untib -p1 < patches/untib-ext.patch
sed -i 's|@VERSION@|%version|; s|@HELPER@|%_libexecdir/%name/helper|' gui/acronis.py

%build
export CGO_ENABLED=0 GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local
export GOCACHE=$PWD/.gocache GOPATH=$PWD/.gopath
cd untib
go build -trimpath -ldflags "-X main.version=git.$(head -c 7 ../untib.commit)" -o ../bin/untib ./cmd/untib
go build -trimpath -o ../bin/helper ./cmd/acronis-helper

%install
install -Dpm755 bin/untib %buildroot%_bindir/untib
install -Dpm755 bin/helper %buildroot%_libexecdir/%name/helper
install -Dpm755 gui/acronis.py %buildroot%_bindir/%name
install -Dpm644 data/%name.desktop %buildroot%_desktopdir/%name.desktop
install -Dpm644 data/%name.xml %buildroot%_datadir/mime/packages/%name.xml
install -Dpm644 data/%name.svg %buildroot%_iconsdir/hicolor/scalable/apps/%name.svg
cp -p untib/LICENSE LICENSE.untib
cp -p untib/NOTICE NOTICE.untib

%check
export CGO_ENABLED=0 GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local
export GOCACHE=$PWD/.gocache GOPATH=$PWD/.gopath
# проверки untib и окна независимы и идут одновременно
(cd untib && go vet ./cmd/acronis-helper && go test ./...) & gotest=$!
export PYTHONDONTWRITEBYTECODE=1 ACRONIS_HELPER=$PWD/bin/helper
python3 tests/test_gui.py untib/testdata/fixtures
wait $gotest

%files
%doc README.md LICENSE LICENSE.untib NOTICE.untib untib/TIB_FORMAT.md untib/TIBX_FORMAT.md
%_bindir/%name
%_bindir/untib
%_libexecdir/%name
%_desktopdir/%name.desktop
%_datadir/mime/packages/%name.xml
%_iconsdir/hicolor/scalable/apps/%name.svg

%changelog
* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.2-alt1
- Renamed from acronis-extract.
- Files on ext2, ext3 and ext4 partitions of disk images can be viewed and
  extracted.

* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.1-alt1
- Initial build for p11 (AltLinux): own window over untib a1ab93b.
