#!/usr/bin/python3
"""acronis: окно для просмотра архивов Acronis (.tib, .tibx) и извлечения файлов.

Форматы разбирает библиотека untib (Go) внутри программы-помощника; окно
общается с ней строками JSON через stdin и stdout (описание в helper/main.go).
Архив открывается только на чтение.
"""
import json
import os
import shutil
import sys
import tempfile

from PyQt6.QtCore import QLocale, QObject, QProcess, QSettings, Qt, QTimer, QUrl, pyqtSignal
from PyQt6.QtGui import QAction, QDesktopServices, QIcon, QKeySequence
from PyQt6.QtWidgets import (
    QAbstractItemView, QApplication, QComboBox, QDialog, QDialogButtonBox, QFileDialog, QHeaderView,
    QInputDialog, QLabel, QLineEdit, QMainWindow, QMenu, QMessageBox, QPlainTextEdit, QProgressBar,
    QPushButton, QStyle, QToolBar, QTreeWidget, QTreeWidgetItem, QVBoxLayout, QWidget)

VERSION = "@VERSION@"
HELPER = os.environ.get("ACRONIS_HELPER", "@HELPER@")
SEARCH_LIMIT = 5000
# Двойной щелчок по таким файлам их бы запустил, а не показал.
NO_OPEN = (".desktop", ".sh", ".exe", ".msi", ".bat", ".cmd", ".jar", ".appimage", ".run", ".py", ".pl")

NAME, SIZE, TIME, KIND = range(4)
ROLE = Qt.ItemDataRole.UserRole          # данные строки (dict) в столбце 0

KINDS = {"dir": "Папка", "file": "Файл", "symlink": "Ссылка"}
SKIPS = {"exists": "уже есть, оставлен прежний", "symbolic link": "символьная ссылка",
         "exists-differs": "уже есть и отличается от архива, оставлен прежний"}
ERRORS = (  # начало или часть ответа untib -> понятное объяснение
    ("not a .tib or .tibx volume", "Это не архив Acronis .tib или .tibx, либо его формат программе неизвестен."),
    ('scheme "mobile"', "Это копия телефона. Программа читает только копии файлов и образы дисков."),
    ("is missing", "Не хватает части архива или предыдущей копии цепочки. Положите все файлы архива в одну папку."),
    ("are missing", "Не хватает частей архива или предыдущих копий цепочки. Положите все файлы архива в одну папку."),
    ("password", "Пароль не подошёл или его формат не поддерживается."),
    ("no space left", "На диске кончилось место."),
    ("permission denied", "Нет прав на чтение архива или запись в папку."),
    ("refusing to overwrite", "Такой файл уже есть, программа его не заменяет. Выберите другое имя."),
)


def human(size):
    return "" if size is None or size < 0 else QLocale().formattedDataSize(size, 1, QLocale.DataSizeFormat.DataSizeTraditionalFormat)


def explain(text):
    low = text.lower()
    for key, ru in ERRORS:
        if key in low:
            return f"{ru}\n\nОтвет программы: {text}"
    return text


class Helper(QObject):
    """Процесс-помощник: очередь запросов и раздача ответов."""
    crashed = pyqtSignal(str)

    def __init__(self, parent):
        super().__init__(parent)
        self.last = 0
        self.calls = {}
        self.buffer = b""
        self.proc = QProcess(self)
        self.proc.readyReadStandardOutput.connect(self.read)
        self.proc.finished.connect(self.finished)
        self.proc.errorOccurred.connect(self.failed)
        self.proc.start(HELPER, [])

    def request(self, op, on_event=None, on_done=None, on_error=None, **args):
        self.last += 1
        self.calls[self.last] = (on_event, on_done, on_error)
        self.proc.write(json.dumps({"id": self.last, "op": op, **args}).encode() + b"\n")
        return self.last

    def cancel(self):
        """Прервать текущий запрос и все, что стоят за ним."""
        self.proc.write(json.dumps({"id": self.last, "op": "cancel"}).encode() + b"\n")

    def read(self):
        self.buffer += bytes(self.proc.readAllStandardOutput())
        *lines, self.buffer = self.buffer.split(b"\n")
        for line in lines:
            m = json.loads(line)
            ev = m["ev"]
            on_event, on_done, on_error = self.calls.get(m["id"], (None, None, None))
            if ev in ("done", "error"):
                self.calls.pop(m["id"], None)
                call = on_done if ev == "done" else on_error
            else:
                call = on_event
            if call:
                call(m)

    def failed(self, error):
        if error == QProcess.ProcessError.FailedToStart:
            self.crashed.emit(f"Не запускается {HELPER}")

    def finished(self, code):
        if self.calls:
            text = bytes(self.proc.readAllStandardError()).decode(errors="replace")
            self.crashed.emit(f"Чтение архива прервалось (код {code}).\n{text[-2000:]}")

    def close(self):
        self.calls = {}
        self.blockSignals(True)
        self.proc.closeWriteChannel()
        if not self.proc.waitForFinished(2000):
            self.proc.kill()
            self.proc.waitForFinished(2000)
        self.deleteLater()


class Row(QTreeWidgetItem):
    """Строка: папки всегда выше файлов, размер и дата сортируются как числа."""

    def __lt__(self, other):
        view = self.treeWidget()
        col = view.sortColumn()
        a, b = self.data(0, ROLE) or {}, other.data(0, ROLE) or {}
        order = a.get("order", 0), b.get("order", 0)
        if order[0] != order[1]:
            up = view.header().sortIndicatorOrder() == Qt.SortOrder.AscendingOrder
            return (order[0] < order[1]) == up
        if col == NAME:
            return self.text(NAME).lower() < other.text(NAME).lower()
        if col == SIZE:
            return a.get("s", -1) < b.get("s", -1)
        return self.text(col) < other.text(col)


class Window(QMainWindow):
    def __init__(self):
        super().__init__()
        self.settings = QSettings("acronis", "acronis")
        self.helper = None
        self.path = ""
        self.info = {}
        self.disks = []           # разделы открытого снимка, пусто у файловой копии
        self.busy = ""            # что делается сейчас, для строки состояния
        self.problems = []
        self.temp = None
        self.setAcceptDrops(True)
        self.setWindowTitle("Архивы Acronis")
        self.setWindowIcon(QIcon.fromTheme("acronis"))
        self.build()
        self.resize(1000, 650)
        if geometry := self.settings.value("geometry"):
            self.restoreGeometry(geometry)
        self.update_actions()

    # --- окно ---------------------------------------------------------------
    def build(self):
        style = self.style()

        def action(text, icon, slot, key=None, tip=None):
            a = QAction(QIcon.fromTheme(icon[0], style.standardIcon(icon[1])), text, self)
            a.triggered.connect(lambda: slot())
            if key:
                a.setShortcut(QKeySequence(key))
            a.setToolTip((tip or text.replace("&", "").rstrip("…")) + (f" ({key})" if key else ""))
            return a

        P = QStyle.StandardPixmap
        self.a_open = action("&Открыть архив…", ("document-open", P.SP_DialogOpenButton), self.choose, "Ctrl+O")
        self.a_extract = action("&Извлечь выбранное…", ("archive-extract", P.SP_DialogSaveButton), self.extract_selected,
                                "Ctrl+E", "Извлечь выбранные файлы и папки")
        self.a_all = action("Извлечь &всё…", ("archive-extract", P.SP_DialogSaveButton), self.extract_all)
        self.a_image = action("Сохранить &образ…", ("drive-harddisk", P.SP_DriveHDIcon), self.save_image,
                              None, "Сохранить диск или раздел целиком в файл .img")
        self.a_verify = action("&Проверить", ("dialog-ok-apply", P.SP_DialogApplyButton), self.verify,
                               None, "Проверить контрольные суммы архива")
        self.a_info = action("&Сведения", ("dialog-information", P.SP_MessageBoxInformation), self.show_info)
        self.a_quit = action("В&ыход", ("application-exit", P.SP_DialogCloseButton), self.close, "Ctrl+Q")
        menu = self.menuBar().addMenu("&Архив")
        for a in (self.a_open, self.a_info, None, self.a_extract, self.a_all, self.a_image, self.a_verify, None, self.a_quit):
            menu.addAction(a) if a else menu.addSeparator()
        about = self.menuBar().addMenu("&Справка").addAction("&О программе")
        about.triggered.connect(self.about)

        bar = QToolBar("Действия")
        bar.setObjectName("main")
        bar.setMovable(False)
        bar.setToolButtonStyle(Qt.ToolButtonStyle.ToolButtonTextBesideIcon)
        for a in (self.a_open, self.a_extract, self.a_all, self.a_verify):
            bar.addAction(a)
        self.addToolBar(bar)

        bar = QToolBar("Снимок и поиск")
        bar.setObjectName("find")
        bar.setMovable(False)
        self.addToolBarBreak()
        self.addToolBar(bar)
        bar.addWidget(QLabel(" Копия от: "))
        self.snaps = QComboBox()
        self.snaps.setMinimumContentsLength(28)
        self.snaps.setToolTip("Резервная копия в цепочке: полная и сделанные после неё")
        self.snaps.activated.connect(lambda: self.load_snapshot())
        bar.addWidget(self.snaps)
        bar.addWidget(QLabel("  Найти: "))
        self.find = QLineEdit()
        self.find.setPlaceholderText("часть имени или маска, например *.docx")
        self.find.setClearButtonEnabled(True)
        self.find.returnPressed.connect(self.search)
        self.find.textChanged.connect(lambda t: t or self.end_search())
        bar.addWidget(self.find)
        focus = QAction(self)
        focus.setShortcut(QKeySequence("Ctrl+F"))
        focus.triggered.connect(self.find.setFocus)
        self.addAction(focus)

        self.tree = self.make_tree()
        self.tree.itemExpanded.connect(self.expand)
        self.found = self.make_tree()
        self.found.setRootIsDecorated(False)
        self.found.hide()
        self.hint = QLabel("Откройте архив .tib или .tibx либо перетащите его сюда.\n"
                           "У архива из нескольких частей откройте любую, остальные должны лежать рядом.")
        self.hint.setAlignment(Qt.AlignmentFlag.AlignCenter)
        self.tree.hide()
        box = QWidget()
        lay = QVBoxLayout(box)
        lay.setContentsMargins(0, 0, 0, 0)
        for w in (self.hint, self.tree, self.found):
            lay.addWidget(w)
        self.setCentralWidget(box)

        self.status = QLabel()
        self.status.setTextFormat(Qt.TextFormat.PlainText)
        self.progress = QProgressBar()
        self.progress.setMaximumWidth(220)
        self.stop = QPushButton("Прервать")
        self.stop.clicked.connect(lambda: self.helper and self.helper.cancel())
        self.statusBar().addWidget(self.status, 1)
        self.statusBar().addPermanentWidget(self.progress)
        self.statusBar().addPermanentWidget(self.stop)

    def make_tree(self):
        t = QTreeWidget()
        t.setHeaderLabels(["Имя", "Размер", "Изменён", "Тип"])
        t.setSelectionMode(QAbstractItemView.SelectionMode.ExtendedSelection)
        t.setUniformRowHeights(True)
        t.setSortingEnabled(True)
        t.sortByColumn(NAME, Qt.SortOrder.AscendingOrder)
        t.header().setSectionResizeMode(NAME, QHeaderView.ResizeMode.Stretch)
        t.header().setStretchLastSection(False)
        for col, width in ((SIZE, 110), (TIME, 160), (KIND, 130)):
            t.setColumnWidth(col, width)
        t.setContextMenuPolicy(Qt.ContextMenuPolicy.CustomContextMenu)
        t.customContextMenuRequested.connect(lambda pos: self.context_menu(t, pos))
        t.itemSelectionChanged.connect(self.update_actions)
        t.itemActivated.connect(lambda item: self.view_file(item))
        return t

    def view(self):
        """Дерево или результаты поиска: то, что сейчас на экране."""
        return self.tree if self.found.isHidden() else self.found

    def context_menu(self, tree, pos):
        item = tree.itemAt(pos)
        if not item or not self.a_extract.isEnabled():
            return
        menu = QMenu(self)
        d = item.data(0, ROLE)
        if d.get("k") == "file":
            menu.addAction("Посмотреть", lambda: self.view_file(item))
        menu.addAction(self.a_extract)
        if d.get("k") == "part":
            menu.addAction("Сохранить образ раздела…", lambda: self.save_image(d["part"]))
        menu.exec(tree.viewport().mapToGlobal(pos))

    def update_actions(self):
        opened, idle = bool(self.info), not self.busy
        self.a_open.setEnabled(idle)
        self.a_info.setEnabled(opened)
        self.a_verify.setEnabled(opened and idle)
        self.a_all.setEnabled(opened and idle and not (self.disks and not any(d["files"] for d in self.disks)))
        self.a_image.setEnabled(opened and idle and bool(self.disks or self.current().get("disks")))
        self.a_extract.setEnabled(opened and idle and bool(self.selection()))
        self.snaps.setEnabled(opened and idle)
        self.find.setEnabled(opened and idle)
        self.stop.setVisible(bool(self.busy))
        self.progress.setVisible(bool(self.busy))

    def start(self, text):
        self.busy = text
        self.problems = []
        self.status.setText(text + "…")
        self.progress.setRange(0, 0)
        self.update_actions()

    def finish(self, text=""):
        self.busy = ""
        self.status.setText(text)
        self.update_actions()

    def on_event(self, m):
        """Ход работы и замечания, общие для всех запросов."""
        ev = m["ev"]
        if ev == "progress":
            if m.get("total"):
                self.progress.setRange(0, 1000)
                self.progress.setValue(m["done"] * 1000 // m["total"])
            elif "bytes" in m:
                self.status.setText(f"{self.busy}: файлов {m['count']}, {human(m['bytes'])}")
            else:
                self.status.setText(f"{self.busy}: записей {m['count']}")
        elif ev == "fail":
            self.problems.append(f"ОШИБКА {m['p']}: {m['msg']}")
        elif ev == "skip":
            self.problems.append(f"пропущен {m['p']}: {SKIPS.get(m['msg'], m['msg'])}")
        elif ev == "warn":
            self.problems.append(f"замечание: {m['msg']}")

    def on_error(self, m):
        if m.get("cancelled"):
            self.finish("Прервано")
            return
        self.finish()
        self.message(QMessageBox.Icon.Warning, explain(m["msg"]), self.problems)

    def message(self, icon, text, details=()):
        box = QMessageBox(icon, "Архивы Acronis", text, QMessageBox.StandardButton.Ok, self)
        box.setTextFormat(Qt.TextFormat.PlainText)   # имена из архива не должны стать разметкой
        if details:
            more = len(details) - 5000
            box.setDetailedText("\n".join(details[:5000]) + (f"\n… и ещё {more}" if more > 0 else ""))
        box.exec()

    # --- открытие -----------------------------------------------------------
    def dragEnterEvent(self, e):
        if e.mimeData().hasUrls() and not self.busy:
            e.acceptProposedAction()

    def dropEvent(self, e):
        path = e.mimeData().urls()[0].toLocalFile()
        if path:
            QTimer.singleShot(0, lambda: self.open_archive(path))

    def choose(self):
        path, _ = QFileDialog.getOpenFileName(self, "Открыть архив Acronis", self.settings.value("open_dir", ""),
                                              "Архивы Acronis (*.tib *.tibx *.TIB *.TIBX);;Все файлы (*)")
        if path:
            self.open_archive(path)

    def open_archive(self, path, password=""):
        self.close_archive()
        self.path = os.path.abspath(path)
        self.settings.setValue("open_dir", os.path.dirname(self.path))
        self.helper = Helper(self)
        self.helper.crashed.connect(self.on_crash)
        self.start("Открывается архив")
        self.helper.request("open", self.on_event, self.opened, self.open_failed, path=self.path, password=password)

    def close_archive(self):
        if self.helper:
            self.helper.close()
        self.helper, self.info, self.disks = None, {}, []
        self.tree.clear()
        self.snaps.clear()
        self.find.clear()
        self.end_search()

    def on_crash(self, text):
        self.close_archive()
        self.finish()
        self.tree.hide()
        self.hint.show()
        self.message(QMessageBox.Icon.Critical, text)

    def open_failed(self, m):
        text = m["msg"].lower()
        if "password" in text and not m.get("cancelled"):
            self.finish()
            self.ask_password("Пароль не подошёл. Попробуйте ещё раз.")
            return
        self.tree.hide()
        self.hint.show()
        self.on_error(m)

    def ask_password(self, text):
        password, ok = QInputDialog.getText(self, "Архив зашифрован", text, QLineEdit.EchoMode.Password)
        if ok and password:
            self.open_archive(self.path, password)
        else:
            self.tree.hide()
            self.hint.show()

    def opened(self, m):
        if method := m.get("need_password"):
            self.finish()
            self.ask_password(f"Пароль архива ({method}):")
            return
        self.info = m
        self.setWindowTitle(f"{os.path.basename(self.path)}: архивы Acronis")
        kinds = {"full": "полная", "base": "полная", "incremental": "добавочная"}
        for s in m["snapshots"]:
            text = f"№ {s['num']}"
            if s["time"]:
                text += f", {s['time']}"
            if s["type"]:
                text += f", {kinds.get(s['type'], s['type'])}"
            self.snaps.addItem(text, s)
        self.snaps.setCurrentIndex(self.snaps.count() - 1)
        self.hint.hide()
        self.tree.show()
        if not m["snapshots"]:
            self.finish("В архиве нет ни одной завершённой копии")
            return
        self.load_snapshot(self.problems)

    def current(self):
        return self.snaps.currentData() or {}

    def load_snapshot(self, problems=()):
        self.find.clear()
        self.end_search()
        self.tree.clear()
        self.disks = []
        self.start("Читается список файлов")
        self.problems = list(problems)
        root = []
        self.helper.request("list", lambda m: self.collect(m, root), lambda m: self.loaded(m, root), self.on_error,
                            snapshot=self.current()["num"])

    def collect(self, m, rows):
        if m["ev"] == "items":
            rows.extend(m["items"])
        else:
            self.on_event(m)

    def loaded(self, m, root):
        if "parts" in m:
            self.disks = m["parts"]
            for d in self.disks:
                text = f"Раздел {d['part']}"
                if d["drive"]:
                    text += f" ({d['drive']})"
                if d["label"]:
                    text += f" {d['label']}"
                row = Row([text, human(d["size"]), "", d["fs"] or "неизвестная"])
                row.setData(0, ROLE, {"k": "part", "part": d["part"], "p": "", "s": d["size"], "order": d["part"], "fs": d["fs"]})
                row.setIcon(0, self.style().standardIcon(QStyle.StandardPixmap.SP_DriveHDIcon))
                row.setTextAlignment(SIZE, Qt.AlignmentFlag.AlignRight | Qt.AlignmentFlag.AlignVCenter)
                if d["files"]:
                    row.setChildIndicatorPolicy(QTreeWidgetItem.ChildIndicatorPolicy.ShowIndicator)
                else:
                    row.setToolTip(0, "Файлы этой файловой системы программа не показывает. Сохраните образ раздела.")
                self.tree.addTopLevelItem(row)
            text = f"Образ диска, разделов: {len(self.disks)}"
            if any(not d["files"] for d in self.disks):
                text += ". Разделы без стрелки можно только сохранить образом"
        else:
            self.tree.addTopLevelItems([self.row(d, 0) for d in root])
            text = "Копия файлов и папок"
        if self.problems:
            text += f". Замечаний: {len(self.problems)}, см. «Сведения»"
            self.info["problems"] = self.problems
        self.finish(text)
        if self.tree.topLevelItemCount() == 1:
            self.tree.topLevelItem(0).setExpanded(True)

    def row(self, d, part, name=None):
        folder = d["k"] == "dir"
        row = Row([name or d["n"], human(d["s"]) if not folder else "", d["t"], KINDS.get(d["k"], d["k"])])
        row.setData(0, ROLE, {**d, "part": part, "order": 0 if folder else 1})
        row.setIcon(0, self.style().standardIcon(
            QStyle.StandardPixmap.SP_DirIcon if folder else QStyle.StandardPixmap.SP_FileIcon))
        row.setTextAlignment(SIZE, Qt.AlignmentFlag.AlignRight | Qt.AlignmentFlag.AlignVCenter)
        if folder and name is None:
            row.setChildIndicatorPolicy(QTreeWidgetItem.ChildIndicatorPolicy.ShowIndicator)
        return row

    def expand(self, item):
        """Содержимое папки читается, когда её раскрыли первый раз."""
        d = item.data(0, ROLE)
        if d.get("loaded") or not self.helper:
            return
        if self.busy:
            item.setExpanded(False)
            return
        item.setData(0, ROLE, {**d, "loaded": True})
        rows = []
        self.start("Читается папка")

        def done(m):
            item.addChildren([self.row(r, d["part"]) for r in rows])
            if not rows:
                item.setChildIndicatorPolicy(QTreeWidgetItem.ChildIndicatorPolicy.DontShowIndicator)
            self.finish(f"Записей в папке: {len(rows)}")
            if self.problems:
                self.message(QMessageBox.Icon.Warning, "Папка прочитана не полностью.", self.problems)

        def error(m):
            item.setData(0, ROLE, d)
            item.setExpanded(False)
            if "unsupported_fs" in m:
                self.finish()
                self.message(QMessageBox.Icon.Information, "Файлы этого раздела программа показать не может: читаются "
                             "NTFS, FAT и exFAT. Раздел можно сохранить образом и открыть другой программой.")
            else:
                self.on_error(m)

        self.helper.request("list", lambda m: self.collect(m, rows), done, error,
                            snapshot=self.current()["num"], part=d["part"], dir=d["p"])

    # --- поиск --------------------------------------------------------------
    def search(self):
        text = self.find.text().strip()
        if not text or self.busy or not self.info:
            return
        self.found.clear()
        self.tree.hide()
        self.found.show()
        self.start("Поиск")
        parts = [d["part"] for d in self.disks if d["files"]] if self.disks else [0]
        total = {"n": 0, "more": False}

        def event(m):
            if m["ev"] != "items":
                return self.on_event(m)
            part = m.get("part", 0)
            rows = [self.row(d, part, (f"Раздел {part}: " if part else "") + self.shown(d)) for d in m["items"]]
            self.found.addTopLevelItems(rows)
            self.status.setText(f"Поиск: найдено {self.found.topLevelItemCount()}")

        def step(m=None):
            if m:
                total["n"] += m["count"]
                total["more"] |= m.get("more", False)
            if parts and not total["more"]:
                self.helper.request("search", event, step, failed, snapshot=self.current()["num"], part=parts.pop(0),
                                    text=text, limit=SEARCH_LIMIT - total["n"])
                return
            note = f". Показаны первые {SEARCH_LIMIT}, уточните запрос" if total["more"] else ""
            if self.problems:
                note += f". Не прочитано: {len(self.problems)}, см. «Сведения»"
                self.info["problems"] = self.problems
            self.finish(f"Найдено: {total['n']}{note}")

        def failed(m):
            if "unsupported_fs" in m:       # раздел с неизвестной файловой системой
                step({"count": 0})
            else:
                self.on_error(m)

        step()

    @staticmethod
    def shown(d):
        return d["n"] if d["p"].startswith("//b64:") else d["p"]

    def end_search(self):
        if not self.found.isHidden():
            self.found.clear()
            self.found.hide()
            self.tree.show()
            self.status.clear()
            self.update_actions()

    # --- извлечение ---------------------------------------------------------
    def selection(self):
        """Выбранные строки без тех, что лежат внутри другой выбранной папки."""
        items = self.view().selectedItems()
        chosen = {id(i) for i in items}
        result = {}
        for item in items:
            up = item.parent()
            while up and id(up) not in chosen:
                up = up.parent()
            d = item.data(0, ROLE)
            if up or d.get("k") == "part" and not any(x["files"] for x in self.disks if x["part"] == d["part"]):
                continue
            result.setdefault(d["part"], []).append(d["p"])
        # раздел целиком: пустой путь, для помощника это пустой список
        return [{"part": n, "paths": [] if "" in paths else paths} for n, paths in sorted(result.items())]

    def ask_folder(self):
        folder = QFileDialog.getExistingDirectory(self, "Куда извлечь", self.settings.value("save_dir", ""))
        if folder:
            self.settings.setValue("save_dir", folder)
        return folder

    def extract_selected(self):
        if items := self.selection():
            self.extract(items)

    def extract_all(self):
        self.extract([{"part": d["part"], "paths": []} for d in self.disks if d["files"]]
                     if self.disks else [{"part": 0, "paths": []}])

    def extract(self, items):
        folder = self.ask_folder()
        if not folder:
            return
        self.start("Извлечение")

        def done(m):
            text = f"Извлечено файлов: {m['extracted']} ({human(m['bytes']) or 0})"
            for key, name in (("existing", "уже были на месте"), ("failed", "с ошибками")):
                if m[key]:
                    text += f", {name}: {m[key]}"
            if other := m["skipped"] - m["existing"]:
                text += f", пропущено: {other}"
            self.finish(text)
            bad = m["failed"] or m["differing"]
            self.message(QMessageBox.Icon.Warning if bad else QMessageBox.Icon.Information,
                         f"{text}\n\nПапка: {folder}", self.problems)

        self.helper.request("extract", self.on_event, done, self.on_error, snapshot=self.current()["num"],
                            items=items, dest=folder)

    def view_file(self, item):
        """Двойной щелчок: файл извлекается во временную папку и открывается своей программой."""
        d = item.data(0, ROLE)
        if d.get("k") != "file" or self.busy:
            return
        if d["n"].lower().endswith(NO_OPEN):
            self.message(QMessageBox.Icon.Information, "Программы и сценарии из архива не запускаются. Извлеките файл в папку.")
            return
        if self.temp is None:
            self.temp = tempfile.mkdtemp(prefix="acronis-")
        folder = tempfile.mkdtemp(dir=self.temp)
        self.start("Открывается файл")

        def done(m):
            files = [os.path.join(r, f) for r, _, names in os.walk(folder) for f in names]
            # Поиск в архиве не различает регистр: взять файл с точным именем.
            files = [f for f in files if os.path.basename(f) == d["n"]] or files
            if m["failed"] or not files:
                self.finish()
                self.message(QMessageBox.Icon.Warning, "Файл не удалось прочитать.", self.problems)
                return
            os.chmod(files[0], 0o400)
            self.finish("Открыта временная копия, изменения в архив не попадут")
            self.show_file(files[0])

        self.helper.request("extract", self.on_event, done, self.on_error, snapshot=self.current()["num"],
                            items=[{"part": d["part"], "paths": [d["p"]]}], dest=folder)

    @staticmethod
    def show_file(path):
        QDesktopServices.openUrl(QUrl.fromLocalFile(path))

    # --- образ, проверка, сведения -------------------------------------------
    def save_image(self, part=None):
        disk = 0
        if part is None:
            choices = []
            disks = self.current().get("disks", [])
            if self.info.get("choose_disk"):
                choices += [(f"Диск {d['disk']} целиком, {human(d['size'])}", d["disk"], 0) for d in disks]
            elif disks:
                choices.append((f"Диск целиком, {human(disks[0]['size'])}", 0, 0))
            for d in self.disks:
                name = " ".join(x for x in (d["drive"], d["fs"], d["label"], human(d["size"])) if x)
                choices.append((f"Раздел {d['part']}: {name}", 0, d["part"]))
            text, ok = QInputDialog.getItem(self, "Сохранить образ", "Что сохранить в файл .img:",
                                            [c[0] for c in choices], 0, False)
            if not ok:
                return
            _, disk, part = next(c for c in choices if c[0] == text)
        base = os.path.splitext(os.path.basename(self.path))[0] + (f"-part{part}" if part else f"-disk{disk or 1}") + ".img"
        path, _ = QFileDialog.getSaveFileName(self, "Сохранить образ", os.path.join(self.settings.value("save_dir", ""), base),
                                              "Образ диска (*.img);;Все файлы (*)",
                                              options=QFileDialog.Option.DontConfirmOverwrite)
        if not path:
            return
        self.start("Сохраняется образ")

        def done(m):
            text = f"Образ сохранён: {human(m['size'])}, на диске занято около {human(m['written'])}"
            self.finish(text)
            if m["problems"]:
                text += f"\n\nЧасть данных архива повреждена, замечаний: {m['problems']}."
            self.message(QMessageBox.Icon.Warning if m["problems"] else QMessageBox.Icon.Information,
                         f"{text}\n\n{path}", self.problems)

        self.helper.request("image", self.on_event, done, self.on_error, snapshot=self.current()["num"],
                            disk=disk, part=part, dest=path)

    def verify(self):
        self.start("Проверка архива")

        def done(m):
            if m["problems"]:
                self.finish("Архив повреждён")
                self.message(QMessageBox.Icon.Warning, f"Найдено повреждений: {m['problems']}. Остальное можно извлечь.",
                             self.problems)
            else:
                self.finish("Архив исправен")
                self.message(QMessageBox.Icon.Information, "Архив исправен.", self.problems)

        self.helper.request("verify", self.on_event, done, self.on_error)

    def show_info(self):
        i = self.info
        lines = [f"Файл: {self.path}", f"Формат: {i['format']}", f"Шифрование: {i['enc'] or self.current().get('enc') or 'нет'}", ""]
        lines += [f"Частей архива: {len(i['volumes'])}"] + [f"  {v['name']}, {human(v['size'])}" for v in i["volumes"]]
        lines += ["", f"Копий в архиве: {len(i['snapshots'])}"]
        for n in range(self.snaps.count()):
            s = self.snaps.itemData(n)
            lines.append(f"  {self.snaps.itemText(n)}, {'файлы и папки' if s['file'] else 'образ диска'}")
            if s.get("err"):
                lines.append(f"    ошибка: {s['err']}")
        if i.get("problems"):
            lines += ["", "Замечания при чтении:"] + ["  " + p for p in i["problems"][:5000]]
        dialog = QDialog(self)
        dialog.setWindowTitle("Сведения об архиве")
        text = QPlainTextEdit("\n".join(lines))
        text.setReadOnly(True)
        buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Close)
        buttons.rejected.connect(dialog.reject)
        lay = QVBoxLayout(dialog)
        lay.addWidget(text)
        lay.addWidget(buttons)
        dialog.resize(640, 420)
        dialog.exec()

    def about(self):
        self.message(QMessageBox.Icon.Information,
                     f"acronis {VERSION}\n\nПросмотр архивов Acronis (.tib, .tibx) и извлечение файлов. Архивы "
                     "открываются только на чтение.\n\nФорматы разбирает untib (github.com/atdt/untib, лицензия MIT). "
                     "Это независимая открытая программа. Она не связана с компанией Acronis, название Acronis "
                     "принадлежит её владельцу и указывает только на формат архивов.")

    def closeEvent(self, e):
        if self.busy and QMessageBox.question(self, "Архивы Acronis", f"{self.busy}: работа не закончена. Прервать и выйти?") \
                != QMessageBox.StandardButton.Yes:
            e.ignore()
            return
        self.settings.setValue("geometry", self.saveGeometry())
        if self.helper:
            self.helper.close()
            self.helper = None
        if self.temp:
            shutil.rmtree(self.temp, ignore_errors=True)
        e.accept()


def main():
    if "--version" in sys.argv[1:]:
        print("acronis", VERSION)
        return 0
    if "-h" in sys.argv[1:] or "--help" in sys.argv[1:]:
        print("Запуск: acronis [АРХИВ.tib | АРХИВ.tibx]\nБез окна: untib info|list|extract|rebuild|verify, см. untib -h")
        return 0
    app = QApplication(sys.argv)
    app.setApplicationName("acronis")
    app.setDesktopFileName("acronis")
    QLocale.setDefault(QLocale(QLocale.Language.Russian, QLocale.Country.Russia))
    window = Window()
    window.show()
    files = app.arguments()[1:]
    if files:
        QTimer.singleShot(0, lambda: window.open_archive(files[0]))
    return app.exec()


if __name__ == "__main__":
    sys.exit(main())
