"""Проверка окна без экрана на тестовых архивах untib: test_gui.py КАТАЛОГ_АРХИВОВ"""
import hashlib
import importlib.util
import json
import os
import sys
import tempfile
import time

os.environ["QT_QPA_PLATFORM"] = "offscreen"
os.environ["XDG_CONFIG_HOME"] = TMP = tempfile.mkdtemp()
sys.excepthook = lambda *a: (sys.__excepthook__(*a), os._exit(1))
HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("acronis_extract", os.path.join(HERE, "../gui/acronis_extract.py"))
ae = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ae)
FIX = os.path.abspath(sys.argv[1])
PASSWORD = "tibpass"        # пароль тестовых архивов, записан в их именах

app = ae.QApplication([])
said, asked, shown = [], [], []
ae.Window.message = lambda self, icon, text, details=(): said.append((icon, text, list(details)))
ae.Window.show_file = staticmethod(shown.append)
ae.QInputDialog.getText = lambda *a: (asked.append(a[2]) or PASSWORD, True)
win = ae.Window()
win.show()


def wait():
    end = time.time() + 120
    app.processEvents()
    while win.busy and time.time() < end:
        app.processEvents()
        time.sleep(0.002)
    assert not win.busy, win.busy
    app.processEvents()


def digest(path):
    with open(path, "rb") as f:
        return hashlib.sha256(f.read()).hexdigest()


def archive_files():
    return {os.path.join(r, n): digest(os.path.join(r, n)) for r, _, names in os.walk(FIX) for n in names}


def extract(run):
    """Извлечь в новую папку; возвращает её и текст итога."""
    dest = tempfile.mkdtemp(dir=TMP)
    win.ask_folder = lambda: dest
    said.clear()
    run()
    wait()
    assert len(said) == 1, said
    return dest, said[0]


def contents(dest):
    """Относительный путь -> sha256."""
    return {os.path.relpath(os.path.join(r, n), dest): digest(os.path.join(r, n))
            for r, _, names in os.walk(dest) for n in names if not os.path.islink(os.path.join(r, n))}


def children(item):
    item.setExpanded(True)
    wait()
    return [item.child(i) for i in range(item.childCount())]


def open_ok(name):
    said.clear()
    win.open_archive(os.path.join(FIX, name))
    wait()
    assert win.info and not said, (name, said)


before = archive_files()

# 1. Каждый архив открывается, каждая копия цепочки показывает корень и извлекается.
# Копию телефона (scheme "mobile") untib не читает: проверяется понятный отказ.
MOBILE = "tibx-arch-v2-zlib.tibx"
said.clear()
win.open_archive(os.path.join(FIX, MOBILE))
wait()
assert len(said) == 1 and "телефона" in said[0][1] and not win.tree.topLevelItemCount(), said
stat = {}
for name in sorted(os.listdir(FIX)):
    if not name.endswith((".tib", ".tibx")) or "killed-resumed" in name or "interrupted" in name \
            or name == MOBILE:
        continue
    asked.clear()
    open_ok(name)
    count = 0
    for n in range(win.snaps.count()):
        win.snaps.setCurrentIndex(n)
        win.load_snapshot()
        wait()
        assert win.tree.topLevelItemCount(), (name, n)
        for i in range(win.tree.topLevelItemCount()):
            children(win.tree.topLevelItem(i))
        if win.a_all.isEnabled():
            dest, (icon, text, details) = extract(win.extract_all)
            assert icon == ae.QMessageBox.Icon.Information, (name, n, text, details[:5])
            count += len(contents(dest))
    stat[name] = (win.snaps.count(), len(win.disks), count)
    print(f"{name}: копий {stat[name][0]}, разделов {stat[name][1]}, извлечено файлов {count}"
          + (", с паролем" if asked else ""))
print("архивов проверено:", len(stat))
assert len(stat) > 80 and any(n for _, _, n in stat.values())

# 2. Содержимое файлов .tibx совпадает с записанными при создании архива суммами.
for system in ("windows", "linux", "macos"):
    open_ok(f"tibx-{system}-files.tibx")
    for n in range(win.snaps.count()):
        with open(os.path.join(FIX, f"tibx-{system}-files-slice{n + 1}.manifest.json")) as f:
            entries = json.load(f)["entries"]
        # обратная черта разделяет папки только в Windows, в Linux это часть имени
        want = sorted((e["path"].replace("\\", "/" if system == "windows" else "\\").split("/")[-1], e["sha256"])
                      for e in entries if e.get("type") == "file" and "sha256" in e)
        win.snaps.setCurrentIndex(n)
        win.load_snapshot()
        wait()
        dest, _ = extract(win.extract_all)
        got = sorted((os.path.basename(p), h) for p, h in contents(dest).items())
        missing = [w for w in want if w not in got]
        assert want and not missing, (system, n, missing[:5], got[:5])
        print(f"tibx-{system}, копия {n + 1}: суммы {len(want)} файлов совпали")

# 3. Образ диска: одна папка, поиск, просмотр, образ раздела, проверка.
open_ok("windows-whole-disk.tib")
part = next(win.tree.topLevelItem(i) for i in range(win.tree.topLevelItemCount())
            if any(d["files"] and d["part"] == win.tree.topLevelItem(i).data(0, ae.ROLE)["part"] for d in win.disks))
number = part.data(0, ae.ROLE)["part"]      # строка дерева исчезнет вместе с архивом
rows = children(part)
folder = next(r for r in rows if r.data(0, ae.ROLE)["k"] == "dir" and children(r))
win.tree.clearSelection()
folder.setSelected(True)
folder.child(0).setSelected(True)          # вложенный отдельно не извлекается
assert win.selection() == [{"part": part.data(0, ae.ROLE)["part"], "paths": [folder.data(0, ae.ROLE)["p"]]}]
dest, _ = extract(win.extract_selected)
got = contents(dest)
assert got and all(p.split("/")[1] == folder.data(0, ae.ROLE)["p"] for p in got), got

file = next(r for r in rows + children(folder) if r.data(0, ae.ROLE)["k"] == "file")
win.view_file(file)
wait()
assert len(shown) == 1 and os.path.basename(shown[0]) == file.data(0, ae.ROLE)["n"]
temp = win.temp

name = file.data(0, ae.ROLE)["n"]
win.find.setText(name[1:])
win.search()
wait()
hits = [win.found.topLevelItem(i).data(0, ae.ROLE)["n"] for i in range(win.found.topLevelItemCount())]
assert name in hits and all(name[1:].lower() in h.lower() for h in hits), hits
win.found.topLevelItem(0).setSelected(True)
assert contents(extract(win.extract_selected)[0])
win.find.clear()
assert win.found.isHidden()

img = os.path.join(TMP, "p.img")
ae.QFileDialog.getSaveFileName = lambda *a, **k: (img, "")
said.clear()
win.save_image(part.data(0, ae.ROLE)["part"])
wait()
assert said[0][0] == ae.QMessageBox.Icon.Information and os.path.getsize(img) == part.data(0, ae.ROLE)["s"], said
img = os.path.join(TMP, "disk.img")
ae.QInputDialog.getItem = lambda *a: (a[3][0], True)
said.clear()
win.save_image()
wait()
assert said[0][0] == ae.QMessageBox.Icon.Information, said
said.clear()
win.verify()
wait()
assert said[0][1] == "Архив исправен.", said
print("образ диска: папка, поиск, просмотр, образ и проверка в порядке")

# 4. Образ нельзя записать поверх архива, чужой файл и неверный пароль дают понятный ответ.
victim = os.path.join(TMP, "copy.tib")
with open(os.path.join(FIX, "windows-whole-disk.tib"), "rb") as f, open(victim, "wb") as t:
    t.write(f.read())
sum_before = digest(victim)
win.open_archive(victim)
wait()
img = victim
said.clear()
win.save_image(number)
wait()
assert "уже есть" in said[0][1] and digest(victim) == sum_before, said

junk = os.path.join(TMP, "junk.tib")
with open(junk, "wb") as t:
    t.write(b"not an archive" * 100)
said.clear()
win.open_archive(junk)
wait()
assert "не архив Acronis" in said[0][1] and not win.info, said

# Цепочка без первой копии. Папка отдельная: в TMP лежит copy.tib, а это и есть
# первая копия, untib находит её по содержимому, а не по имени.
lone = os.path.join(tempfile.mkdtemp(dir=TMP), "windows-whole-disk-incremental.tib")
with open(os.path.join(FIX, os.path.basename(lone)), "rb") as f, open(lone, "wb") as t:
    t.write(f.read())
said.clear()
win.open_archive(lone)
wait()
assert "одну папку" in said[0][1] and not win.info, said

tries = ["wrong", "", "wrong", PASSWORD]
asked.clear()
ae.QInputDialog.getText = lambda *a: (asked.append(a[2]) or tries[len(asked) - 1], tries[len(asked) - 1] != "")
for name in ("files-aes256-password-tibpass.tib", "tibx-windows-files-aes256-password-tibpass.tibx"):
    win.open_archive(os.path.join(FIX, name))
    wait()
assert len(asked) == 4 and "не подошёл" in asked[1] and win.info, asked

win.close()
assert not os.path.exists(temp), "временные файлы остались"
assert archive_files() == before, "архивы изменились"
print("архивы не изменились")
