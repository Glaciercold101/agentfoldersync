package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var pollMin = 60 * time.Second

const (
	TOL   = 10000 // ms, same tolerance as the classic app
	TRASH = ".foldersync-trash"
)

var alwaysSkip = map[string]bool{"System Volume Information": true, "$RECYCLE.BIN": true, ".Trashes": true, ".Trash": true,
	".Spotlight-V100": true, ".fseventsd": true, "desktop.ini": true, "Thumbs.db": true, ".DS_Store": true}

type Rel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	A        string `json:"a"`
	B        string `json:"b"`
	Mode     string `json:"mode"`
	Excludes string `json:"excludes"`
}
type Meta struct {
	S   int64 `json:"s"`
	M   int64 `json:"m"`
	Dir bool  `json:"d,omitempty"`
}
type ManE struct {
	Dir bool     `json:"dir,omitempty"`
	A   [2]int64 `json:"a"`
	B   [2]int64 `json:"b"`
}
type Op struct {
	T       string `json:"t"`
	Side    int    `json:"side"`
	P       string `json:"p"`
	From    string `json:"from,omitempty"`
	Trashed bool   `json:"tr,omitempty"`
}
type Action struct {
	Type   string `json:"type"`
	Path   string `json:"path"`
	Source string `json:"source,omitempty"`
	Target string `json:"target,omitempty"`
	Kind   string `json:"kind,omitempty"`
	From   string `json:"from,omitempty"`
	Why    string `json:"why,omitempty"`
	Off    bool   `json:"off,omitempty"`
	Choice string `json:"choice,omitempty"`
	Size   int64  `json:"size,omitempty"`
}
type Sel struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Off    bool   `json:"off"`
	Choice string `json:"choice"`
}
type persisted struct {
	Man      map[string]ManE `json:"man"`
	LastRun  []Op            `json:"lastRun"`
	Stamp    string          `json:"stamp"`
	LastSync int64           `json:"lastSync"`
}

// RS is the live state of one folder pair.
type RS struct {
	mu       sync.Mutex
	Rel      Rel
	side     [2]map[string]Meta
	bad      [2]map[string]string
	man      map[string]ManE
	trusted  bool
	scanning bool
	syncing  bool
	note     string
	lastSync int64
	lastRun  []Op
	stamp    string
	stops    []func()
	dirtyMu  sync.Mutex
	dirty    [2]map[string]bool
	timer    *time.Timer
	self     sync.Map // "side|path" -> time.Time
	rescanT  *time.Timer
	report   map[string]any
	ex       []string
	wOK      [2]bool
	wMsg     [2]string
	lastRaw  int64
	lastScan int64
	scanMs   int64
	quitc    chan struct{}
}

func sideName(i int) string {
	if i == 0 {
		return "A"
	}
	return "B"
}
func sideIdx(s string) int {
	if s == "A" {
		return 0
	}
	return 1
}
func (r *RS) root(i int) string {
	if i == 0 {
		return r.Rel.A
	}
	return r.Rel.B
}
func full(root, rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }

func parseEx(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(c rune) bool { return c == '\n' || c == ',' || c == ';' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.TrimSuffix(p, "/"))
		}
	}
	return out
}

// ignored: any segment of the path matches a built-in rule or user glob.
func (r *RS) ignored(rel string) bool {
	segs := strings.Split(rel, "/")
	for _, s := range segs {
		if s == TRASH || alwaysSkip[s] || strings.HasPrefix(s, "~$") || strings.HasSuffix(s, ".fsync-tmp") {
			return true
		}
	}
	for _, p := range r.ex {
		if ok, _ := path.Match(p, rel); ok {
			return true
		}
		for _, s := range segs {
			if ok, _ := path.Match(p, s); ok {
				return true
			}
		}
	}
	return false
}

func (r *RS) scanSide(i int) (map[string]Meta, map[string]string) {
	root := r.root(i)
	m := map[string]Meta{}
	bad := map[string]string{}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if p == root {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if err != nil {
			bad[rel] = err.Error()
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if r.ignored(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, e := d.Info()
		if e != nil {
			bad[rel] = e.Error()
			return nil
		}
		m[rel] = Meta{S: info.Size(), M: info.ModTime().UnixMilli(), Dir: d.IsDir()}
		return nil
	})
	return m, bad
}

func (r *RS) fullScan(reason string) {
	quiet := reason == "safety poll"
	r.mu.Lock()
	if r.scanning || r.syncing {
		r.mu.Unlock()
		return
	}
	if !quiet {
		r.scanning = true
		r.note = reason
	}
	r.mu.Unlock()
	if !quiet {
		hub.status(r.Rel.ID)
	}
	t0 := time.Now()
	var res [2]map[string]Meta
	var bad [2]map[string]string
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); res[i], bad[i] = r.scanSide(i) }(i)
	}
	wg.Wait()
	r.mu.Lock()
	if quiet && r.syncing {
		r.mu.Unlock()
		return
	}
	// anything the live watcher did not already know about is reported as found by the scan
	var diffs []Ev
	if r.lastScan != 0 {
		for i := 0; i < 2; i++ {
			for p, m := range res[i] {
				o, ok := r.side[i][p]
				if !ok {
					diffs = append(diffs, Ev{Side: sideName(i), Ev: "created", Path: p})
				} else if o != m && !m.Dir {
					diffs = append(diffs, Ev{Side: sideName(i), Ev: "modified", Path: p})
				}
			}
			for p := range r.side[i] {
				if _, ok := res[i][p]; !ok {
					diffs = append(diffs, Ev{Side: sideName(i), Ev: "deleted", Path: p})
				}
			}
		}
	}
	first := r.lastScan == 0
	r.side, r.bad = res, bad
	r.scanning, r.trusted, r.note = false, true, ""
	r.lastScan = time.Now().UnixMilli()
	r.scanMs = time.Since(t0).Milliseconds()
	n := len(res[0]) + len(res[1])
	r.mu.Unlock()
	for k, d := range diffs {
		if k == 100 {
			journal(r.Rel.ID, "agent", "scan found more changes", fmt.Sprintf("%d not listed", len(diffs)-100))
			break
		}
		journal(r.Rel.ID, d.Side, d.Ev, d.Path+"  (found by scan)")
	}
	if !quiet || len(diffs) > 0 {
		if first || !quiet {
			journal(r.Rel.ID, "agent", "scan complete", fmt.Sprintf("%d items", n))
		}
		hub.status(r.Rel.ID)
	}
}

// ---------- planning (port of planActions from the classic app) ----------
func changed(f Meta, rec [2]int64) bool {
	return rec[1] == 0 || f.S != rec[0] || abs64(f.M-rec[1]) > TOL
}
func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}
func (r *RS) sameContent(rel string, a, b Meta) bool {
	if a.S != b.S {
		return false
	}
	fa, e1 := os.Open(full(r.Rel.A, rel))
	fb, e2 := os.Open(full(r.Rel.B, rel))
	if e1 != nil || e2 != nil {
		if fa != nil {
			fa.Close()
		}
		if fb != nil {
			fb.Close()
		}
		return false
	}
	defer fa.Close()
	defer fb.Close()
	ra, rb := bufio.NewReaderSize(fa, 1<<20), bufio.NewReaderSize(fb, 1<<20)
	ba, bb := make([]byte, 1<<16), make([]byte, 1<<16)
	for {
		n1, e1 := io.ReadFull(ra, ba)
		n2, e2 := io.ReadFull(rb, bb)
		if n1 != n2 || !bytes.Equal(ba[:n1], bb[:n2]) {
			return false
		}
		if e1 != nil || e2 != nil {
			return e1 == e2 || (e1 != nil && e2 != nil)
		}
	}
}

// plan must be called with r.mu held.
func (r *RS) plan() (acts []Action, skip int, adopted int) {
	mode := r.Rel.Mode
	oneWay, mirror := strings.HasPrefix(mode, "one"), strings.HasSuffix(mode, "mirror")
	src := 0
	if strings.HasPrefix(mode, "one-b-a") {
		src = 1
	}
	dst := 1 - src
	M := r.side
	mk := func(a Action) { acts = append(acts, a) }
	bad := map[string]bool{}
	for i := 0; i < 2; i++ {
		for p, why := range r.bad[i] {
			bad[p] = true
			mk(Action{Type: "SKIP", Path: p, Off: true, Why: "Unreadable on " + sideName(i) + ": " + why})
		}
	}
	blocked := func(p string) bool {
		s := ""
		for _, q := range strings.Split(p, "/") {
			if s != "" {
				s += "/"
			}
			s += q
			if bad[s] {
				return true
			}
		}
		return false
	}
	fileState := func(p string, a, b Meta) (string, string) {
		m, has := r.man[p]
		if has && !m.Dir {
			ac, bc := changed(a, m.A), changed(b, m.B)
			switch {
			case !ac && !bc:
				return "same", ""
			case ac && !bc:
				return "A", "A changed since last sync"
			case bc && !ac:
				return "B", "B changed since last sync"
			}
		} else if a.S == b.S && abs64(a.M-b.M) <= TOL {
			return "same", ""
		}
		if r.sameContent(p, a, b) {
			r.man[p] = ManE{A: [2]int64{a.S, a.M}, B: [2]int64{b.S, b.M}}
			adopted++
			return "same", ""
		}
		if has && !m.Dir {
			return "both", "Both changed since last sync"
		}
		if a.M >= b.M {
			return "A", "No sync history: A is newer"
		}
		return "B", "No sync history: B is newer"
	}
	set := map[string]bool{}
	for p := range M[0] {
		set[p] = true
	}
	for p := range M[1] {
		set[p] = true
	}
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if blocked(p) {
			continue
		}
		a, hasA := M[0][p]
		b, hasB := M[1][p]
		if hasA && hasB && a.Dir != b.Dir {
			mk(Action{Type: "SKIP", Path: p, Off: true, Why: "File/folder type mismatch, resolve manually"})
			continue
		}
		kind := func(m Meta) string {
			if m.Dir {
				return "directory"
			}
			return "file"
		}
		if oneWay {
			s, hs := M[src][p]
			d, hd := M[dst][p]
			if !hs {
				if mirror && hd {
					mk(Action{Type: "DELETE", Path: p, Target: sideName(dst), Kind: kind(d), Why: "Not in " + sideName(src) + " (mirror)"})
				}
				continue
			}
			if s.Dir {
				if hd {
					skip++
				} else {
					mk(Action{Type: "MKDIR", Path: p, Target: sideName(dst), Why: "Folder missing"})
				}
				continue
			}
			if !hd {
				mk(Action{Type: "COPY", Path: p, Source: sideName(src), Target: sideName(dst), Size: s.S, Why: "Missing in " + sideName(dst)})
				continue
			}
			st, why := fileState(p, a, b)
			if st == "same" {
				skip++
				continue
			}
			if st != sideName(dst) || mirror {
				w := why
				if st == sideName(dst) {
					w = sideName(dst) + " differs, mirror restores source"
				} else if st == "both" {
					w = "Both changed, source wins"
				}
				mk(Action{Type: "UPDATE", Path: p, Source: sideName(src), Target: sideName(dst), Size: s.S, Why: w})
			} else {
				skip++
			}
			continue
		}
		// two-way
		if (hasA && a.Dir) || (hasB && b.Dir) {
			if hasA && hasB {
				r.man[p] = ManE{Dir: true}
				skip++
				continue
			}
			only, other := "A", "B"
			if !hasA {
				only, other = "B", "A"
			}
			if mode == "two-mirror" && r.man[p].Dir {
				mk(Action{Type: "DELETE", Path: p, Target: only, Kind: "directory", Why: "Removed from " + other + " since last sync"})
			} else {
				mk(Action{Type: "MKDIR", Path: p, Target: other, Why: "Folder missing"})
			}
			continue
		}
		if !hasA || !hasB {
			only, other, f, oi := "A", "B", a, 0
			if !hasA {
				only, other, f, oi = "B", "A", b, 1
			}
			rec, hasRec := r.man[p]
			recSide := rec.A
			if oi == 1 {
				recSide = rec.B
			}
			if mode == "two-mirror" && hasRec && !rec.Dir && !changed(f, recSide) {
				mk(Action{Type: "DELETE", Path: p, Target: only, Kind: "file", Why: "Deleted from " + other + " since last sync"})
			} else {
				why := "New in " + only
				if mode == "two-mirror" && hasRec {
					why = "Edited after deletion elsewhere, kept"
				}
				mk(Action{Type: "COPY", Path: p, Source: only, Target: other, Size: f.S, Why: why})
			}
			continue
		}
		st, why := fileState(p, a, b)
		switch st {
		case "same":
			skip++
		case "both":
			mk(Action{Type: "CONFLICT", Path: p, Choice: "skip", Size: a.S, Why: why})
		default:
			t := "B"
			if st == "B" {
				t = "A"
			}
			sz := a.S
			if st == "B" {
				sz = b.S
			}
			mk(Action{Type: "UPDATE", Path: p, Source: st, Target: t, Size: sz, Why: why})
		}
	}
	// rename / move detection: COPY into T paired with DELETE from T of the same unchanged file
	bySize := map[int64][]int{}
	for k, d := range acts {
		if d.Type == "DELETE" && d.Kind == "file" {
			if f, ok := M[sideIdx(d.Target)][d.Path]; ok && f.S > 0 {
				bySize[f.S] = append(bySize[f.S], k)
			}
		}
	}
	drop := map[int]bool{}
	var moves []Action
	base := func(q string) string { return q[strings.LastIndex(q, "/")+1:] }
	for k, cp := range acts {
		if cp.Type != "COPY" {
			continue
		}
		sm, ok := M[sideIdx(cp.Source)][cp.Path]
		if !ok || sm.S == 0 {
			continue
		}
		pick := -1
		for _, di := range bySize[sm.S] {
			d := acts[di]
			if d.Target != cp.Target || drop[di] {
				continue
			}
			f := M[sideIdx(d.Target)][d.Path]
			rec, has := r.man[d.Path]
			ref := rec.A
			if cp.Source == "B" {
				ref = rec.B
			}
			okm := false
			if has && ref[1] != 0 {
				okm = ref[0] == sm.S && abs64(ref[1]-sm.M) <= TOL
			} else {
				okm = abs64(f.M-sm.M) <= TOL
			}
			if !okm {
				continue
			}
			if pick < 0 || base(d.Path) == base(cp.Path) {
				pick = di
			}
		}
		if pick >= 0 {
			drop[pick], drop[k] = true, true
			moves = append(moves, Action{Type: "MOVE", Path: cp.Path, From: acts[pick].Path, Target: cp.Target, Source: cp.Source, Size: sm.S, Why: "Renamed/moved from " + acts[pick].Path})
		}
	}
	if len(drop) > 0 {
		var kept []Action
		for k, a := range acts {
			if !drop[k] {
				kept = append(kept, a)
			}
		}
		acts = append(kept, moves...)
	}
	return
}

type Counts map[string]int

func (r *RS) snapshot(all bool) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	acts, skip, adopted := r.plan()
	if acts == nil {
		acts = []Action{}
	}
	if adopted > 0 {
		go r.save()
	}
	cnt := Counts{"COPY": 0, "UPDATE": 0, "DELETE": 0, "MOVE": 0, "MKDIR": 0, "CONFLICT": 0, "SKIP": 0}
	touched := map[string]bool{}
	for _, a := range acts {
		cnt[a.Type]++
		touched[a.Path] = true
	}
	out := map[string]any{"rel": r.Rel, "trusted": r.trusted, "scanning": r.scanning, "syncing": r.syncing, "note": r.note,
		"items": []int{len(r.side[0]), len(r.side[1])}, "actions": acts, "counts": cnt, "inSync": skip,
		"lastSync": r.lastSync, "canUndo": len(r.lastRun) > 0,
		"watch": []map[string]any{{"ok": r.wOK[0], "msg": r.wMsg[0]}, {"ok": r.wOK[1], "msg": r.wMsg[1]}}, "lastRaw": r.lastRaw, "scanMs": r.scanMs, "lastScan": r.lastScan, "report": r.report}
	if all {
		var files [][]any
		for p, m := range r.side[0] {
			if _, ok := r.side[1][p]; ok && !m.Dir && !touched[p] {
				files = append(files, []any{p, m.S})
			}
		}
		sort.Slice(files, func(i, j int) bool { return files[i][0].(string) < files[j][0].(string) })
		if len(files) > 5000 {
			files = files[:5000]
			out["truncated"] = true
		}
		out["files"] = files
	}
	return out
}

// ---------- persistence ----------
func (r *RS) stateFile() string { return filepath.Join(dataDir, "state-"+r.Rel.ID+".json") }
func (r *RS) save() {
	r.mu.Lock()
	p := persisted{Man: r.man, LastRun: r.lastRun, Stamp: r.stamp, LastSync: r.lastSync}
	b, _ := json.Marshal(p)
	r.mu.Unlock()
	os.WriteFile(r.stateFile(), b, 0o644)
}
func (r *RS) load() {
	r.man = map[string]ManE{}
	b, err := os.ReadFile(r.stateFile())
	if err != nil {
		return
	}
	var p persisted
	if json.Unmarshal(b, &p) == nil && p.Man != nil {
		r.man, r.lastRun, r.stamp, r.lastSync = p.Man, p.LastRun, p.Stamp, p.LastSync
	}
}

// ---------- file operations ----------
func (r *RS) quiet(i int, p string) {
	r.self.Store(fmt.Sprintf("%d|%s", i, p), time.Now().Add(5*time.Second))
}

func trashMove(root, rel, stamp string) error {
	src := full(root, rel)
	dst := filepath.Join(root, TRASH, stamp, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	if err := copyRaw(src, dst, nil); err != nil {
		return err
	}
	return os.Remove(src)
}

func copyRaw(src, dst string, mt *time.Time) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, _ := in.Stat()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && st != nil && n != st.Size() {
		err = fmt.Errorf("size mismatch after copy")
	}
	if err == nil {
		t := time.Now()
		if mt != nil {
			t = *mt
		} else if st != nil {
			t = st.ModTime()
		}
		os.Chtimes(dst, t, t)
	}
	return err
}

// copyFile copies to a temp file, preserves mtime, trashes any existing target, then renames into place.
func (r *RS) copyFile(from, to int, rel, destRel, stamp string) (existed bool, meta Meta, err error) {
	sp := full(r.root(from), rel)
	dp := full(r.root(to), destRel)
	si, err := os.Stat(sp)
	if err != nil {
		return false, meta, err
	}
	mt := si.ModTime()
	if err = os.MkdirAll(filepath.Dir(dp), 0o755); err != nil {
		return
	}
	tmp := dp + ".fsync-tmp"
	r.quiet(to, destRel)
	r.quiet(to, destRel+".fsync-tmp")
	for try := 0; try < 3; try++ {
		if err = copyRaw(sp, tmp, &mt); err == nil {
			break
		}
		time.Sleep(600 * time.Millisecond)
	}
	if err != nil {
		os.Remove(tmp)
		return
	}
	if _, e := os.Lstat(dp); e == nil {
		existed = true
		if err = trashMove(r.root(to), destRel, stamp); err != nil {
			os.Remove(tmp)
			return
		}
	}
	if err = os.Rename(tmp, dp); err != nil {
		os.Remove(tmp)
		return
	}
	fi, e := os.Stat(dp)
	if e != nil {
		return existed, meta, e
	}
	return existed, Meta{S: fi.Size(), M: fi.ModTime().UnixMilli()}, nil
}

type SyncResult struct {
	Done    int      `json:"done"`
	Failed  []string `json:"failed"`
	Skipped int      `json:"skipped"`
}

func depth(p string) int { return strings.Count(p, "/") }

func (r *RS) runSync(sel []Sel) SyncResult {
	res := SyncResult{Failed: []string{}}
	r.mu.Lock()
	if r.syncing || r.scanning || !r.trusted {
		r.mu.Unlock()
		res.Failed = append(res.Failed, "Not ready: agent is scanning or the journal is not trusted. Verify first.")
		return res
	}
	r.syncing = true
	acts, _, _ := r.plan()
	r.mu.Unlock()
	hub.status(r.Rel.ID)
	defer func() { r.mu.Lock(); r.syncing = false; r.mu.Unlock(); hub.status(r.Rel.ID) }()

	byKey := map[string]Sel{}
	for _, s := range sel {
		byKey[s.Type+"|"+s.Path] = s
	}
	var todo []Action
	for _, a := range acts {
		s, ok := byKey[a.Type+"|"+a.Path]
		if !ok || s.Off || a.Type == "SKIP" || (a.Type == "CONFLICT" && (s.Choice == "" || s.Choice == "skip")) {
			res.Skipped++
			continue
		}
		a.Choice = s.Choice
		todo = append(todo, a)
	}
	rank := func(a Action) int {
		switch a.Type {
		case "MKDIR":
			return 0
		case "MOVE":
			return 1
		case "DELETE":
			if a.Kind == "directory" {
				return 4
			}
			return 3
		}
		return 2
	}
	sort.SliceStable(todo, func(i, j int) bool {
		ri, rj := rank(todo[i]), rank(todo[j])
		if ri != rj {
			return ri < rj
		}
		if ri == 4 {
			return depth(todo[i].Path) > depth(todo[j].Path)
		}
		return depth(todo[i].Path) < depth(todo[j].Path)
	})
	stamp := time.Now().Format("20060102-150405")
	var ops []Op
	fail := func(a Action, err error) { res.Failed = append(res.Failed, a.Type+" "+a.Path+": "+err.Error()) }
	setMeta := func(i int, p string, m Meta) { r.mu.Lock(); r.side[i][p] = m; r.mu.Unlock() }
	for n, a := range todo {
		hub.progress(r.Rel.ID, n+1, len(todo), a.Path)
		switch a.Type {
		case "MKDIR":
			t := sideIdx(a.Target)
			r.quiet(t, a.Path)
			if err := os.MkdirAll(full(r.root(t), a.Path), 0o755); err != nil {
				fail(a, err)
				continue
			}
			setMeta(t, a.Path, Meta{Dir: true})
			r.mu.Lock()
			r.man[a.Path] = ManE{Dir: true}
			r.mu.Unlock()
			ops = append(ops, Op{T: "mkdir", Side: t, P: a.Path})
		case "COPY", "UPDATE":
			f, t := sideIdx(a.Source), sideIdx(a.Target)
			existed, m, err := r.copyFile(f, t, a.Path, a.Path, stamp)
			if err != nil {
				fail(a, err)
				continue
			}
			ops = append(ops, Op{T: "copy", Side: t, P: a.Path, Trashed: existed})
			r.mu.Lock()
			r.side[t][a.Path] = m
			sm := r.side[f][a.Path]
			e := ManE{}
			if f == 0 {
				e.A, e.B = [2]int64{sm.S, sm.M}, [2]int64{m.S, m.M}
			} else {
				e.B, e.A = [2]int64{sm.S, sm.M}, [2]int64{m.S, m.M}
			}
			r.man[a.Path] = e
			r.mu.Unlock()
		case "CONFLICT":
			f, t := 0, 1
			if a.Choice == "B" {
				f, t = 1, 0
			}
			if a.Choice == "both" { // keep B's version next to A's file, then A wins on both sides
				ext := path.Ext(a.Path)
				alt := strings.TrimSuffix(a.Path, ext) + " (B version)" + ext
				if _, m, err := r.copyFile(1, 0, a.Path, alt, stamp); err != nil {
					fail(a, err)
					continue
				} else {
					setMeta(0, alt, m)
					ops = append(ops, Op{T: "copy", Side: 0, P: alt})
				}
				f, t = 0, 1
			}
			existed, m, err := r.copyFile(f, t, a.Path, a.Path, stamp)
			if err != nil {
				fail(a, err)
				continue
			}
			ops = append(ops, Op{T: "copy", Side: t, P: a.Path, Trashed: existed})
			r.mu.Lock()
			r.side[t][a.Path] = m
			sm := r.side[f][a.Path]
			e := ManE{}
			if f == 0 {
				e.A, e.B = [2]int64{sm.S, sm.M}, [2]int64{m.S, m.M}
			} else {
				e.B, e.A = [2]int64{sm.S, sm.M}, [2]int64{m.S, m.M}
			}
			r.man[a.Path] = e
			r.mu.Unlock()
		case "DELETE":
			t := sideIdx(a.Target)
			r.quiet(t, a.Path)
			if a.Kind == "directory" {
				if err := os.Remove(full(r.root(t), a.Path)); err != nil {
					fail(a, err)
					continue
				}
				ops = append(ops, Op{T: "rmdir", Side: t, P: a.Path})
			} else {
				if err := trashMove(r.root(t), a.Path, stamp); err != nil {
					fail(a, err)
					continue
				}
				ops = append(ops, Op{T: "del", Side: t, P: a.Path, Trashed: true})
			}
			r.mu.Lock()
			delete(r.side[t], a.Path)
			delete(r.man, a.Path)
			r.mu.Unlock()
		case "MOVE":
			t, f := sideIdx(a.Target), sideIdx(a.Source)
			r.quiet(t, a.Path)
			r.quiet(t, a.From)
			if err := os.MkdirAll(filepath.Dir(full(r.root(t), a.Path)), 0o755); err == nil {
				err = os.Rename(full(r.root(t), a.From), full(r.root(t), a.Path))
				if err != nil {
					fail(a, err)
					continue
				}
			}
			r.mu.Lock()
			m := r.side[t][a.From]
			delete(r.side[t], a.From)
			r.side[t][a.Path] = m
			sm := r.side[f][a.Path]
			e := ManE{}
			if f == 0 {
				e.A, e.B = [2]int64{sm.S, sm.M}, [2]int64{m.S, m.M}
			} else {
				e.B, e.A = [2]int64{sm.S, sm.M}, [2]int64{m.S, m.M}
			}
			r.man[a.Path] = e
			delete(r.man, a.From)
			r.mu.Unlock()
			ops = append(ops, Op{T: "move", Side: t, P: a.Path, From: a.From})
		}
		res.Done++
		journal(r.Rel.ID, "sync", strings.ToLower(a.Type), a.Path)
	}
	r.mu.Lock()
	for p, a := range r.side[0] { // record everything now identical on both sides
		if b, ok := r.side[1][p]; ok && !a.Dir && !b.Dir && a.S == b.S && abs64(a.M-b.M) <= TOL {
			if _, has := r.man[p]; !has {
				r.man[p] = ManE{A: [2]int64{a.S, a.M}, B: [2]int64{b.S, b.M}}
			}
		}
	}
	if len(ops) > 0 {
		r.lastRun, r.stamp = ops, stamp
	}
	r.lastSync = time.Now().UnixMilli()
	r.report = map[string]any{"t": r.lastSync, "done": res.Done, "failed": res.Failed}
	r.mu.Unlock()
	r.save()
	return res
}

func (r *RS) undo() (int, []string) {
	r.mu.Lock()
	ops, stamp := r.lastRun, r.stamp
	r.mu.Unlock()
	var errs []string
	n := 0
	for k := len(ops) - 1; k >= 0; k-- {
		o := ops[k]
		root := r.root(o.Side)
		r.quiet(o.Side, o.P)
		var err error
		switch o.T {
		case "copy":
			tp := filepath.Join(root, TRASH, stamp, filepath.FromSlash(o.P))
			if o.Trashed {
				os.Remove(full(root, o.P))
				err = os.Rename(tp, full(root, o.P))
			} else {
				err = trashMove(root, o.P, stamp+"-undo")
			}
		case "del":
			tp := filepath.Join(root, TRASH, stamp, filepath.FromSlash(o.P))
			os.MkdirAll(filepath.Dir(full(root, o.P)), 0o755)
			err = os.Rename(tp, full(root, o.P))
		case "rmdir":
			err = os.MkdirAll(full(root, o.P), 0o755)
		case "mkdir":
			err = os.Remove(full(root, o.P))
		case "move":
			err = os.Rename(full(root, o.P), full(root, o.From))
		}
		if err != nil {
			errs = append(errs, o.T+" "+o.P+": "+err.Error())
		} else {
			n++
		}
	}
	r.mu.Lock()
	for _, o := range ops { // forget history for touched paths so undo is not read as "deleted on one side"
		delete(r.man, o.P)
		if o.From != "" {
			delete(r.man, o.From)
		}
	}
	r.lastRun = nil
	r.mu.Unlock()
	r.save()
	journal(r.Rel.ID, "sync", "undo", fmt.Sprintf("%d changes reverted", n))
	go r.fullScan("after undo")
	return n, errs
}

// ---------- live change handling ----------
func (r *RS) onEvent(i int, rel string) {
	r.lastRaw = time.Now().UnixMilli()
	r.dirtyMu.Lock()
	r.dirty[i][rel] = true
	if r.timer == nil {
		r.timer = time.AfterFunc(900*time.Millisecond, r.flush)
	}
	r.dirtyMu.Unlock()
}

func (r *RS) requestRescan(reason string) {
	r.mu.Lock()
	r.trusted = false
	r.note = reason
	r.mu.Unlock()
	hub.status(r.Rel.ID)
	r.dirtyMu.Lock()
	if r.rescanT != nil {
		r.rescanT.Stop()
	}
	r.rescanT = time.AfterFunc(4*time.Second, func() { r.fullScan(reason) })
	r.dirtyMu.Unlock()
}

func (r *RS) flush() {
	r.dirtyMu.Lock()
	d := r.dirty
	r.dirty = [2]map[string]bool{{}, {}}
	r.timer = nil
	r.dirtyMu.Unlock()
	for i := 0; i < 2; i++ {
		if d[i][""] { // polling fallback
			r.fullScan("poll")
			continue
		}
		for rel := range d[i] {
			r.processPath(i, rel)
		}
	}
}

func (r *RS) processPath(i int, rel string) {
	rel = strings.Trim(rel, "/")
	if rel == "" || r.ignored(rel) {
		return
	}
	key := fmt.Sprintf("%d|%s", i, rel)
	if v, ok := r.self.Load(key); ok && time.Now().Before(v.(time.Time)) {
		return
	}
	info, err := os.Lstat(full(r.root(i), rel))
	r.mu.Lock()
	old, had := r.side[i][rel]
	if r.side[i] == nil {
		r.mu.Unlock()
		return
	}
	switch {
	case err != nil && os.IsNotExist(err):
		if had {
			delete(r.side[i], rel)
			for p := range r.side[i] {
				if strings.HasPrefix(p, rel+"/") {
					delete(r.side[i], p)
				}
			}
			r.mu.Unlock()
			journal(r.Rel.ID, sideName(i), "deleted", rel)
			return
		}
	case err != nil:
		r.mu.Unlock()
		time.AfterFunc(3*time.Second, func() { r.onEvent(i, rel) }) // locked or busy: retry
		return
	case info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
	case info.IsDir():
		if !had {
			r.side[i][rel] = Meta{Dir: true}
			r.mu.Unlock()
			journal(r.Rel.ID, sideName(i), "created", rel+"/")
			filepath.WalkDir(full(r.root(i), rel), func(p string, d fs.DirEntry, e error) error { // pick up files dropped in with the folder
				if e == nil && p != full(r.root(i), rel) {
					rp, _ := filepath.Rel(r.root(i), p)
					r.onEvent(i, filepath.ToSlash(rp))
				}
				return nil
			})
			return
		}
	default:
		nm := Meta{S: info.Size(), M: info.ModTime().UnixMilli()}
		if !had {
			r.side[i][rel] = nm
			r.mu.Unlock()
			journal(r.Rel.ID, sideName(i), "created", rel)
			return
		}
		if old != nm {
			r.side[i][rel] = nm
			r.mu.Unlock()
			journal(r.Rel.ID, sideName(i), "modified", rel)
			return
		}
	}
	r.mu.Unlock()
}

func (r *RS) start() {
	r.ex = parseEx(r.Rel.Excludes)
	r.dirty = [2]map[string]bool{{}, {}}
	r.side = [2]map[string]Meta{{}, {}}
	r.quitc = make(chan struct{})
	r.load()
	for i := 0; i < 2; i++ {
		i := i
		r.stops = append(r.stops, startWatch(r.root(i),
			func(rel string) { r.onEvent(i, rel) },
			func() { r.requestRescan("watcher lost events on " + sideName(i)) },
			func(ok bool, msg string) {
				r.mu.Lock()
				r.wOK[i], r.wMsg[i] = ok, msg
				r.mu.Unlock()
				hub.status(r.Rel.ID)
			}))
	}
	go r.fullScan("initial scan")
	go func() { // safety net: a quiet re-scan finds anything the watcher missed
		for {
			r.mu.Lock()
			wait := time.Duration(r.scanMs*20) * time.Millisecond
			r.mu.Unlock()
			if wait < pollMin {
				wait = pollMin
			}
			if wait > 10*time.Minute {
				wait = 10 * time.Minute
			}
			select {
			case <-time.After(wait):
				r.fullScan("safety poll")
			case <-r.quitc:
				return
			}
		}
	}()
}
func (r *RS) stop() {
	close(r.quitc)
	for _, s := range r.stops {
		s()
	}
}
