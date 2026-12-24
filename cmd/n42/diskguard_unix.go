//go:build !windows

package main

import (
	"os"
	"syscall"
)

// sameDevice reports whether a and b are on one file system; true if unknown.
func sameDevice(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	if aerr != nil || berr != nil {
		return true
	}
	as, aok := ai.Sys().(*syscall.Stat_t)
	bs, bok := bi.Sys().(*syscall.Stat_t)
	return !aok || !bok || as.Dev == bs.Dev
}
