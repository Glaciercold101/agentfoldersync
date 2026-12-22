package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLiveEvents(t *testing.T) {
	dataDir = t.TempDir()
	a, b := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(a, "x.txt"), []byte("1"), 0o644)
	r := &RS{Rel: Rel{ID: "t", Name: "t", A: a, B: b, Mode: "two-mirror"}}
	r.dirty = [2]map[string]bool{{}, {}}
	r.side = [2]map[string]Meta{{}, {}}
	r.man = map[string]ManE{}
	r.fullScan("test")
	count := func(ev string) (n int) {
		jMu.Lock()
		defer jMu.Unlock()
		for _, e := range jRing {
			if e.Ev == ev {
				n++
			}
		}
		return
	}
	// create
	os.WriteFile(filepath.Join(a, "new.txt"), []byte("n"), 0o644)
	r.onEvent(0, "new.txt")
	time.Sleep(1500 * time.Millisecond)
	if _, ok := r.side[0]["new.txt"]; !ok || count("created") != 1 {
		t.Fatalf("create not tracked: %v created=%d", r.side[0], count("created"))
	}
	// modify
	os.WriteFile(filepath.Join(a, "x.txt"), []byte("changed!"), 0o644)
	r.onEvent(0, "x.txt")
	time.Sleep(1500 * time.Millisecond)
	if r.side[0]["x.txt"].S != 8 || count("modified") != 1 {
		t.Fatalf("modify not tracked: %v modified=%d", r.side[0]["x.txt"], count("modified"))
	}
	// new folder with file inside
	os.MkdirAll(filepath.Join(a, "d", "e"), 0o755)
	os.WriteFile(filepath.Join(a, "d", "e", "f.txt"), []byte("f"), 0o644)
	r.onEvent(0, "d")
	time.Sleep(3500 * time.Millisecond)
	if _, ok := r.side[0]["d/e/f.txt"]; !ok {
		t.Fatalf("folder contents not tracked: %v", r.side[0])
	}
	// delete
	os.Remove(filepath.Join(a, "new.txt"))
	r.onEvent(0, "new.txt")
	time.Sleep(1500 * time.Millisecond)
	if _, ok := r.side[0]["new.txt"]; ok || count("deleted") != 1 {
		t.Fatalf("delete not tracked")
	}
	acts := r.snapshot(false)["actions"].([]Action)
	t.Logf("%d actions after changes", len(acts))
}
