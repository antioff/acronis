#!/usr/bin/python3
"""acronis: окно для снятия дисков в архивы Acronis .tib, их записи на диск и извлечения файлов (.tib, .tibx).

Форматы разбирает библиотека untib (Go) внутри программы-помощника; окно
общается с ней строками JSON через stdin и stdout (описание в helper/main.go).
Готовый архив открывается только на чтение.
"""
import enum
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time

try:
    from PyQt6 import QtCore, QtGui, QtWidgets
except ImportError:                      # ALT p8: Python 3.5 и PyQt5 5.9
    from PyQt5 import QtCore, QtGui, QtWidgets

QLocale, QObject, QProcess, QSettings, Qt, QTimer, QUrl, pyqtSignal = (
    QtCore.QLocale, QtCore.QObject, QtCore.QProcess, QtCore.QSettings, QtCore.Qt, QtCore.QTimer, QtCore.QUrl, QtCore.pyqtSignal)
QDesktopServices, QIcon, QKeySequence = QtGui.QDesktopServices, QtGui.QIcon, QtGui.QKeySequence
QAction = getattr(QtGui, "QAction", None) or QtWidgets.QAction
(QAbstractItemView, QApplication, QCheckBox, QComboBox, QDialog, QDialogButtonBox, QFileDialog, QFormLayout, QHBoxLayout,
 QHeaderView, QInputDialog, QLabel, QLineEdit, QMainWindow, QMenu, QMessageBox, QPlainTextEdit, QProgressBar, QPushButton,
 QStyle, QToolBar, QTreeWidget, QTreeWidgetItem, QVBoxLayout, QWidget) = (getattr(QtWidgets, n) for n in (
     "QAbstractItemView QApplication QCheckBox QComboBox QDialog QDialogButtonBox QFileDialog QFormLayout QHBoxLayout "
     "QHeaderView QInputDialog QLabel QLineEdit QMainWindow QMenu QMessageBox QPlainTextEdit QProgressBar QPushButton "
     "QStyle QToolBar QTreeWidget QTreeWidgetItem QVBoxLayout QWidget").split())

# Код пишется по правилам PyQt5 (Qt.AlignCenter) и без f-строк: он работает и в p8.
# В PyQt6 имена перечислений спрятаны глубже (Qt.AlignmentFlag.AlignCenter): достать их.
if QtCore.PYQT_VERSION >= 0x060000:
    for cls in (Qt, QLocale, QProcess, QDialog, QMessageBox, QStyle, QDialogButtonBox, QLineEdit, QFileDialog, QAbstractItemView,
                QHeaderView, QTreeWidgetItem):
        for kind in list(vars(cls).values()):
            if isinstance(kind, enum.EnumMeta):
                for name, value in kind.__members__.items():
                    if not hasattr(cls, name):
                        setattr(cls, name, value)

VERSION = "@VERSION@"
HELPER = os.environ.get("ACRONIS_HELPER", "@HELPER@")
SEARCH_LIMIT = 5000
# Двойной щелчок по таким файлам их бы запустил, а не показал.
NO_OPEN = (".desktop", ".sh", ".exe", ".msi", ".bat", ".cmd", ".jar", ".appimage", ".run", ".py", ".pl")

NAME, SIZE, TIME, KIND = range(4)
ROLE = Qt.UserRole          # данные строки (dict) в столбце 0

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
    if size is None or size < 0:
        return ""
    units = ["Б", "КБ", "МБ", "ГБ", "ТБ"]
    while size >= 1024 and len(units) > 1:
        size /= 1024
        units.pop(0)
    return "{} {}".format(QLocale().toString(float(size), "f", 0 if units[0] == "Б" else 1), units[0])


def explain(text):
    low = text.lower()
    for key, ru in ERRORS:
        if key in low:
            return "{}\n\nОтвет программы: {}".format(ru, text)
    return text


def as_root():
    """Чем запустить помощника с правами root: в LiveCD sudo без пароля, иначе окно pkexec."""
    if os.geteuid() == 0:
        return []
    try:
        if subprocess.call(["sudo", "-n", "true"], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL) == 0:
            return ["sudo", "-n"]
    except OSError:
        pass
    return ["pkexec"]


class Helper(QObject):
    """Процесс-помощник: очередь запросов и раздача ответов."""
    crashed = pyqtSignal(str)

    def __init__(self, parent, root=False):
        super().__init__(parent)
        self.root = root or os.geteuid() == 0
        self.last = 0
        self.calls = {}
        self.buffer = b""
        self.proc = QProcess(self)
        self.proc.readyReadStandardOutput.connect(self.read)
        self.proc.finished.connect(self.finished)
        self.proc.errorOccurred.connect(self.failed)
        command = (as_root() if root else []) + [HELPER]
        self.proc.start(command[0], command[1:])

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
            m = json.loads(line.decode())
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
        if error == QProcess.FailedToStart:
            self.crashed.emit("Не запускается {}".format(self.proc.program()))

    def finished(self, code):
        if self.calls and code in (126, 127) and self.root:
            self.crashed.emit("Права администратора не получены.")
        elif self.calls:
            text = bytes(self.proc.readAllStandardError()).decode(errors="replace")
            self.crashed.emit("Чтение архива прервалось (код {}).\n{}".format(code, text[-2000:]))

    def close(self, wait=2000):
        self.calls = {}
        self.blockSignals(True)
        self.proc.closeWriteChannel()
        if not self.proc.waitForFinished(wait):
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
            up = view.header().sortIndicatorOrder() == Qt.AscendingOrder
            return (order[0] < order[1]) == up
        if col == NAME:
            return self.text(NAME).lower() < other.text(NAME).lower()
        if col == SIZE:
            return a.get("s", -1) < b.get("s", -1)
        return self.text(col) < other.text(col)


class Window(QMainWindow):
    def __init__(self, live=False):
        super().__init__()
        self.live = live          # загрузка с ISO сразу в программу, рабочего стола нет
        self.settings = QSettings("acronis", "acronis")
        self.helper = None
        self.path = ""
        self.info = {}
        self.disks = []           # разделы открытого снимка, пусто у файловой копии
        self.busy = ""            # что делается сейчас, для строки состояния
        self.problems = []
        self.temp = None
        self.then, self.root = None, False
        self.started = 0
        self.setAcceptDrops(True)
        self.setWindowTitle("Архивы Acronis")
        self.setWindowIcon(QIcon.fromTheme("acronis"))
        self.build()
        self.resize(1000, 650)
        geometry = self.settings.value("geometry")
        if geometry:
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
            a.setToolTip((tip or text.replace("&", "").rstrip("…")) + (" ({})".format(key) if key else ""))
            return a

        self.a_open = action("&Открыть архив…", ("document-open", QStyle.SP_DialogOpenButton), self.choose, "Ctrl+O")
        self.a_extract = action("&Извлечь выбранное…", ("archive-extract", QStyle.SP_DialogSaveButton), self.extract_selected,
                                "Ctrl+E", "Извлечь выбранные файлы и папки")
        self.a_all = action("Извлечь &всё…", ("archive-extract", QStyle.SP_DialogSaveButton), self.extract_all)
        self.a_image = action("Сохранить &образ…", ("drive-harddisk", QStyle.SP_DriveHDIcon), self.save_image,
                              None, "Сохранить диск или раздел целиком в файл .img")
        self.a_take = action("С&нять образ диска…", ("drive-harddisk", QStyle.SP_DriveHDIcon), self.take_image,
                             "Ctrl+N", "Снять диск или его разделы в архив .tib")
        self.a_write = action("За&писать на диск…", ("media-record", QStyle.SP_ArrowDown), self.write_disk,
                              None, "Восстановить диск из открытого архива")
        self.a_clone = action("&Копировать диск на диск…", ("edit-copy", QStyle.SP_DriveHDIcon), self.clone_disk,
                              None, "Скопировать диск на другой диск сразу, без архива")
        self.a_rescue = action("Спасти &плохо читаемый диск…", ("tools-media-optical-burn", QStyle.SP_MessageBoxWarning), self.rescue_disk,
                               None, "Побайтный образ сбоящего диска программой ddrescue, с картой прочитанного")
        self.a_virtual = action("&Виртуализация…", ("computer", QStyle.SP_ComputerIcon), self.virtual_disk,
                                None, "Диск ПК или архив в машину VirtualBox")
        self.a_verify = action("&Проверить", ("dialog-ok-apply", QStyle.SP_DialogApplyButton), self.verify,
                               None, "Проверить контрольные суммы архива")
        self.a_info = action("&Сведения", ("dialog-information", QStyle.SP_MessageBoxInformation), self.show_info)
        self.a_quit = action("В&ыход", ("application-exit", QStyle.SP_DialogCloseButton), self.close, "Ctrl+Q")
        menu = self.menuBar().addMenu("&Архив")
        for a in (self.a_open, self.a_info, None, self.a_extract, self.a_all, self.a_image, self.a_verify, None,
                  self.a_take, self.a_write, self.a_clone, self.a_rescue, self.a_virtual, None,
                  self.a_quit):
            menu.addAction(a) if a else menu.addSeparator()
        about = self.menuBar().addMenu("&Справка").addAction("&О программе")
        about.triggered.connect(self.about)

        bar = QToolBar("Действия")
        bar.setObjectName("main")
        bar.setMovable(False)
        bar.setToolButtonStyle(Qt.ToolButtonTextBesideIcon)
        for a in (self.a_open, self.a_extract, self.a_all, self.a_verify, self.a_take, self.a_write):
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
        self.hint = self.make_start()
        self.tree.hide()
        box = QWidget()
        lay = QVBoxLayout(box)
        lay.setContentsMargins(0, 0, 0, 0)
        for w in (self.hint, self.tree, self.found):
            lay.addWidget(w)
        self.setCentralWidget(box)

        self.status = QLabel()
        self.status.setTextFormat(Qt.PlainText)
        self.progress = QProgressBar()
        self.progress.setMaximumWidth(220)
        self.stop = QPushButton("Прервать")
        self.helper_now, self.writing, self.password = None, False, ""
        self.stop.clicked.connect(lambda: self.cancel())
        self.statusBar().addWidget(self.status, 1)
        self.statusBar().addPermanentWidget(self.progress)
        self.statusBar().addPermanentWidget(self.stop)

    def make_start(self):
        """Начальная страница: дела программы."""
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.addStretch(1)
        grid = QtWidgets.QGridLayout()
        grid.setHorizontalSpacing(24)
        buttons = [("Снять образ диска", "Диск или разделы в сжатый архив .tib", self.take_image, QStyle.SP_DriveHDIcon),
                   ("Записать архив на диск", "Из .tib, .tibx или .vhd, чтобы компьютер загрузился",
                    lambda: self.choose(self.write_disk, IMAGES), QStyle.SP_ArrowDown),
                   ("Открыть архив", "Посмотреть и извлечь файлы из .tib и .tibx", self.choose, QStyle.SP_DialogOpenButton),
                   ("Копировать диск на диск", "Сразу на другой диск, без архива", self.clone_disk, QStyle.SP_DriveNetIcon),
                   ("Спасти плохо читаемый диск", "Побайтный образ через ddrescue, с картой", self.rescue_disk,
                    QStyle.SP_MessageBoxWarning),
                   ("Виртуализация", "Диск ПК или архив в машину VirtualBox", self.virtual_disk, QStyle.SP_ComputerIcon)]
        if self.live:
            buttons += [("Перезагрузить", "", lambda: self.power("reboot"), QStyle.SP_BrowserReload),
                        ("Выключить", "", lambda: self.power("poweroff"), QStyle.SP_TitleBarCloseButton)]
        for n, (text, tip, slot, icon) in enumerate(buttons):
            b = QPushButton(self.style().standardIcon(icon), "  " + text)
            b.setMinimumSize(320, 44 if tip else 34)
            b.clicked.connect(lambda checked=False, f=slot: f())
            cell = QVBoxLayout()
            cell.addWidget(b)
            cell.addWidget(QLabel(tip), 0, Qt.AlignHCenter)
            cell.addSpacing(8)
            grid.addLayout(cell, n // 2, n % 2)
        line = QHBoxLayout()
        line.addStretch(1)
        line.addLayout(grid)
        line.addStretch(1)
        lay.addLayout(line)
        note = QLabel("Архив можно перетащить сюда. Если он из нескольких частей, откройте любую: остальные должны "
                      "лежать рядом.")
        note.setWordWrap(True)
        note.setAlignment(Qt.AlignCenter)
        lay.addWidget(note)
        lay.addStretch(1)
        return page

    def make_tree(self):
        t = QTreeWidget()
        t.setHeaderLabels(["Имя", "Размер", "Изменён", "Тип"])
        t.setSelectionMode(QAbstractItemView.ExtendedSelection)
        t.setUniformRowHeights(True)
        t.setSortingEnabled(True)
        t.sortByColumn(NAME, Qt.AscendingOrder)
        t.header().setSectionResizeMode(NAME, QHeaderView.Stretch)
        t.header().setStretchLastSection(False)
        for col, width in ((SIZE, 110), (TIME, 160), (KIND, 130)):
            t.setColumnWidth(col, width)
        t.setContextMenuPolicy(Qt.CustomContextMenu)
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
        (menu.exec if hasattr(menu, "exec") else menu.exec_)(tree.viewport().mapToGlobal(pos))

    def update_actions(self):
        opened, idle = bool(self.info), not self.busy
        self.a_open.setEnabled(idle)
        self.a_take.setEnabled(idle)
        for a in (self.a_clone, self.a_rescue, self.a_virtual):
            a.setEnabled(idle)
        self.a_write.setEnabled(opened and idle and bool(self.disks or self.current().get("disks")))
        self.hint.setEnabled(idle)
        self.a_info.setEnabled(opened)
        self.a_verify.setEnabled(opened and idle)
        self.a_all.setEnabled(opened and idle and not (self.disks and not any(self.readable(d) for d in self.disks)))
        self.a_image.setEnabled(opened and idle and bool(self.disks or self.current().get("disks")))
        self.a_extract.setEnabled(opened and idle and bool(self.selection()))
        self.snaps.setEnabled(opened and idle)
        self.find.setEnabled(opened and idle)
        self.stop.setVisible(bool(self.busy))
        self.progress.setVisible(bool(self.busy))

    def start(self, text):
        self.busy = text
        self.started = time.time()
        self.problems = []
        self.status.setText(text + "…")
        self.progress.setRange(0, 0)
        self.update_actions()

    def cancel(self):
        helper = self.helper_now or self.helper
        if not helper or self.writing and QMessageBox.question(
                self, "Архивы Acronis", "Диск записан не полностью и останется непригодным. Всё равно прервать?") != QMessageBox.Yes:
            return
        helper.cancel()

    def finish(self, text=""):
        self.busy = ""
        self.status.setText(text)
        self.update_actions()

    def on_event(self, m):
        """Ход работы и замечания, общие для всех запросов."""
        ev = m["ev"]
        if ev == "progress":
            if m.get("disk"):
                self.disk_progress(m)
            elif m.get("total"):
                self.progress.setRange(0, 1000)
                self.progress.setValue(m["done"] * 1000 // m["total"])
            elif "bytes" in m:
                self.status.setText("{}: файлов {}, {}".format(self.busy, m['count'], human(m['bytes'])))
            else:
                self.status.setText("{}: записей {}".format(self.busy, m['count']))
        elif ev == "fail":
            self.problems.append("ОШИБКА {}: {}".format(m['p'], m['msg']))
        elif ev == "skip":
            self.problems.append("пропущен {}: {}".format(m['p'], SKIPS.get(m['msg'], m['msg'])))
        elif ev == "warn":
            self.problems.append("замечание: {}".format(m['msg']))

    def disk_progress(self, m):
        done, total = m["done"], max(m["total"], 1)
        self.progress.setRange(0, 1000)
        self.progress.setValue(min(done * 1000 // total, 1000))
        text = "{}: {} из {}".format(self.busy, human(done), human(total))
        if m.get("written"):
            text += ", в архиве {}".format(human(m["written"]))
        spent = time.time() - self.started
        if done and done < total and spent > 10:
            left = int(spent * (total - done) / done)
            text += ", осталось примерно " + ("{} ч {} мин".format(left // 3600, left // 60 % 60) if left >= 3600 else
                                              "{} мин".format(left // 60) if left >= 60 else "меньше минуты")
        elif done >= total:
            text = "{}: данные дописываются на диск".format(self.busy)
        self.status.setText(text)

    def on_error(self, m):
        if m.get("cancelled"):
            self.finish("Прервано")
            return
        self.finish()
        self.message(QMessageBox.Warning, explain(m["msg"]), self.problems)

    def message(self, icon, text, details=()):
        box = QMessageBox(icon, "Архивы Acronis", text, QMessageBox.Ok, self)
        box.setTextFormat(Qt.PlainText)   # имена из архива не должны стать разметкой
        if details:
            more = len(details) - 5000
            box.setDetailedText("\n".join(details[:5000]) + ("\n… и ещё {}".format(more) if more > 0 else ""))
        run(box)

    # --- открытие -----------------------------------------------------------
    def dragEnterEvent(self, e):
        if e.mimeData().hasUrls() and not self.busy:
            e.acceptProposedAction()

    def dropEvent(self, e):
        path = e.mimeData().urls()[0].toLocalFile()
        if path:
            QTimer.singleShot(0, lambda: self.open_archive(path))

    def choose(self, then=None, images=""):
        """images: маска образов дисков, если годятся и они; такой файл сразу идёт в запись на диск."""
        folder = self.settings.value("open_dir", "")
        if self.live:                    # в этом режиме разделы сами не подключаются
            folder = self.pick_store("На каком разделе лежит архив")
            if not folder:
                return
        mask = "Архивы Acronis (*.tib *.tibx *.TIB *.TIBX)"
        if images:
            mask = "Архивы и образы дисков (*.tib *.tibx *.TIB *.TIBX {};;{};;{}".format(images.split("(")[1], mask, images)
        path, _ = QFileDialog.getOpenFileName(self, "Выберите архив или образ" if images else "Открыть архив Acronis", folder,
                                              mask + ";;Все файлы (*)")
        if images and os.path.splitext(path)[1].lower() in (".vhd", ".img", ".raw", ".dd"):
            self.settings.setValue("open_dir", os.path.dirname(path))
            self.clone_disk(path)
        elif path:
            self.open_archive(path, then=then)

    def open_archive(self, path, password="", then=None, root=False):
        """then: что сделать, когда архив откроется; root: читать архив с правами администратора."""
        self.close_archive()
        self.then, self.root = then, root
        self.path = os.path.abspath(path)
        self.settings.setValue("open_dir", os.path.dirname(self.path))
        self.helper = Helper(self, root)
        self.helper.crashed.connect(self.on_crash)
        self.start("Открывается архив")
        self.helper.request("open", self.on_event, self.opened, self.open_failed, path=self.path, password=password)
        self.password = password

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
        self.message(QMessageBox.Critical, text)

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
        password, ok = QInputDialog.getText(self, "Архив зашифрован", text, QLineEdit.Password)
        if ok and password:
            self.open_archive(self.path, password, self.then, self.root)
        else:
            self.tree.hide()
            self.hint.show()

    def opened(self, m):
        method = m.get("need_password")
        if method:
            self.finish()
            self.ask_password("Пароль архива ({}):".format(method))
            return
        self.info = m
        self.setWindowTitle("{}: архивы Acronis".format(os.path.basename(self.path)))
        kinds = {"full": "полная", "base": "полная", "incremental": "добавочная"}
        for s in m["snapshots"]:
            text = "№ {}".format(s['num'])
            if s["time"]:
                text += ", {}".format(s['time'])
            if s["type"]:
                text += ", {}".format(kinds.get(s['type'], s['type']))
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
                text = "Раздел {}".format(d['part'])
                if d["drive"]:
                    text += " ({})".format(d['drive'])
                if d["label"]:
                    text += " {}".format(d['label'])
                row = Row([text, human(d["size"]), "", d["fs"] or "неизвестная"])
                row.setData(0, ROLE, {"k": "part", "part": d["part"], "p": "", "s": d["size"], "order": d["part"], "fs": d["fs"],
                                      "need_root": d.get("need_root", False)})
                row.setIcon(0, self.style().standardIcon(QStyle.SP_DriveHDIcon))
                row.setTextAlignment(SIZE, Qt.AlignRight | Qt.AlignVCenter)
                if d["files"]:
                    row.setChildIndicatorPolicy(QTreeWidgetItem.ShowIndicator)
                else:
                    row.setToolTip(0, "Файлы этой файловой системы программа не показывает. Сохраните образ раздела.")
                self.tree.addTopLevelItem(row)
            text = "Образ диска, разделов: {}".format(len(self.disks))
            if any(not d["files"] for d in self.disks):
                text += ". Разделы без стрелки можно только сохранить образом"
        else:
            self.tree.addTopLevelItems([self.row(d, 0) for d in root])
            text = "Копия файлов и папок"
        if self.problems:
            text += ". Замечаний: {}, см. «Сведения»".format(len(self.problems))
            self.info["problems"] = self.problems
        self.finish(text)
        then, self.then = self.then, None
        if then:
            QTimer.singleShot(0, then)
        elif self.tree.topLevelItemCount() == 1 and not self.tree.topLevelItem(0).data(0, ROLE).get("need_root"):
            self.tree.topLevelItem(0).setExpanded(True)

    def row(self, d, part, name=None):
        folder = d["k"] == "dir"
        row = Row([name or d["n"], human(d["s"]) if not folder else "", d["t"], KINDS.get(d["k"], d["k"])])
        row.setData(0, ROLE, {**d, "part": part, "order": 0 if folder else 1})
        row.setIcon(0, self.style().standardIcon(
            QStyle.SP_DirIcon if folder else QStyle.SP_FileIcon))
        row.setTextAlignment(SIZE, Qt.AlignRight | Qt.AlignVCenter)
        if folder and name is None:
            row.setChildIndicatorPolicy(QTreeWidgetItem.ShowIndicator)
        return row

    def expand(self, item):
        """Содержимое папки читается, когда её раскрыли первый раз."""
        d = item.data(0, ROLE)
        if d.get("loaded") or not self.helper:
            return
        if self.busy:
            item.setExpanded(False)
            return
        if d.get("need_root") and not self.helper.root:
            item.setExpanded(False)
            QTimer.singleShot(0, lambda: self.ask_root(d["fs"]))
            return
        item.setData(0, ROLE, {**d, "loaded": True})
        rows = []
        self.start("Читается папка")

        def done(m):
            item.addChildren([self.row(r, d["part"]) for r in rows])
            if not rows:
                item.setChildIndicatorPolicy(QTreeWidgetItem.DontShowIndicator)
            self.finish("Записей в папке: {}".format(len(rows)))
            if self.problems:
                self.message(QMessageBox.Warning, "Папка прочитана не полностью.", self.problems)

        def error(m):
            item.setData(0, ROLE, d)
            item.setExpanded(False)
            if "unsupported_fs" in m:
                self.finish()
                self.message(QMessageBox.Information, "Файлы этого раздела программа показать не может: читаются "
                             "NTFS, FAT, exFAT, ext2/3/4, а с правами администратора XFS, Btrfs, F2FS, ReiserFS, JFS, HFS+, ZFS, "
                             "тома LVM и RAID 1. Раздел можно сохранить образом и открыть другой программой.")
            else:
                self.on_error(m)

        self.helper.request("list", lambda m: self.collect(m, rows), done, error,
                            snapshot=self.current()["num"], part=d["part"], dir=d["p"])

    def ask_root(self, fs):
        if QMessageBox.question(self, "Архивы Acronis", "Файлы на {} читает ядро системы, для этого нужны права "
                                "администратора. Открыть архив с этими правами?\n\nАрхив, как и раньше, только "
                                "читается.".format(fs)) == QMessageBox.Yes:
            self.open_archive(self.path, self.password, root=True)

    # --- поиск --------------------------------------------------------------
    def search(self):
        text = self.find.text().strip()
        if not text or self.busy or not self.info:
            return
        self.found.clear()
        self.tree.hide()
        self.found.show()
        self.start("Поиск")
        parts = [d["part"] for d in self.disks if self.readable(d)] if self.disks else [0]
        total = {"n": 0, "more": False}

        def event(m):
            if m["ev"] != "items":
                return self.on_event(m)
            part = m.get("part", 0)
            rows = [self.row(d, part, ("Раздел {}: ".format(part) if part else "") + self.shown(d)) for d in m["items"]]
            self.found.addTopLevelItems(rows)
            self.status.setText("Поиск: найдено {}".format(self.found.topLevelItemCount()))

        def step(m=None):
            if m:
                total["n"] += m["count"]
                total["more"] |= m.get("more", False)
            if parts and not total["more"]:
                self.helper.request("search", event, step, failed, snapshot=self.current()["num"], part=parts.pop(0),
                                    text=text, limit=SEARCH_LIMIT - total["n"])
                return
            note = ". Показаны первые {}, уточните запрос".format(SEARCH_LIMIT) if total["more"] else ""
            if self.problems:
                note += ". Не прочитано: {}, см. «Сведения»".format(len(self.problems))
                self.info["problems"] = self.problems
            self.finish("Найдено: {}{}".format(total['n'], note))

        def failed(m):
            if "unsupported_fs" in m:       # раздел с неизвестной файловой системой
                step({"count": 0})
            else:
                self.on_error(m)

        step()

    def readable(self, d):
        """Показывает ли помощник файлы раздела с теми правами, что у него есть."""
        return d["files"] and (self.helper.root or not d.get("need_root"))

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
            if up or d.get("k") == "part" and not any(self.readable(x) for x in self.disks if x["part"] == d["part"]):
                continue
            result.setdefault(d["part"], []).append(d["p"])
        # раздел целиком: пустой путь, для помощника это пустой список
        return [{"part": n, "paths": [] if "" in paths else paths} for n, paths in sorted(result.items())]

    def ask_folder(self):
        folder = self.settings.value("save_dir", "")
        if self.live:
            folder = self.pick_store("На какой раздел извлечь файлы")
            if not folder:
                return ""
        folder = QFileDialog.getExistingDirectory(self, "Куда извлечь", folder)
        if folder:
            self.settings.setValue("save_dir", folder)
        return folder

    def extract_selected(self):
        items = self.selection()
        if items:
            self.extract(items)

    def extract_all(self):
        self.extract([{"part": d["part"], "paths": []} for d in self.disks if self.readable(d)]
                     if self.disks else [{"part": 0, "paths": []}])

    def extract(self, items):
        folder = self.ask_folder()
        if not folder:
            return
        self.start("Извлечение")

        def done(m):
            text = "Извлечено файлов: {} ({})".format(m['extracted'], human(m['bytes']) or 0)
            for key, name in (("existing", "уже были на месте"), ("failed", "с ошибками")):
                if m[key]:
                    text += ", {}: {}".format(name, m[key])
            other = m["skipped"] - m["existing"]
            if other:
                text += ", пропущено: {}".format(other)
            self.finish(text)
            bad = m["failed"] or m["differing"]
            self.message(QMessageBox.Warning if bad else QMessageBox.Information,
                         "{}\n\nПапка: {}".format(text, folder), self.problems)

        self.helper.request("extract", self.on_event, done, self.on_error, snapshot=self.current()["num"],
                            items=items, dest=folder)

    def view_file(self, item):
        """Двойной щелчок: файл извлекается во временную папку и открывается своей программой."""
        d = item.data(0, ROLE)
        if d.get("k") != "file" or self.busy:
            return
        if d["n"].lower().endswith(NO_OPEN):
            self.message(QMessageBox.Information, "Программы и сценарии из архива не запускаются. Извлеките файл в папку.")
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
                self.message(QMessageBox.Warning, "Файл не удалось прочитать.", self.problems)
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
        disk, folder = 0, self.settings.value("save_dir", "")
        if part is None:
            choices = []
            disks = self.current().get("disks", [])
            if self.info.get("choose_disk"):
                choices += [("Диск {} целиком, {}".format(d['disk'], human(d['size'])), d["disk"], 0) for d in disks]
            elif disks:
                choices.append(("Диск целиком, {}".format(human(disks[0]['size'])), 0, 0))
            for d in self.disks:
                name = " ".join(x for x in (d["drive"], d["fs"], d["label"], human(d["size"])) if x)
                choices.append(("Раздел {}: {}".format(d['part'], name), 0, d["part"]))
            text, ok = QInputDialog.getItem(self, "Сохранить образ", "Что сохранить в файл .img:",
                                            [c[0] for c in choices], 0, False)
            if not ok:
                return
            _, disk, part = next(c for c in choices if c[0] == text)
        if self.live:
            folder = self.pick_store("На какой раздел сохранить")
            if not folder:
                return
        base = os.path.splitext(os.path.basename(self.path))[0] + ("-part{}".format(part) if part else "-disk{}".format(disk or 1)) + ".img"
        path, _ = QFileDialog.getSaveFileName(self, "Сохранить образ", os.path.join(folder, base),
                                              "Образ диска (*.img);;Все файлы (*)",
                                              options=QFileDialog.DontConfirmOverwrite)
        if not path:
            return
        self.start("Сохраняется образ")

        def done(m):
            text = "Образ сохранён: {}, на диске занято около {}".format(human(m['size']), human(m['written']))
            self.finish(text)
            if m["problems"]:
                text += "\n\nЧасть данных архива повреждена, замечаний: {}.".format(m['problems'])
            self.message(QMessageBox.Warning if m["problems"] else QMessageBox.Information,
                         "{}\n\n{}".format(text, path), self.problems)

        self.helper.request("image", self.on_event, done, self.on_error, snapshot=self.current()["num"],
                            disk=disk, part=part, dest=path)

    # --- диски ----------------------------------------------------------------
    def with_root(self, op, on_done, text, **args):
        """Один запрос к отдельному помощнику с правами root; возвращает его."""
        helper = Helper(self, True)
        self.start(text)

        def crashed(why):
            self.finish()
            self.message(QMessageBox.Warning, why)

        def error(m):
            helper.close()
            self.on_error(m)

        def done(m):
            self.finish()
            on_done(helper, m)

        helper.crashed.connect(crashed)
        helper.request(op, self.on_event, done, error, **args)
        return helper

    def pick_store(self, title):
        """Раздел для архивов в режиме загрузки с ISO: подключить и вернуть его папку."""
        result, loop = [], QtCore.QEventLoop()

        def mounted(m):
            result.append(m["dir"])
            loop.quit()

        def failed(m):
            self.message(QMessageBox.Warning, explain(m["msg"]))
            loop.quit()

        def listed(m):
            items = []
            for s in sorted(m["stores"], key=lambda s: not s["usb"]):
                items.append("{}  {}  {}  {}{}".format(s["path"], human(s["size"]), s["fs"], s["model"], ", USB" if s["usb"] else ""))
            if not items:
                failed({"msg": "Не найден раздел NTFS, FAT32, exFAT или Linux. Подключите USB-диск и повторите."})
                return
            text, ok = QInputDialog.getItem(self, title, title + ":", items, 0, False)
            if ok:
                helper.request("mount", None, mounted, failed, path=text.split()[0])
            else:
                loop.quit()

        helper = Helper(self, True)
        helper.crashed.connect(lambda text: failed({"msg": text}))
        helper.request("stores", None, listed, failed)
        run(loop)
        helper.close()
        return result[0] if result else ""

    def take_image(self):
        self.with_root("disks", lambda helper, m: TakeDialog(self, helper, m["disks"]).run(), "Читается список дисков")

    def write_disk(self):
        if not self.disks:
            self.message(QMessageBox.Information, "В этом архиве копия файлов, а не диска. Из него можно извлечь файлы.")
            return
        self.with_root("disks", lambda helper, m: WriteDialog(self, helper, m["disks"]).run(), "Читается список дисков")

    def clone_disk(self, image=""):
        """image: файл образа, который уже выбран источником."""
        def show(helper, m):
            w = CloneDialog(self, helper, m["disks"])
            if image:
                w.setWindowTitle("Записать образ на диск")
                w.go.setText("Записать…")
                w.add_image(os.path.abspath(image))
            w.run()

        self.with_root("disks", show, "Читается список дисков")

    def virtual_disk(self):
        self.with_root("disks", lambda helper, m: VirtualDialog(self, helper, m["disks"]).run(), "Читается список дисков")

    def rescue_disk(self):
        self.with_root("disks", lambda helper, m: RescueDialog(self, helper, m["disks"]).run(), "Читается список дисков")

    def release(self, helper, disk, parts, archive, then):
        """Отключить разделы, с которыми будет работать помощник, и продолжить."""
        def failed(m):
            helper.close()
            self.on_error(m)

        used = [p for p in disk["parts"] if (not parts or p["num"] in parts) and (p["mounts"] or p["busy"])]
        if not used:
            helper.request("release", None, lambda m: then(), failed, path=disk["path"], parts=parts, dest=archive)
            return
        where = ", ".join(sorted({m["dir"] for p in used for m in p["mounts"] or []} | {b for p in used for b in p["busy"] or []}))
        if QMessageBox.question(self, "Диск используется", "С диска {} сейчас открыто: {}\n\nЗакройте программы, которые с ним "
                                "работают. Отключить эти разделы и продолжить?".format(disk["path"], where)) != QMessageBox.Yes:
            self.finish("Отменено")
            helper.close()
            return

        def released(m):
            if m["left"]:
                failed({"msg": "Не отключается: {}.\n\nДиск, с которого работает система, снимают и записывают, загрузившись "
                               "с ISO AltLinux.".format(", ".join(m["left"]))})
            else:
                then()

        helper.request("release", None, released, failed, path=disk["path"], parts=parts, dest=archive)

    def power(self, what):
        if QMessageBox.question(self, "Архивы Acronis", "Перезагрузить компьютер?" if what == "reboot" else "Выключить компьютер?") \
                == QMessageBox.Yes:
            self.close()
            subprocess.call(as_root() + ["systemctl", what])

    def verify(self):
        self.start("Проверка архива")

        def done(m):
            if m["problems"]:
                self.finish("Архив повреждён")
                self.message(QMessageBox.Warning, "Найдено повреждений: {}. Остальное можно извлечь.".format(m['problems']),
                             self.problems)
            else:
                self.finish("Архив исправен")
                self.message(QMessageBox.Information, "Архив исправен.", self.problems)

        self.helper.request("verify", self.on_event, done, self.on_error)

    def show_info(self):
        i = self.info
        lines = ["Файл: {}".format(self.path), "Формат: {}".format(i['format']), "Шифрование: {}".format(i['enc'] or self.current().get('enc') or 'нет'), ""]
        lines += ["Частей архива: {}".format(len(i['volumes']))] + ["  {}, {}".format(v['name'], human(v['size'])) for v in i["volumes"]]
        lines += ["", "Копий в архиве: {}".format(len(i['snapshots']))]
        for n in range(self.snaps.count()):
            s = self.snaps.itemData(n)
            lines.append("  {}, {}".format(self.snaps.itemText(n), 'файлы и папки' if s['file'] else 'образ диска'))
            if s.get("err"):
                lines.append("    ошибка: {}".format(s['err']))
        if i.get("problems"):
            lines += ["", "Замечания при чтении:"] + ["  " + p for p in i["problems"][:5000]]
        dialog = QDialog(self)
        dialog.setWindowTitle("Сведения об архиве")
        text = QPlainTextEdit("\n".join(lines))
        text.setReadOnly(True)
        buttons = QDialogButtonBox(QDialogButtonBox.Close)
        buttons.rejected.connect(dialog.reject)
        lay = QVBoxLayout(dialog)
        lay.addWidget(text)
        lay.addWidget(buttons)
        dialog.resize(640, 420)
        run(dialog)

    def about(self):
        self.message(QMessageBox.Information, "\n\n".join((
            "acronis " + VERSION,
            "Снимает диски в архивы Acronis .tib, записывает архивы обратно на диск, показывает и извлекает файлы "
            "из архивов .tib и .tibx. Готовые архивы программа не изменяет.",
            "Форматы читает untib (github.com/atdt/untib, лицензия MIT).",
            "Это независимая открытая программа. Она не связана с компанией Acronis, название Acronis принадлежит "
            "её владельцу и указывает только на формат архивов.")))

    def closeEvent(self, e):
        if self.busy and QMessageBox.question(self, "Архивы Acronis", "{}: работа не закончена. Прервать и выйти?".format(self.busy)) \
                != QMessageBox.Yes:
            e.ignore()
            return
        self.settings.setValue("geometry", self.saveGeometry())
        if self.helper_now:              # помощник сам удалит недописанный архив
            self.helper_now.close(15000)
            self.helper_now = None
        if self.helper:
            self.helper.close()
            self.helper = None
        if self.temp:
            shutil.rmtree(self.temp, ignore_errors=True)
        e.accept()


def disk_title(d):
    text = "{}  {}  {}".format(d["path"], d["model"] or "без названия", human(d["size"]))
    if d["serial"]:
        text += ", № " + d["serial"]
    return text + (", USB" if d["usb"] else "")


IMAGES = "Образы дисков (*.vhd *.VHD *.img *.IMG *.raw *.dd)"


class DiskDialog(QDialog):
    """Общее у окон снятия и записи: выбор диска и таблица его разделов."""
    title, columns = "", ()
    images = False                       # источником может быть и файл образа

    def __init__(self, window, helper, disks):
        super().__init__(window)
        self.window, self.helper, self.disks = window, helper, disks
        self.setWindowTitle(self.title)
        self.form = QFormLayout()
        self.disk = QComboBox()
        for d in disks:
            self.disk.addItem(disk_title(d))
        if self.images:
            self.disk.addItem("Файл образа диска (.vhd, .img)…")
        self.disk.activated.connect(lambda: self.picked())
        self.form.addRow("Диск:", self.disk)
        self.table = QTreeWidget()
        self.table.setHeaderLabels(list(self.columns))
        self.table.setRootIsDecorated(False)
        self.note = QLabel()
        self.note.setWordWrap(True)
        self.note.setTextFormat(Qt.PlainText)
        self.buttons = QDialogButtonBox(QDialogButtonBox.Cancel)
        self.buttons.button(QDialogButtonBox.Cancel).setText("Отмена")
        self.go = self.buttons.addButton("Начать", QDialogButtonBox.AcceptRole)
        self.buttons.accepted.connect(self.accept)
        self.buttons.rejected.connect(self.reject)
        lay = QVBoxLayout(self)
        lay.addLayout(self.form)
        lay.addWidget(self.table)
        lay.addWidget(self.note)
        lay.addWidget(self.buttons)
        self.build()
        self.resize(760, 460)

    def current(self):
        return self.disks[self.disk.currentIndex()]

    def picked(self):
        if self.disk.currentIndex() == len(self.disks):
            path = self.pick_image()
            if path:
                self.add_image(path)
            elif self.disks:
                self.disk.setCurrentIndex(0)
        if self.disks:
            self.changed()

    def add_image(self, path):
        """Файл образа в списке дисков, сразу выбранный."""
        self.disks.append({"path": path, "model": "файл", "size": os.path.getsize(path), "serial": "", "usb": False,
                           "ro": False, "image": True, "parts": []})
        self.disk.insertItem(len(self.disks) - 1, disk_title(self.disks[-1]))
        self.disk.setCurrentIndex(len(self.disks) - 1)

    def pick_image(self):
        folder = self.window.settings.value("save_dir", "")
        if self.window.live:
            folder = self.window.pick_store("На каком разделе лежит образ")
            if not folder:
                return ""
        path, _ = QFileDialog.getOpenFileName(self, "Образ диска", folder, IMAGES + ";;Все файлы (*)")
        return path

    def save_name(self, title, ending, mask):
        """Спросить имя нового файла; пусто, если передумали."""
        folder = self.window.settings.value("save_dir", "")
        if self.window.live:
            folder = self.window.pick_store("На какой раздел сохранить")
            if not folder:
                return ""
        model = "".join(c if c.isalnum() and ord(c) < 128 else "_" for c in self.current()["model"]).strip("_")
        name = time.strftime("%Y%m%d-%H%M-") + (model or "disk") + ending
        path, _ = QFileDialog.getSaveFileName(self, title, os.path.join(folder, name), mask, options=QFileDialog.DontConfirmOverwrite)
        if path:
            self.window.settings.setValue("save_dir", os.path.dirname(path))
        return path

    def path_line(self, label):
        """Строка с именем файла и кнопкой «Выбрать…»."""
        line = QHBoxLayout()
        self.path = QLineEdit()
        self.path.textChanged.connect(lambda: self.refresh())
        choose = QPushButton("Выбрать…")
        choose.clicked.connect(lambda: self.choose())
        line.addWidget(self.path)
        line.addWidget(choose)
        self.form.addRow(label, line)

    def run(self):
        if not self.disks and not self.images:
            self.window.message(QMessageBox.Information, "Дисков не найдено.")
            self.helper.close()
            return
        if self.disks:
            self.changed()
        else:
            self.note.setText("Дисков не найдено. Можно выбрать файл образа.")
            self.go.setEnabled(False)
        self.finished.connect(lambda code: self.start() if code == QDialog.Accepted else self.helper.close())
        self.open()


class TakeDialog(DiskDialog):
    """Снятие диска в .tib."""
    title = "Снять образ диска"
    columns = ("Раздел", "Файловая система", "Метка", "Размер", "Попадёт в архив", "Замечания")
    images = True
    levels = (("Максимальное (дольше всего)", 9), ("Обычное (раз в пять быстрее, архив чуть больше)", 6), ("Быстрое", 1))

    def build(self):
        self.path_line("Архив:")
        self.level = QComboBox()
        for text, value in self.levels:
            self.level.addItem(text, value)
        self.form.addRow("Сжатие:", self.level)
        self.split = QCheckBox("Делить на части по 4 ГБ (на FAT32 включается само)")
        self.form.addRow("", self.split)
        self.check = QCheckBox("Проверить архив после записи")
        self.check.setChecked(True)
        self.form.addRow("", self.check)
        self.table.itemChanged.connect(lambda: self.refresh())
        self.scanned, self.turn = False, 0

    def changed(self):
        self.scanned = False
        self.table.clear()
        self.note.setText("Определяется занятое место…")
        self.go.setEnabled(False)
        self.turn += 1                   # ответ про диск, с которого уже ушли, не нужен
        turn = self.turn
        self.helper.request("scan", None, lambda m: turn == self.turn and self.filled(m),
                            lambda m: turn == self.turn and self.note.setText("Диск не прочитан: " + explain(m["msg"])),
                            path=self.current()["path"])

    def filled(self, m):
        self.scanned = True
        disk = self.current()
        if disk.get("image") and disk["size"] != m["size"]:  # растущий VHD меньше диска, который в нём
            disk["size"] = m["size"]
            self.disk.setItemText(self.disk.currentIndex(), disk_title(disk))
        self.table.blockSignals(True)
        for p in m["parts"]:
            notes = [p["note"]] if p["note"] else []
            notes += ["{}: {}".format(c["name"], c["note"]) for c in p["children"] if c["note"]]
            inside = ", ".join(sorted({c["fs"] for c in p["children"] if c["fs"]}))
            row = QTreeWidgetItem([str(p["num"]) if p["num"] else "весь диск", (p["fs"] or "неизвестная") + (" ({})".format(inside) if inside else ""),
                                   p["label"] or p["name"], human(p["sectors"] * m["sector"]), human(p["bytes"]), "; ".join(notes)])
            row.setToolTip(5, "\n".join(notes))
            row.setData(0, ROLE, p)
            row.setCheckState(0, Qt.Checked)
            self.table.addTopLevelItem(row)
        self.table.blockSignals(False)
        for col in range(5):
            self.table.resizeColumnToContents(col)
        self.refresh()

    def rows(self):
        return [self.table.topLevelItem(i) for i in range(self.table.topLevelItemCount())]

    def refresh(self):
        if not self.scanned:
            return
        chosen = [r.data(0, ROLE) for r in self.rows() if r.checkState(0) == Qt.Checked]
        path = self.path.text()
        text = "До сжатия {}. Со всего остального диска берутся таблица разделов и загрузчик.".format(human(sum(p["bytes"] for p in chosen)))
        if any(p["full"] and p["fs"] == "ntfs" for p in chosen):
            text += ("\nРаздел Windows снимается целиком, архив будет больше. Чтобы снять только занятое, загрузите "
                     "Windows и "
                     "выключите её командой shutdown /s /t 0.")
        folder = os.path.dirname(path)
        if path and os.path.isdir(folder):
            text += "\nСвободно в папке архива: {}.".format(human(shutil.disk_usage(folder).free))
        self.note.setText(text)
        self.go.setEnabled(bool(chosen and path and os.path.isabs(path)))

    def choose(self):
        path = self.save_name("Архив", ".tib", "Архив Acronis (*.tib)")
        if path:
            self.path.setText(path if path.lower().endswith(".tib") else path + ".tib")

    def start(self):
        window, helper, disk, path = self.window, self.helper, self.current(), self.path.text()
        rows = self.rows()
        parts = [r.data(0, ROLE)["num"] for r in rows if r.checkState(0) == Qt.Checked]
        if parts == [0] or len(parts) == len(rows):
            parts = []
        window.helper_now = helper

        def failed(m):
            helper.close()
            window.helper_now = None
            window.on_error(m)

        def done(m):
            text = "Образ снят: прочитано {}, в архиве {}.".format(human(m["read"]), human(m["written"]))
            if len(m["files"]) > 1:
                text += "\nЧастей: {}, хранить их нужно вместе.".format(len(m["files"]))
            if m["bad"]:
                text += ("\n\nНа диске есть нечитаемые места, секторов: {}. В архиве вместо них нули. Диск пора менять.").format(m["bad"])
            text += "\n\n" + "\n".join(m["files"][:20])

            def show(note, icon):
                helper.close()
                window.helper_now = None
                window.finish("Образ снят")
                window.message(icon, text + note, window.problems)

            def verified(v):
                if v["problems"]:
                    show("\n\nПРОВЕРКА НАШЛА ПОВРЕЖДЕНИЯ: {}. Архиву нельзя доверять, снимите образ ещё раз.".format(v["problems"]),
                         QMessageBox.Warning)
                else:
                    show("\n\nАрхив проверен, он исправен.", QMessageBox.Warning if m["bad"] else QMessageBox.Information)

            if not self.check.isChecked():
                show("", QMessageBox.Warning if m["bad"] else QMessageBox.Information)
                return
            window.start("Проверка архива")
            helper.request("open", window.on_event, lambda o: helper.request("verify", window.on_event, verified, failed), failed,
                           path=m["files"][-1])

        def begin():
            window.start("Снимается образ {}".format(disk["path"]))
            helper.request("backup", window.on_event, done, failed, path=disk["path"], dest=path, parts=parts,
                           level=self.level.currentData(), split=4000000000 if self.split.isChecked() else 0)

        window.release(helper, disk, parts, path, begin)


class WriteDialog(DiskDialog):
    """Запись открытого архива на диск."""
    title = "Записать архив на диск"
    columns = ("Раздел", "Размер", "Подключён")

    def build(self):
        self.source = QComboBox()
        disks = self.window.current().get("disks", [])
        if self.window.info.get("choose_disk") and len(disks) > 1:
            for d in disks:
                self.source.addItem("Диск {}, {}".format(d["disk"], human(d["size"])), d["disk"])
        else:
            self.source.addItem("Диск из архива" + (", " + human(disks[0]["size"]) if disks else ""), 0)
        self.form.insertRow(0, "Что записать:", self.source)
        self.form.labelForField(self.disk).setText("На какой диск:")
        self.go.setText("Записать…")

    def changed(self):
        self.table.clear()
        disk = self.current()
        for p in disk["parts"]:
            if p["num"]:
                self.table.addTopLevelItem(QTreeWidgetItem([p["name"], human(p["size"]), ", ".join(m["dir"] for m in p["mounts"] or [])]))
        self.table.resizeColumnToContents(0)
        count = self.table.topLevelItemCount()
        self.note.setText("Сейчас на этом диске разделов: {}. Всё, что на нём есть, будет потеряно.".format(count) if count
                          else "Разделов на этом диске нет. Если на нём что-то записано, оно будет потеряно.")
        self.go.setEnabled(not disk["ro"])

    def start(self):
        window, helper, disk = self.window, self.helper, self.current()
        if not confirm_write(window, disk, "На него запишется архив\n" + window.path):
            helper.close()
            return

        def write(m):
            write_to(window, helper, disk, "restore", "Архив записан", snapshot=window.current()["num"], disk=self.source.currentData())

        def begin():
            def failed(m):
                helper.close()
                window.helper_now = None
                window.on_error(m)
            window.helper_now = helper
            window.start("Открывается архив")
            helper.request("open", window.on_event, write, failed, path=window.path, password=window.password)

        window.release(helper, disk, [], window.path, begin)


class CloneDialog(TakeDialog):
    """Копирование диска сразу на другой диск."""
    title = "Копировать диск на диск"
    columns = ("Раздел", "Файловая система", "Метка", "Размер", "Скопируется", "Замечания")

    def build(self):
        self.form.labelForField(self.disk).setText("Откуда:")
        self.target = QComboBox()
        self.target.addItem("выберите диск", None)
        for d in self.disks:
            if not d["ro"] and not d.get("image"):
                self.target.addItem(disk_title(d), d["path"])
        self.target.activated.connect(lambda: self.refresh())
        self.form.addRow("Куда:", self.target)
        self.go.setText("Копировать…")
        self.scanned, self.turn = False, 0

    def filled(self, m):
        super().filled(m)
        for row in self.rows():          # диск копируется целиком
            row.setData(0, Qt.CheckStateRole, None)

    def onto(self):
        return next((d for d in self.disks if d["path"] == self.target.currentData()), None)

    def refresh(self):
        if not self.scanned:
            return
        parts, onto = [r.data(0, ROLE) for r in self.rows()], self.onto()
        text = "Скопируется {}: занятое место разделов, таблица разделов и загрузчик.".format(human(sum(p["bytes"] for p in parts)))
        same = onto is self.current()
        if same:
            text += "\nВыберите два разных диска."
        elif onto:
            text += "\nВсё, что есть на диске {}, будет потеряно.".format(onto["path"])
        self.note.setText(text)
        self.go.setEnabled(bool(onto) and not same)

    def start(self):
        window, helper, disk, onto = self.window, self.helper, self.current(), self.onto()
        if not confirm_write(window, onto, "На него скопируется диск\n" + disk_title(disk)):
            helper.close()
            return
        window.release(helper, disk, [], "", lambda: window.release(
            helper, onto, [], disk["path"] if disk.get("image") else "", lambda: write_to(window, helper, onto, "clone", "Диск скопирован", path=disk["path"])))


class VirtualDialog(TakeDialog):
    """Диск ПК или диск из открытого архива в VHD и готовую машину VirtualBox."""
    title = "Виртуализация"
    columns = ("Раздел", "Файловая система", "Метка", "Размер", "Занято", "Замечания")

    def build(self):
        self.form.labelForField(self.disk).setText("Что запускать:")
        self.archived = []
        if self.window.disks:
            numbers = sorted({d["disk"] for d in self.window.disks})
            choose = self.window.info.get("choose_disk") and len(numbers) > 1
            name = os.path.basename(self.window.path)
            for n, number in enumerate(numbers if choose else [0]):
                self.archived.append({"path": "", "model": os.path.splitext(name)[0], "size": 0, "ro": True, "parts": [], "number": number})
                self.disk.insertItem(n, "Открытый архив {}{}".format(name, ", диск {}".format(number) if choose else ""))
            self.disks = self.archived + self.disks
            self.disk.setCurrentIndex(0)
        self.path_line("Файл диска VHD:")
        self.prepare = QCheckBox("Включить в Windows драйвер контроллера VirtualBox")
        self.prepare.setChecked(True)
        self.form.addRow("", self.prepare)
        self.go.setText("Создать")
        self.scanned, self.turn = False, 0

    def changed(self):
        if self.current() not in self.archived:
            super().changed()
            return
        self.turn += 1
        self.table.clear()
        number = self.current()["number"]
        for d in self.window.disks:
            if d["kind"] == "partition" and (len(self.archived) == 1 or d["disk"] == number):
                row = QTreeWidgetItem([str(d["part"]), d["fs"], d["label"], human(d["size"]), human(d["used"]), ""])
                row.setData(0, ROLE, {"bytes": d["used"] or d["size"]})
                self.table.addTopLevelItem(row)
        for col in range(5):
            self.table.resizeColumnToContents(col)
        self.scanned = True
        self.refresh()

    def filled(self, m):
        super().filled(m)
        for row in self.rows():
            row.setData(0, Qt.CheckStateRole, None)

    def refresh(self):
        if not self.scanned:
            return
        path = self.path.text()
        text = ("Рядом с VHD появится файл .vbox: это готовая машина с подходящим контроллером и способом загрузки. Исходный диск "
                "и архив не меняются, Windows настраивается только в копии. Файл VHD займёт примерно {}.").format(
                    human(sum(max(r.data(0, ROLE)["bytes"], 0) for r in self.rows())))
        folder = os.path.dirname(path)
        if path and os.path.isdir(folder):
            text += "\nСвободно в папке: {}.".format(human(shutil.disk_usage(folder).free))
        self.note.setText(text)
        self.go.setEnabled(bool(path and os.path.isabs(path)))

    def choose(self):
        path = self.save_name("Файл диска VirtualBox", ".vhd", "Диск VirtualBox (*.vhd)")
        if path:
            self.path.setText(path if path.lower().endswith(".vhd") else path + ".vhd")

    def start(self):
        window, helper, disk, path = self.window, self.helper, self.current(), self.path.text()
        window.helper_now = helper

        def failed(m):
            helper.close()
            window.helper_now = None
            window.on_error(m)

        def done(m):
            helper.close()
            window.helper_now = None
            window.finish("Машина VirtualBox готова")
            text = "Машина VirtualBox готова.\n\nСистема: {}\nЗагрузка: {}, контроллер {}\nДиск: {}, {}\nМашина: {}".format(
                m["system"] or "не определена", "EFI" if m["efi"] else "BIOS", m["controller"], path, human(m["size"]), m["vbox"])
            if m["notes"]:
                text += "\n\n" + "\n".join(m["notes"])
            if m["bad"]:
                text += "\n\nНа исходном диске есть нечитаемые места, секторов: {}. Вместо них нули.".format(m["bad"])
            if m["missing"]:
                text += "\n\nЭтих разделов в архиве не было, они пустые: {}.".format(", ".join(map(str, m["missing"])))
            text += ("\n\nЧтобы запустить: в VirtualBox «Машина», «Добавить», выбрать файл .vbox. Оба файла держите в одной папке. "
                     "Windows может попросить активацию: для неё это другой компьютер.")
            window.message(QMessageBox.Information, text, window.problems)

        def begin():
            window.start("Создаётся машина VirtualBox")
            helper.request("virtual", window.on_event, done, failed, dest=path, prepare=self.prepare.isChecked(), path=disk["path"],
                           **({} if disk["path"] else {"snapshot": window.current()["num"], "disk": disk["number"]}))

        if disk["path"]:
            window.release(helper, disk, [], path, begin)
        else:
            window.start("Открывается архив")
            helper.request("open", window.on_event, lambda m: begin(), failed, path=window.path, password=window.password)


class RescueDialog(DiskDialog):
    """Побайтный образ сбоящего диска программой ddrescue."""
    title = "Спасти плохо читаемый диск"
    columns = ("Раздел", "Размер", "Подключён")
    big = 2040 << 30                     # больше в VHD не помещается

    def build(self):
        self.path_line("Файл образа:")
        self.retries = QComboBox()
        for text, value in (("не повторять", 0), ("1 раз", 1), ("3 раза", 3), ("10 раз", 10), ("пока не остановлю", -1)):
            self.retries.addItem(text, value)
        self.retries.setCurrentIndex(2)
        self.form.addRow("Повторы по сбойным местам:", self.retries)
        self.go.setText("Начать")

    def changed(self):
        self.table.clear()
        for p in self.current()["parts"]:
            if p["num"]:
                self.table.addTopLevelItem(QTreeWidgetItem([p["name"], human(p["size"]), ", ".join(m["dir"] for m in p["mounts"] or [])]))
        self.table.resizeColumnToContents(0)
        self.refresh()

    def refresh(self):
        disk, path = self.current(), self.path.text()
        text = ("Диск только читается. Сначала в несколько проходов вперёд и назад забирается всё, что читается легко, "
                "сбойные места откладываются и добираются в конце. Образ побайтный: места нужно {}, даже если диск почти пустой. "
                "Остановленное спасение продолжается: выберите тот же диск и тот же файл.").format(human(disk["size"]))
        if disk["size"] > self.big:
            text += "\nДиск больше 2 ТБ, в VHD он не помещается, образ будет в файле .img."
        folder = os.path.dirname(path)
        if path and os.path.isdir(folder):
            text += "\nСвободно в папке: {}.".format(human(shutil.disk_usage(folder).free))
        self.note.setText(text)
        self.go.setEnabled(bool(path and os.path.isabs(path)))

    def choose(self):
        big = self.current()["size"] > self.big
        path = self.save_name("Файл образа (для продолжения выберите начатый)", ".img" if big else ".vhd",
                              "Побайтный образ (*.img)" if big else "Диск VirtualBox (*.vhd);;Побайтный образ (*.img)")
        if path:
            self.path.setText(path if os.path.splitext(path)[1].lower() in (".img", ".vhd") else path + (".img" if big else ".vhd"))

    def start(self):
        window, helper, disk, path = self.window, self.helper, self.current(), self.path.text()
        view = RescueView(window, helper, disk, path)
        window.helper_now = helper

        def over(text):
            helper.close()
            window.helper_now = None
            window.finish(text)

        def failed(m):
            if m.get("can_resume"):
                if QMessageBox.question(window, "Архивы Acronis", "Спасение этого диска в этот файл уже начато. Продолжить с места "
                                        "остановки?") == QMessageBox.Yes:
                    begin(True)
                else:
                    over("Отменено")
                return
            view.close()
            over("")
            window.message(QMessageBox.Warning, explain(m["msg"]))

        def done(m):
            over("Спасение остановлено" if m["stopped"] else "Спасение закончено")
            view.result(m)

        def begin(resume=False):
            window.start("Спасается диск {}".format(disk["path"]))
            helper.request("rescue", view.tick, done, failed, path=disk["path"], dest=path, retries=self.retries.currentData(), resume=resume)

        window.release(helper, disk, [], path, begin)


class RescueMap(QWidget):
    """Карта диска: клетка за клеткой слева направо и сверху вниз."""
    kinds = (("+", "#3a9d4a", "прочитано"), ("~", "#a5d6a7", "прочитано частично"), ("?", "#c8c8c8", "ещё не читалось"),
             ("/", "#f5a623", "сбойное место, отложено"), ("-", "#d0312d", "не читается"))

    def __init__(self):
        super().__init__()
        self.cells, self.at = "", -1
        self.colors = {k: QtGui.QColor(c) for k, c, _ in self.kinds}
        self.setMinimumSize(560, 220)

    def show_map(self, cells, at):
        self.cells, self.at = cells or self.cells, at
        self.update()

    def paintEvent(self, event):
        p = QtGui.QPainter(self)
        n = len(self.cells)
        if not n:
            return
        side = max(int((self.width() * self.height() / n) ** 0.5), 4)
        while side > 4 and (self.width() // side) * (self.height() // side) < n:
            side -= 1
        across = max(self.width() // side, 1)
        for i, c in enumerate(self.cells):
            p.fillRect(i % across * side, i // across * side, side - 1, side - 1, self.colors[c])
        if 0 <= self.at < n:             # где диск читается сейчас
            p.setPen(QtGui.QPen(QtGui.QColor("#1a1a1a"), 2))
            p.drawRect(self.at % across * side, self.at // across * side, side - 1, side - 1)


class RescueView(QDialog):
    """Ход спасения: карта, проход, счётчики."""
    phases = {"copying": "Чтение того, что читается легко", "trimming": "Уточнение границ сбойных мест",
              "scraping": "Чтение сбойных мест по секторам", "retrying": "Повторное чтение сбойных мест"}

    def __init__(self, window, helper, disk, path):
        super().__init__(window)
        self.window, self.helper, self.path, self.running = window, helper, path, True
        self.setWindowTitle("Спасение диска " + disk_title(disk))
        self.map = RescueMap()
        self.phase, self.count = QLabel("Начинается…"), QLabel()
        self.count.setTextFormat(Qt.PlainText)
        self.count.setWordWrap(True)
        legend = QLabel("   ".join('<span style="color:{}">&#9632;</span> {}'.format(c, t) for _, c, t in RescueMap.kinds))
        self.button = QPushButton("Остановить")
        self.button.clicked.connect(lambda: self.press())
        lay = QVBoxLayout(self)
        lay.addWidget(self.phase)
        lay.addWidget(self.map, 1)
        lay.addWidget(legend)
        lay.addWidget(self.count)
        lay.addWidget(self.button, 0, Qt.AlignRight)
        self.resize(780, 480)

    def event_text(self, m):
        text = self.phases.get(m["phase"], "Начинается")
        if m["pass"]:
            text += ", {} {}".format("повтор" if m["phase"] == "retrying" else "проход", m["pass"])
        return text + (", от конца к началу" if m["back"] else ", от начала к концу") if m["phase"] else text

    def tick(self, m):
        if m["ev"] != "rescue":
            self.window.on_event(m)
            return
        if not self.isVisible():
            self.open()
        size = max(m["size"], 1)
        good = m.get("good", 0)
        self.phase.setText(self.event_text(m))
        self.map.show_map(m.get("cells"), m.get("pos", 0) * len(m.get("cells") or self.map.cells) // size)
        self.count.setText("Прочитано {} из {} ({} %), сейчас {}/с\nСбойные места: отложено {}, не читается {}".format(
            human(good), human(size), percent(good, size), human(m.get("rate", 0)), human(m.get("trim", 0) + m.get("scrape", 0)),
            human(m.get("bad", 0))))
        self.window.status.setText("Спасение диска: {} %".format(percent(good, size)))

    def result(self, m):
        self.running = False
        self.map.show_map(m["cells"], -1)
        self.phase.setText("Спасение остановлено" if m["stopped"] else "Диск перестал отвечать" if m["why"] else "Спасение закончено")
        text = "Прочитано {} из {} ({} %).".format(human(m["good"]), human(m["size"]), percent(m["good"], m["size"]))
        if m["bad"]:
            text += " Не читается {}, в образе там нули.".format(human(m["bad"]))
        rest = m["later"] + m["untried"]
        if rest or m["stopped"] or m["why"]:
            text += "\nНе дочитано {}. Чтобы продолжить, выберите тот же диск и тот же файл.".format(human(rest))
        if m["why"]:
            text += "\nddrescue: " + m["why"][-300:]
        text += ("\nОбраз: {}\nКарта: {}\nОбраз можно записать на исправный диск («Копировать диск на диск»), снять в .tib или запустить "
                 "(«Виртуализация»): там источником выберите файл образа.").format(self.path, m["map"])
        self.count.setText(text)
        self.button.setText("Закрыть")
        self.button.setEnabled(True)
        if not self.isVisible():
            self.open()

    def press(self):
        if not self.running:
            self.accept()
            return
        self.helper.cancel()
        self.button.setEnabled(False)
        self.phase.setText("Останавливается, карта сохраняется…")

    def reject(self):                    # Esc и крестик не прячут работающее спасение
        if self.running:
            self.press()
        else:
            super().reject()


def percent(part, whole):
    """Проценты с округлением вниз: 100 только когда прочитано всё."""
    return QLocale().toString(part * 10000 // max(whole, 1) / 100, "f", 2)


def confirm_write(window, disk, what):
    box = QMessageBox(QMessageBox.Warning, "Запись на диск",
                      "Все данные на этом диске будут уничтожены:\n\n{}\nмодель: {}\nразмер: {}\nсерийный номер: {}\n\n"
                      "{}\n\nЭто нельзя отменить. Записать?".format(
                          disk["path"], disk["model"] or "неизвестна", human(disk["size"]), disk["serial"] or "неизвестен", what),
                      QMessageBox.Yes | QMessageBox.No, window)
    box.setTextFormat(Qt.PlainText)
    box.setDefaultButton(QMessageBox.No)
    box.button(QMessageBox.Yes).setText("Уничтожить данные и записать")
    box.button(QMessageBox.No).setText("Отмена")
    if run(box) == QMessageBox.Yes:
        return True
    window.finish("Отменено, на диск ничего не записано")
    return False


def write_to(window, helper, target, op, result, **args):
    """Запрос, который пишет на диск, и рассказ о его итоге."""
    window.helper_now, window.writing = helper, False

    def event(m):
        window.writing = window.writing or m["ev"] == "progress"
        window.on_event(m)

    def over():
        helper.close()
        window.helper_now = None
        wrote, window.writing = window.writing, False
        return wrote

    def failed(m):
        wrote = over()
        window.on_error(m)
        if wrote:
            window.message(QMessageBox.Warning, "Запись не закончена, диск {} сейчас непригоден для загрузки. "
                           "Повторите запись.".format(target["path"]))

    def done(m):
        over()
        text = "{}: {} ({}).".format(result, target["path"], target["model"])
        if m["bad"]:
            text += "\n\nНа исходном диске есть нечитаемые места, секторов: {}. Вместо них записаны нули.".format(m["bad"])
        if m["missing"]:
            text += "\n\nЭтих разделов в архиве не было, они пустые: {}.".format(", ".join(map(str, m["missing"])))
        if m["notes"]:
            text += "\n\n" + "\n".join(m["notes"])
        text += "\n\nНе загружайте компьютер сразу с двумя одинаковыми дисками: исходный или новый отключите."
        window.finish(result)
        window.message(QMessageBox.Warning if m["bad"] else QMessageBox.Information, text, window.problems)

    window.start("Записывается {}".format(target["path"]))
    helper.request(op, event, done, failed, dest=target["path"], confirm="{}|{}".format(target["model"], target["size"]), **args)


def run(dialog):
    """exec в PyQt5 для Python 3.5 называется exec_."""
    return dialog.exec() if hasattr(dialog, "exec") else dialog.exec_()


def main():
    if "--version" in sys.argv[1:]:
        print("acronis", VERSION)
        return 0
    if "-h" in sys.argv[1:] or "--help" in sys.argv[1:]:
        print("Запуск: acronis [АРХИВ.tib | АРХИВ.tibx]\nacronis --live: на весь экран, без рабочего стола (загрузка с "
              "ISO)\nБез окна: untib info|list|extract|rebuild|verify, см. untib -h")
        return 0
    app = QApplication(sys.argv)
    app.setApplicationName("acronis")
    app.setDesktopFileName("acronis")
    QLocale.setDefault(QLocale(QLocale.Russian, QLocale.Russia))
    window = Window("--live" in sys.argv[1:])
    window.showMaximized() if window.live else window.show()
    files = [a for a in app.arguments()[1:] if a != "--live"]
    if files:
        QTimer.singleShot(0, lambda: window.open_archive(files[0]))
    return run(app)


if __name__ == "__main__":
    sys.exit(main())
