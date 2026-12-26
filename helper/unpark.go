package main

// Драйверы прежнего процессора и видеомоста (intelppm, agp440) в машине
// VirtualBox не нужны и могут остановить загрузку Windows 2000, XP и 2003.
// Виртуализация их выключает и запоминает прежнее значение Start, запись на
// настоящий диск возвращает его.

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/atdt/untib/internal/tibw"
)

const (
	parkedName = "AcronisStart" // прежний Start, лежит рядом с ним
	parkedNone = ^uint32(0)     // уже возвращён
	disabled   = 4
)

// Второе число: Start из состава Windows, шина: где искать устройство.
var parked = []struct {
	name  string
	start uint32
	bus   string
}{{"intelppm", 1, "ACPI"}, {"agp440", 0, "PCI"}}

// park выключает драйверы. Вызывается до других правок набора.
func park(h *hive, services uint32) error {
	old := parkedBy04(h, services)
	for _, d := range parked {
		k, ok, err := h.key(services, d.name)
		if err != nil {
			return err
		} else if !ok {
			continue
		}
		start, ok := h.dword(k, "Start")
		if !ok {
			continue
		}
		before, marked := h.dword(k, parkedName)
		if start == disabled && (marked && before < disabled || !marked && old) {
			continue // копия с копии: прежнее значение уже записано или его придётся угадывать
		}
		if err := errors.Join(h.set(k, parkedName, start), h.set(k, "Start", uint32(disabled))); err != nil {
			return err
		}
	}
	return nil
}

// unpark включает то, что выключила виртуализация, и возвращает имена.
func unpark(h *hive, set, services uint32) (names []string, err error) {
	old := parkedBy04(h, services)
	for _, d := range parked {
		k, ok, err := h.key(services, d.name)
		if err != nil {
			return names, err
		} else if !ok {
			continue
		}
		if start, ok := h.dword(k, "Start"); !ok || start != disabled {
			continue // выключенным не остался, значит, его уже меняли в самой Windows
		}
		before, marked := h.dword(k, parkedName)
		if !marked && old {
			// Версия 0.4 прежнее значение не записывала. Драйвер включается, если
			// Windows ставила его для своего устройства.
			if ok, err := serves(h, set, d.bus, d.name); err != nil {
				return names, err
			} else if ok {
				before, marked = d.start, true
			}
		}
		if !marked || before >= disabled {
			continue // был выключен и до виртуализации
		}
		if err := errors.Join(h.set(k, "Start", before), h.set(k, parkedName, parkedNone)); err != nil {
			return names, err
		}
		names = append(names, d.name)
	}
	return names, nil
}

// parkedBy04 узнаёт набор, который готовила версия 0.4: три драйвера IDE
// записаны в точности так, как их пишет oldSet.
func parkedBy04(h *hive, services uint32) bool {
	for _, s := range ideServices {
		k, ok, err := h.key(services, s.name)
		if err != nil || !ok {
			return false
		}
		start, ok := h.dword(k, "Start")
		tag, _ := h.dword(k, "Tag")
		if !ok || start != 0 || tag != s.tag || h.text(k, "ImagePath") != ideImage(s) || h.text(k, "Group") != s.group {
			return false
		}
	}
	return true
}

func ideImage(s service) string { return `System32\DRIVERS\` + strings.ToLower(s.name) + ".sys" }

// serves: у какого-нибудь устройства на шине bus драйвер name.
func serves(h *hive, set uint32, bus, name string) (bool, error) {
	k, ok, err := h.key(set, "Enum", bus)
	if err != nil || !ok {
		return false, err
	}
	devices, err := h.subkeys(k)
	if err != nil {
		return false, err
	}
	for _, d := range devices {
		instances, err := h.subkeys(d)
		if err != nil {
			return false, err
		}
		for _, i := range instances {
			if strings.EqualFold(h.text(i, "Service"), name) {
				return true, nil
			}
		}
	}
	return false, nil
}

// awake ищет на записанном диске to Windows 2000, XP и 2003 после
// виртуализации и возвращает её драйверы. Запись диска уже удалась, поэтому
// неудача здесь только попадает в итог.
func awake(to tibw.Target, from *origin) (notes []string) {
	if os.Geteuid() != 0 {
		return nil // без root тома не подключаются, а диск не записать
	}
	for _, p := range from.table.Parts {
		if !from.present(p.First) || p.FS != "ntfs" && !strings.HasPrefix(p.FS, "fat") {
			continue
		}
		title, names := "", []string{}
		look := func(dir string, save bool) error {
			w := windowsDir(dir)
			if w == "" {
				return nil
			}
			g := guest{}
			if err := g.windows(w); err != nil || g.nt >= 6 {
				return err
			}
			title, names = g.title, nil
			h, path, err := readHive(w, "system")
			if err != nil {
				return err
			}
			if err := eachSet(h, func(set, services uint32) error {
				n, err := unpark(h, set, services)
				for _, x := range n {
					if !strings.Contains(strings.Join(names, " "), x) {
						names = append(names, x)
					}
				}
				return err
			}); err != nil || !save || len(names) == 0 {
				return err
			}
			return h.save(path)
		}
		err := volume(to, p, false, "", func(dir string) error { return look(dir, false) })
		if err != nil {
			notes = append(notes, fmt.Sprintf("Раздел %d: не проверено, выключены ли в Windows драйверы intelppm и agp440 "+
				"(это важно только для Windows 2000, XP и 2003 после «Виртуализации»): %v", p.Num, err))
			continue
		}
		if len(names) == 0 {
			continue
		}
		list := strings.Join(names, " и ")
		// norecover: журнал тома, который не закрыла Windows, не выбрасывается
		if err := volume(to, p, true, "norecover", func(dir string) error { return look(dir, true) }); err != nil {
			notes = append(notes, fmt.Sprintf("%s: %s остались выключены, на загрузку это не влияет. Выключите Windows в машине "+
				"через «Пуск» и повторите запись. Причина: %v", title, list, err))
			continue
		}
		notes = append(notes, title+": снова включены драйверы, которые отключала «Виртуализация»: "+list)
	}
	return notes
}
