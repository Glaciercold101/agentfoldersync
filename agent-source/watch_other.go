//go:build !windows

package main

import (
	"errors"
	"os/exec"
)

const isWindows = false

// startWatch (non-Windows test build): no live watcher, the safety scan does the work.
func startWatch(root string, on func(rel string), overflow func(), health func(ok bool, msg string)) func() {
	health(true, "poll mode (test build)")
	return func() {}
}
func openBrowser(u string) { exec.Command("xdg-open", u).Start() }
func startupGet() bool     { return false }
func startupSet(on bool, exe string) error {
	return errors.New("start with Windows is only available on Windows")
}
func drives() []string { return []string{"/"} }

func openApp(u string, plain bool) { openBrowser(u) }
