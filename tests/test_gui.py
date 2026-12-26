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
spec = importlib.util.spec_from_file_location("acronis", os.path.join(HERE, "../gui/acronis.py"))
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
            or name == MOBILE or os.environ.get("ACRONIS_QUICK"):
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
            assert icon == ae.QMessageBox.Information, (name, n, text, details[:5])
            count += len(contents(dest))
    stat[name] = (win.snaps.count(), len(win.disks), count)
    print("{}: копий {}, разделов {}, извлечено файлов {}".format(name, stat[name][0], stat[name][1], count)
          + (", с паролем" if asked else ""))
print("архивов проверено:", len(stat))
assert os.environ.get("ACRONIS_QUICK") or len(stat) > 80 and any(n for _, _, n in stat.values())

# 2. Содержимое файлов .tibx совпадает с записанными при создании архива суммами.
for system in ("windows", "linux", "macos"):
    open_ok("tibx-{}-files.tibx".format(system))
    for n in range(win.snaps.count()):
        with open(os.path.join(FIX, "tibx-{}-files-slice{}.manifest.json".format(system, n + 1))) as f:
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
        print("tibx-{}, копия {}: суммы {} файлов совпали".format(system, n + 1, len(want)))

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
assert said[0][0] == ae.QMessageBox.Information and os.path.getsize(img) == part.data(0, ae.ROLE)["s"], said
img = os.path.join(TMP, "disk.img")
ae.QInputDialog.getItem = lambda *a: (a[3][0], True)
said.clear()
win.save_image()
wait()
assert said[0][0] == ae.QMessageBox.Information, said
said.clear()
win.verify()
wait()
assert said[0][1] == "Архив исправен.", said
print("образ диска: папка, поиск, просмотр, образ и проверка в порядке")

# 4. Диск снимается в .tib и записывается на другой диск, всё через окна. Вместо
# дисков файлы: снятый выше образ и диск побольше с мусором.
second = os.path.join(TMP, "second.img")
with open(second, "wb") as f:
    f.write(b"\xa5" * (os.path.getsize(img) + (8 << 20)))
source = digest(img)
os.environ["ACRONIS_TEST_DISKS"] = img + os.pathsep + second
ae.as_root = lambda: []
taken = os.path.join(TMP, "taken.tib")
SHOTS = os.environ.get("ACRONIS_SHOTS")


def dialog(kind):
    """Дождаться окна kind на экране."""
    end = time.time() + 30
    while time.time() < end:
        app.processEvents()
        time.sleep(0.005)
        for w in app.topLevelWidgets():
            if isinstance(w, kind) and w.isVisible():
                return w
    raise AssertionError("нет окна {}".format(kind))


def shot(w, name):
    if SHOTS:
        w.grab().save(os.path.join(SHOTS, name + ".png"))


def pick(w, path):
    w.disk.setCurrentIndex(next(i for i, d in enumerate(w.disks) if d["path"] == path))
    w.changed()


def until(ready):
    end = time.time() + 60
    while not ready() and time.time() < end:
        app.processEvents()
        time.sleep(0.005)
    assert ready()


said.clear()
win.take_image()
w = dialog(ae.TakeDialog)
pick(w, img)
until(lambda: w.scanned)
assert not w.go.isEnabled()
w.path.setText(taken)
assert w.go.isEnabled() and len(w.rows()) == len(win.disks), (w.go.isEnabled(), [r.text(1) for r in w.rows()], win.disks)
shot(w, "take")
w.accept()
until(lambda: said)
wait()
assert "Архив проверен, он исправен" in said[0][1] and os.path.getsize(taken) < os.path.getsize(img) // 2, said

win.open_archive(taken)
wait()
assert win.info and len(win.disks) == len(w.rows())
first, _ = extract(win.extract_all)
boxes = []


def answer(box):
    boxes.append(box.text())
    shot(box, "confirm")
    return answer.value


ae.run, real_run = answer, ae.run
for answer.value in (ae.QMessageBox.No, ae.QMessageBox.Yes):
    said.clear()
    before_write = digest(second)
    win.write_disk()
    w = dialog(ae.WriteDialog)
    pick(w, second)
    shot(w, "write")
    w.accept()
    if answer.value == ae.QMessageBox.No:
        until(lambda: "ничего не записано" in win.status.text())
        assert digest(second) == before_write, "диск изменён без подтверждения"
until(lambda: said)
wait()
assert "Архив записан" in said[0][1], said
assert "Проверочный диск" in boxes[0] and ae.human(os.path.getsize(second)) in boxes[0] and second in boxes[0], boxes

# то же прямо с диска на диск
third = os.path.join(TMP, "third.img")
with open(third, "wb") as f:
    f.write(b"\x5a" * (os.path.getsize(img) + (4 << 20)))
os.environ["ACRONIS_TEST_DISKS"] += os.pathsep + third
said.clear()
win.clone_disk()
w = dialog(ae.CloneDialog)
pick(w, img)
until(lambda: w.scanned)
assert not w.go.isEnabled()
w.target.setCurrentIndex(w.target.findData(img))
w.refresh()
assert not w.go.isEnabled(), "диск копируется на себя"
w.target.setCurrentIndex(w.target.findData(third))
w.refresh()
assert w.go.isEnabled()
shot(w, "clone")
w.accept()
until(lambda: said)
wait()
assert "Диск скопирован" in said[0][1] and third in boxes[-1], (said, boxes)
ae.run = real_run
assert digest(img) == source, "исходный диск изменился"

for number, disk in enumerate((second, third)):
    again = os.path.join(TMP, "again{}.tib".format(number))
    said.clear()
    win.take_image()
    w = dialog(ae.TakeDialog)
    pick(w, disk)
    until(lambda: w.scanned)
    w.path.setText(again)
    w.accept()
    until(lambda: said)
    wait()
    win.open_archive(again)
    wait()
    assert contents(extract(win.extract_all)[0]) == contents(first) and contents(first), "файлы на диске другие: " + disk
shot(win, "archive")

# Машина VirtualBox из открытого архива. Подготовка Windows требует прав root,
# здесь проверяются файлы и описание машины.
import xml.etree.ElementTree as ET  # noqa: E402
import binascii  # noqa: E402
import uuid  # noqa: E402


def machine(box, vhd):
    """Диск в описании машины тот же, что записан в самом VHD."""
    ns = "{http://www.virtualbox.org/}"
    root = ET.parse(box).getroot()
    disk = root.find(".//" + ns + "HardDisk")
    with open(vhd, "rb") as f:
        head = f.read(512)
        f.seek(-512, 2)
        assert head == f.read() and head[:8] == b"conectix", binascii.hexlify(head[:80])
    assert disk.get("location") == os.path.basename(vhd) and uuid.UUID(disk.get("uuid")).bytes_le == head[68:84]
    assert root.find(".//" + ns + "AttachedDevice/" + ns + "Image").get("uuid") == disk.get("uuid")


said.clear()
win.virtual_disk()
w = dialog(ae.VirtualDialog)
assert w.archived and not w.go.isEnabled() and w.rows()
w.path.setText(os.path.join(TMP, "vm.vhd"))
shot(w, "virtual")
w.accept()
until(lambda: said)
wait()
assert "Машина VirtualBox готова" in said[0][1], said
machine(os.path.join(TMP, "vm.vbox"), os.path.join(TMP, "vm.vhd"))

# Обратно: растущий VHD записывается на диск той же кнопкой, что и архив.
with open(third, "wb") as f:
    f.write(b"\x5a" * (os.path.getsize(img) + (4 << 20)))
get, ae.QFileDialog.getOpenFileName = ae.QFileDialog.getOpenFileName, lambda *a, **k: (os.path.join(TMP, "vm.vhd"), "")
said.clear()
boxes.clear()
answer.value = ae.QMessageBox.Yes
ae.run = answer
win.choose(win.write_disk, ae.IMAGES)
ae.QFileDialog.getOpenFileName = get
w = dialog(ae.CloneDialog)
until(lambda: w.scanned)
assert w.current()["size"] == os.path.getsize(third) and ae.human(os.path.getsize(third)) in w.disk.currentText(), w.disk.currentText()
w.target.setCurrentIndex(w.target.findData(third))
w.refresh()
assert w.go.isEnabled()
shot(w, "vhd")
w.accept()
until(lambda: said)
wait()
ae.run = real_run
assert "Диск скопирован" in said[0][1] and third in boxes[0] and "vm.vhd" in boxes[0], (said, boxes)
said.clear()
win.take_image()
w = dialog(ae.TakeDialog)
pick(w, third)
until(lambda: w.scanned)
w.path.setText(os.path.join(TMP, "fromvhd.tib"))
w.accept()
until(lambda: said)
wait()
win.open_archive(os.path.join(TMP, "fromvhd.tib"))
wait()
assert contents(extract(win.extract_all)[0]) == contents(first), "файлы из VHD другие"

# Спасение: сбойное место, остановка раньше времени, продолжение по карте.
bad = os.path.join(TMP, "bad.map")
size = os.path.getsize(img)
with open(bad, "w") as f:
    f.write("0x0 ?\n0x0 0x500000 +\n0x500000 0x2000 -\n0x502000 {:#x} +\n".format(size - 0x502000))
os.environ["ACRONIS_TEST_BAD"] = bad
saved = os.path.join(TMP, "saved.vhd")
ask, ae.QMessageBox.question = ae.QMessageBox.question, lambda *a, **k: ae.QMessageBox.Yes


def rescue():
    win.rescue_disk()
    w = dialog(ae.RescueDialog)
    pick(w, img)
    w.path.setText(saved)
    assert w.go.isEnabled()
    shot(w, "rescue")
    w.accept()
    until(lambda: any(isinstance(v, ae.RescueView) and v.isVisible() and not v.running for v in app.topLevelWidgets()))
    view = next(v for v in app.topLevelWidgets() if isinstance(v, ae.RescueView) and v.isVisible())
    app.processEvents()
    shot(view, "map")
    text, cells = view.count.text(), view.map.cells
    view.accept()
    wait()
    return text, cells


text, cells = rescue()
assert "не читается" in text.lower() and "-" in cells and "+" in cells and "?" not in cells, (text, cells)
with open(img, "rb") as f, open(saved, "rb") as g:
    a, b = f.read(), g.read()
assert len(b) == size + 512 and b[:0x500000] == a[:0x500000] and b[0x502000:size] == a[0x502000:] and not any(b[0x500000:0x502000])
with open(bad, "w") as f:
    f.write("0x0 ?\n0x0 {:#x} +\n".format(size))
text, cells = rescue()
assert "(100" in text and set(cells) == {"+"}, (text, cells)
with open(saved, "rb") as g:
    assert g.read()[:size] == a, "образ отличается от диска"
ae.QMessageBox.question = ask

# Образ, полученный спасением, годится источником: из файла в машину VirtualBox.
said.clear()
win.virtual_disk()
w = dialog(ae.VirtualDialog)
get, ae.QFileDialog.getOpenFileName = ae.QFileDialog.getOpenFileName, lambda *a, **k: (saved, "")
w.disk.setCurrentIndex(w.disk.count() - 1)
w.picked()
ae.QFileDialog.getOpenFileName = get
until(lambda: w.scanned and w.current()["path"] == saved and w.rows())
w.path.setText(os.path.join(TMP, "vm2.vhd"))
w.accept()
until(lambda: said)
wait()
assert "Машина VirtualBox готова" in said[0][1], said
machine(os.path.join(TMP, "vm2.vbox"), os.path.join(TMP, "vm2.vhd"))
print("машины VirtualBox созданы, диск со сбойным местом спасён и дочитан")
win.close_archive()
win.tree.hide()
win.hint.show()
win.finish()
shot(win, "start")
print("диск снят, записан на другой и скопирован напрямую, файлы совпали")

# 5. Образ нельзя записать поверх архива, чужой файл и неверный пароль дают понятный ответ.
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
