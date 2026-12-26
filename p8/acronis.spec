# acronis.spec for ALT p8 i586 (the ISO for old 32-bit computers, AltLinux).
#
# NOTE (ASCII header): rpmbuild in ALT checks the beginning of a spec file
# and refuses it when it contains non-ASCII bytes, so this header is in
# English. ALT p8 has Go 1.6 while untib needs Go 1.26, so the two Go programs
# are built beforehand by build-p8.sh in the p11 hasher from the same git tree
# (GOARCH=386, GO386=softfloat, static) and come here as bin/. Everything else
# (the window, its checks, menu files) is packaged from the same sources as in
# .gear/acronis.spec, which is the main spec: Version, Release and the
# changelog are taken from it by build-p8.sh. The window runs with PyQt5 and
# Python 3.5 here. Do not build this file by hand, run ./build-p8.sh.
# -------------------------------------------------------------------------
%define _libexecdir /usr/libexec
# статические программы Go: ни зависимостей, ни отладочных данных
%set_verify_elf_method skip
%add_debuginfo_skiplist /usr

Name: acronis
Version: @PKGVER@
Release: @PKGREL@
Summary: Disk imaging to Acronis .tib archives, restore and file extraction (.tib, .tibx)
License: MIT and BSD-3-Clause and Apache-2.0
Group: Archiving/Backup
Url: https://github.com/atdt/untib
Packager: antioff <nobody@altlinux.org>

Source0: %name-%version.tar
ExclusiveArch: %ix86

BuildRequires(pre): rpm-build-python3
# для %%check: окно проверяется без экрана
BuildRequires: python3-module-PyQt5 fonts-ttf-dejavu ddrescue
Requires: python3-module-PyQt5 icon-theme-hicolor polkit ddrescue ntfs-3g cabextract

%description
Takes disks and partitions into Acronis .tib archives, writes archives back to
a disk, copies a disk to a disk, shows and extracts files from .tib and .tibx
archives. This is an independent open source program, it is not affiliated with
Acronis.

%prep
%setup
sed -i 's|@VERSION@|%version|; s|@HELPER@|%_libexecdir/%name/helper|' gui/acronis.py data/*.policy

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

%check
export PYTHONDONTWRITEBYTECODE=1 ACRONIS_HELPER=$PWD/bin/helper LC_ALL=en_US.UTF-8
python3 tests/test_gui.py untib/testdata/fixtures

%files
%doc README.md LICENSE LICENSE.untib NOTICE.untib
%_bindir/%name
%_bindir/%name-cli
%_bindir/untib
%_libexecdir/%name
%_desktopdir/%name.desktop
%_datadir/mime/packages/%name.xml
%_datadir/polkit-1/actions/org.altlinux.acronis.policy
%_iconsdir/hicolor/scalable/apps/%name.svg

