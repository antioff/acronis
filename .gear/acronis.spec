# acronis.spec - viewer and extractor of Acronis backup archives
# (.tib and .tibx) with a window, packaged for ALT Linux p11 (AltLinux).
#
# NOTE (ASCII header): rpmbuild in ALT checks the beginning of a spec file
# and refuses it ("does not appear to be a specfile") when it contains
# non-ASCII bytes. This English header is therefore kept longer than 1 KiB
# and all detailed comments in Russian follow below it. Do not shorten it
# and do not put Russian text above the line of dashes.
#
# Package summary: a window (PyQt6) that takes disks into .tib archives,
# writes archives back to disks, opens Acronis True Image and Acronis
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

# the same path in p11 and p8: the boot menu item of the ISO starts live-x from it
%define _libexecdir /usr/libexec

Name: acronis
Version: 0.5
Release: alt4
Summary: Disk imaging to Acronis .tib archives, restore and file extraction (.tib, .tibx)
Summary(ru_RU.UTF-8): Образы дисков в архивах Acronis (.tib, .tibx): снятие, запись, извлечение файлов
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
# для %%check: снятие и запись томов (helper/roundtrip_test.go)
BuildRequires: dosfstools btrfs-progs xfsprogs ddrescue
# ddrescue: спасение дисков; ntfs-3g и cabextract: подготовка Windows к VirtualBox
# the import is inside try (PyQt5 in p8), rpm does not find it by itself
Requires: python3-module-PyQt6
Requires: icon-theme-hicolor polkit ddrescue ntfs-3g cabextract
Provides: acronis-extract = %EVR
Obsoletes: acronis-extract < %EVR

%description
Takes disks and partitions into Acronis .tib archives, writes archives back to
a disk so that the computer boots from it, and shows and extracts files from
.tib and .tibx archives. Only used space is stored for FAT, exFAT, NTFS,
ext2/3/4, XFS, Btrfs, F2FS, ReiserFS, JFS, HFS+, swap, also inside LVM and
RAID 1; other volumes are copied sector by sector. Archives open in Acronis
True Image 2020. Split and encrypted archives can be read. The command line
tool untib is included. This is an independent open source program, it is not
affiliated with Acronis.

Failing disks are rescued with GNU ddrescue, disks and archives can be turned
into VirtualBox machines.

%description -l ru_RU.UTF-8
Снимает диски и разделы в архивы Acronis .tib, записывает архивы обратно на
диск, чтобы компьютер с него загрузился, показывает и извлекает файлы из
архивов .tib и .tibx. С томов FAT, exFAT, NTFS, ext2/3/4, XFS, Btrfs, F2FS,
ReiserFS, JFS, HFS+, swap, в том числе внутри LVM и RAID 1, берётся только
занятое место, остальные тома копируются посекторно. Архивы открываются в
Acronis True Image 2020. Читаются архивы из нескольких частей и зашифрованные.
В пакете есть и команда untib. Это независимая открытая программа, с
компанией Acronis она не связана.

Плохо читаемые диски спасаются через GNU ddrescue с картой прочитанного. Диск
или архив можно превратить в машину VirtualBox.

%prep
%setup -a1 -a2
mv vendor untib/
mkdir untib/cmd/acronis-helper
cp helper/*.go untib/cmd/acronis-helper/
cp -r ext used tibw untib/internal/
patch -d untib -p1 < patches/untib-ext.patch
sed -i 's|@VERSION@|%version|; s|@HELPER@|%_libexecdir/%name/helper|' gui/acronis.py data/*.policy

%build
export CGO_ENABLED=0 GOFLAGS=-mod=vendor GOPROXY=off GOTOOLCHAIN=local
export GOCACHE=$PWD/.gocache GOPATH=$PWD/.gopath
cd untib
go build -trimpath -ldflags "-X main.version=git.$(head -c 7 ../untib.commit)" -o ../bin/untib ./cmd/untib
go build -trimpath -o ../bin/helper ./cmd/acronis-helper

%install
install -Dpm755 bin/untib %buildroot%_bindir/untib
ln -s untib %buildroot%_bindir/%name-cli
install -Dpm755 bin/helper %buildroot%_libexecdir/%name/helper
install -Dpm755 gui/acronis.py %buildroot%_bindir/%name
install -Dpm644 data/%name.desktop %buildroot%_desktopdir/%name.desktop
install -Dpm644 data/%name.xml %buildroot%_datadir/mime/packages/%name.xml
install -Dpm644 data/%name.svg %buildroot%_iconsdir/hicolor/scalable/apps/%name.svg
install -Dpm755 data/live-x %buildroot%_libexecdir/%name/live-x
install -Dpm644 data/org.altlinux.acronis.policy %buildroot%_datadir/polkit-1/actions/org.altlinux.acronis.policy
cp -p untib/LICENSE LICENSE.untib
cp -p untib/NOTICE NOTICE.untib

%check
export PATH=$PATH:/sbin:/usr/sbin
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
%_bindir/%name-cli
%_bindir/untib
%_libexecdir/%name
%_desktopdir/%name.desktop
%_datadir/mime/packages/%name.xml
%_datadir/polkit-1/actions/org.altlinux.acronis.policy
%_iconsdir/hicolor/scalable/apps/%name.svg

%changelog
* Sun Dec 27 2026 antioff <nobody@altlinux.org> 0.5-alt4
- README: spelling of the second name (acroafal).

* Sun Dec 27 2026 antioff <nobody@altlinux.org> 0.5-alt3
- acronis-cli: console program, a link to untib.

* Sun Dec 27 2026 antioff <nobody@altlinux.org> 0.5-alt2
- The button, menu item and window that write an archive or an image to a disk
  are now called "Restore image" (in Russian).

* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.5-alt1
- Dynamic VHD files (also from VirtualBox and Hyper-V) can be written to a disk
  and taken into .tib. Before they were taken for a raw image and written as is.
- VHDX, VDI, VMDK, QCOW2, differencing and damaged VHD files are refused.
- intelppm and agp440 get their former start type back when Windows 2000, XP or
  2003 prepared for VirtualBox is written to a disk.
- Fixed: nbd devices were not released, on a busy disk the preparation of
  Windows for VirtualBox could be skipped.

* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.4-alt1
- Failing disks can be rescued with ddrescue: byte copy (VHD or raw) with a map
  of the disk, an interrupted rescue can be continued.
- A disk or an archive can be turned into a VirtualBox machine (VHD and .vbox),
  the disk controller driver is enabled in Windows inside the VHD.

* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.3-alt1
- Disks and partitions can be taken into .tib archives and written back.
- Files on XFS, Btrfs, F2FS, ReiserFS, JFS, HFS+, ZFS volumes and inside LVM
  and RAID 1 can be viewed and extracted (needs root).
- A disk can be copied straight to another disk.
- The window also works with PyQt5 and Python 3.5 (ALT p8).

* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.2-alt1
- Renamed from acronis-extract.
- Files on ext2, ext3 and ext4 partitions of disk images can be viewed and
  extracted.

* Sat Dec 26 2026 antioff <nobody@altlinux.org> 0.1-alt1
- Initial build for p11 (AltLinux): own window over untib a1ab93b.
