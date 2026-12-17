//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package main

import "os"

// tryLockFile без flock (Windows и прочие): замка нет, CLI рядом с сервером не останавливается — как до замка.
// Сервис в проде работает на Linux.
func tryLockFile(string) (*os.File, bool, error) { return nil, false, nil }
