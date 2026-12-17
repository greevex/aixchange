package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Замок каталога данных. serve держит data/serve.lock всё время работы; команды CLI, которые пишут в репозитории
// хабов в обход сервера (reindex, repack, hub delete, account delete), берут тот же замок на время работы. Блокировка
// хаба у сервера (Service.Lock) — в памяти процесса, CLI её не видит, а этот замок видят оба. flock снимается при
// закрытии файла и при смерти процесса, поэтому брошенных замков не бывает; файл не удаляется.
const serveLockFile = "serve.lock"

// lockBusy — замок держит другой процесс: cmd — его команда ("serve", "reindex"…), pid — номер; пусто — неизвестно.
type lockBusy struct{ cmd, pid string }

func (e *lockBusy) Error() string { return "каталог данных занят" + e.who() }

func (e *lockBusy) who() string {
	if e.pid == "" {
		return ""
	}
	return " (pid " + e.pid + ")"
}

// dataLock — взятый замок; Release снимает его.
type dataLock struct{ f *os.File }

func (l *dataLock) Release() {
	if l != nil && l.f != nil {
		_ = l.f.Close()
	}
}

// lockData берёт замок каталога данных без ожидания и пишет в файл, кто его держит, — для сообщения второму.
// На платформах без flock (lock_other.go) замка нет: всегда успех.
func lockData(data, cmd string) (*dataLock, error) {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(data, serveLockFile)
	f, busy, err := tryLockFile(path)
	if err != nil {
		return nil, fmt.Errorf("замок %s: %w", path, err)
	}
	if busy {
		b := &lockBusy{}
		if raw, err := os.ReadFile(path); err == nil {
			if fs := strings.Fields(string(raw)); len(fs) >= 2 {
				b.cmd, b.pid = fs[0], fs[1]
			}
		}
		return nil, b
	}
	if f != nil {
		_ = f.Truncate(0)
		_, _ = f.WriteAt([]byte(fmt.Sprintf("%s %d\n", cmd, os.Getpid())), 0)
	}
	return &dataLock{f: f}, nil
}

// lockServe — замок для serve: второй сервер на тех же данных не запускается.
func lockServe(data string) (*dataLock, error) {
	l, err := lockData(data, "serve")
	var b *lockBusy
	if errors.As(err, &b) {
		if b.cmd != "" && b.cmd != "serve" {
			return nil, fmt.Errorf("на этих данных идёт aixchange %s%s: дождись её окончания и запусти serve снова", b.cmd, b.who())
		}
		return nil, fmt.Errorf("сервер уже запущен на этих данных%s: второй serve не нужен (sudo systemctl status aixchange)", b.who())
	}
	return l, err
}

// lockCLI — замок для команды CLI, которая пишет в репозитории хабов. Занят сервером — отказ одной строкой
// (код выхода 1): «сервер работает на этих данных: <advice>»; занят другой командой — «дождись её окончания».
func lockCLI(data, cmd, advice string) (*dataLock, error) {
	l, err := lockData(data, cmd)
	var b *lockBusy
	if errors.As(err, &b) {
		if b.cmd != "" && b.cmd != "serve" {
			return nil, fmt.Errorf("на этих данных уже идёт aixchange %s%s: дождись её окончания и повтори", b.cmd, b.who())
		}
		return nil, fmt.Errorf("сервер работает на этих данных%s: %s", b.who(), advice)
	}
	return l, err
}
