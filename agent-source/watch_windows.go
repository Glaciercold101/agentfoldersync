//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const isWindows = true

var procRDC = syscall.NewLazyDLL("kernel32.dll").NewProc("ReadDirectoryChangesW")

const (
	fileListDirectory = 0x0001
	notifyFilter      = 0x01 | 0x02 | 0x08 | 0x10 | 0x40 // file name, dir name, size, last write, creation
)

// startWatch watches a folder tree with ReadDirectoryChangesW. Lost events or errors call overflow().
func startWatch(root string, on func(rel string), overflow func(), health func(ok bool, msg string)) func() {
	var mu sync.Mutex
	stopped := false
	var h syscall.Handle = syscall.InvalidHandle
	open := func() bool {
		p, err := syscall.UTF16PtrFromString(root)
		if err != nil {
			return false
		}
		nh, err := syscall.CreateFile(p, fileListDirectory, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
			nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			health(false, "cannot open folder for watching: "+err.Error())
			return false
		}
		health(true, "")
		mu.Lock()
		h = nh
		mu.Unlock()
		return true
	}
	go func() {
		buf := make([]byte, 64*1024)
		for {
			mu.Lock()
			s := stopped
			mu.Unlock()
			if s {
				return
			}
			if h == syscall.InvalidHandle && !open() {
				overflow()
				time.Sleep(10 * time.Second)
				continue
			}
			var n uint32
			r, _, _ := procRDC.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 1, notifyFilter,
				uintptr(unsafe.Pointer(&n)), 0, 0)
			mu.Lock()
			s = stopped
			mu.Unlock()
			if s {
				return
			}
			if r == 0 { // handle lost (drive removed, share dropped)
				syscall.CloseHandle(h)
				h = syscall.InvalidHandle
				health(false, "watch handle lost, reconnecting")
				overflow()
				time.Sleep(5 * time.Second)
				continue
			}
			if n == 0 { // buffer overflow: events were dropped
				overflow()
				continue
			}
			off := uint32(0)
			for {
				next := *(*uint32)(unsafe.Pointer(&buf[off]))
				nameLen := *(*uint32)(unsafe.Pointer(&buf[off+8]))
				if nameLen > 0 {
					u := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[off+12])), nameLen/2)
					on(filepath.ToSlash(syscall.UTF16ToString(u)))
				}
				if next == 0 {
					break
				}
				off += next
			}
		}
	}()
	return func() {
		mu.Lock()
		stopped = true
		if h != syscall.InvalidHandle {
			syscall.CloseHandle(h)
		}
		mu.Unlock()
	}
}

func hide(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return c
}
func openBrowser(u string) { hide(exec.Command("rundll32", "url.dll,FileProtocolHandler", u)).Start() }

const runKey = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`

func startupGet() bool {
	return hide(exec.Command("reg", "query", runKey, "/v", "FolderSyncAgent")).Run() == nil
}
func startupSet(on bool, exe string) error {
	if on {
		return hide(exec.Command("reg", "add", runKey, "/v", "FolderSyncAgent", "/t", "REG_SZ", "/d", `"`+exe+`" --web-origin "`+webOrigin+`" --background`, "/f")).Run()
	}
	hide(exec.Command("reg", "delete", runKey, "/v", "FolderSyncAgent", "/f")).Run()
	return nil
}
func drives() []string {
	var out []string
	for c := 'A'; c <= 'Z'; c++ {
		d := string(c) + `:\`
		if _, err := os.Stat(d); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// openApp shows the UI in a clean app-style window (no tabs or address bar), using Chrome or Edge,
// and falls back to the default browser.
func openApp(u string, plain bool) {
	if !plain {
		var list []string
		for _, rel := range []string{`Google\Chrome\Application\chrome.exe`, `Microsoft\Edge\Application\msedge.exe`} {
			for _, env := range []string{"LOCALAPPDATA", "ProgramFiles", "ProgramFiles(x86)"} {
				if b := os.Getenv(env); b != "" {
					list = append(list, filepath.Join(b, rel))
				}
			}
		}
		for _, p := range list {
			if _, err := os.Stat(p); err == nil {
				if exec.Command(p, "--app="+u, "--window-size=1320,900").Start() == nil {
					return
				}
			}
		}
	}
	openBrowser(u)
}
