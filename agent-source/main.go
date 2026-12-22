package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed ui/agent.html ui/classic.html ui/app.ico
var uiFS embed.FS

const version = "0.3.0"
const appName = "foldersync-agent"
const defaultWebOrigin = "https://glaciercold101.github.io"

var (
	dataDir       string
	port          = 47831 // first port tried; the next 9 are used if it is taken
	webOrigin     = defaultWebOrigin
	webToken      string
	started       = time.Now()
	hub           = &Hub{subs: map[chan []byte]bool{}}
	rels          = map[string]*RS{}
	relsMu        sync.Mutex
	quit          = make(chan struct{})
	ticketMu      sync.Mutex
	streamTickets = map[string]time.Time{}
)

// ---------- event hub (SSE) ----------
type Hub struct {
	mu   sync.Mutex
	subs map[chan []byte]bool
}

func (h *Hub) pub(v any) {
	b, _ := json.Marshal(v)
	h.mu.Lock()
	for c := range h.subs {
		select {
		case c <- b:
		default:
		}
	}
	h.mu.Unlock()
}
func (h *Hub) status(rel string) { h.pub(map[string]any{"k": "status", "rel": rel}) }
func (h *Hub) progress(rel string, n, total int, p string) {
	h.pub(map[string]any{"k": "progress", "rel": rel, "n": n, "total": total, "path": p})
}

// ---------- journal ----------
type Ev struct {
	K    string `json:"k"`
	Seq  int64  `json:"seq"`
	T    int64  `json:"t"`
	Rel  string `json:"rel"`
	Side string `json:"side"`
	Ev   string `json:"ev"`
	Path string `json:"path"`
}

var (
	jMu   sync.Mutex
	jSeq  int64
	jRing []Ev
	jBy   = map[string][]Ev{}
	jFile *os.File
)

func capEv(l []Ev) []Ev {
	if len(l) > 300 {
		return l[len(l)-300:]
	}
	return l
}

func journalInit() {
	p := filepath.Join(dataDir, "journal.jsonl")
	if st, err := os.Stat(p); err == nil && st.Size() > 8<<20 {
		os.Rename(p, filepath.Join(dataDir, "journal.1.jsonl"))
	}
	if f, err := os.Open(p); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var e Ev
			if json.Unmarshal(sc.Bytes(), &e) == nil {
				jSeq = e.Seq
				jBy[e.Rel] = capEv(append(jBy[e.Rel], e))
				jRing = append(jRing, e)
				if len(jRing) > 300 {
					jRing = jRing[1:]
				}
			}
		}
		f.Close()
	}
	jFile, _ = os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
}
func journal(rel, side, ev, p string) {
	jMu.Lock()
	jSeq++
	e := Ev{K: "ev", Seq: jSeq, T: time.Now().UnixMilli(), Rel: rel, Side: side, Ev: ev, Path: p}
	jRing = append(jRing, e)
	if len(jRing) > 300 {
		jRing = jRing[1:]
	}
	jBy[rel] = capEv(append(jBy[rel], e))
	if jFile != nil {
		b, _ := json.Marshal(e)
		jFile.Write(append(b, '\n'))
	}
	jMu.Unlock()
	hub.pub(e)
}

// ---------- config ----------
func cfgPath() string { return filepath.Join(dataDir, "config.json") }
func saveCfg() {
	relsMu.Lock()
	var l []Rel
	for _, r := range rels {
		l = append(l, r.Rel)
	}
	relsMu.Unlock()
	sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name })
	b, _ := json.MarshalIndent(l, "", " ")
	os.WriteFile(cfgPath(), b, 0o644)
}
func loadCfg() {
	b, err := os.ReadFile(cfgPath())
	if err != nil {
		return
	}
	var l []Rel
	json.Unmarshal(b, &l)
	for _, x := range l {
		r := &RS{Rel: x}
		rels[x.ID] = r
		r.start()
	}
}

// ---------- http ----------
func jw(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func jerr(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	jw(w, map[string]string{"error": msg})
}
func getRel(id string) *RS { relsMu.Lock(); defer relsMu.Unlock(); return rels[id] }

func validWebOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil &&
		u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

func loadWebToken() error {
	path := filepath.Join(dataDir, "web-pairing-token")
	if b, err := os.ReadFile(path); err == nil {
		webToken = strings.TrimSpace(string(b))
		if len(webToken) >= 32 {
			return nil
		}
		return fmt.Errorf("invalid pairing token in %s", path)
	} else if !os.IsNotExist(err) {
		return err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	webToken = hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(webToken), 0o600); err != nil {
		return err
	}
	return nil
}

func validPairingToken(token string) bool {
	return len(token) == len(webToken) && subtle.ConstantTimeCompare([]byte(token), []byte(webToken)) == 1
}

func newStreamTicket() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	ticket := hex.EncodeToString(b)
	ticketMu.Lock()
	now := time.Now()
	for key, expiry := range streamTickets {
		if !expiry.After(now) {
			delete(streamTickets, key)
		}
	}
	streamTickets[ticket] = now.Add(5 * time.Minute)
	ticketMu.Unlock()
	return ticket, nil
}

func validStreamTicket(ticket string) bool {
	ticketMu.Lock()
	defer ticketMu.Unlock()
	expiry, ok := streamTickets[ticket]
	if !ok {
		return false
	}
	if !expiry.After(time.Now()) {
		delete(streamTickets, ticket)
		return false
	}
	return true
}

func guard(h http.HandlerFunc) http.HandlerFunc {
	ok := map[string]bool{fmt.Sprintf("127.0.0.1:%d", port): true, fmt.Sprintf("localhost:%d", port): true}
	return func(w http.ResponseWriter, r *http.Request) {
		if !ok[r.Host] { // blocks DNS-rebinding
			http.Error(w, "forbidden", 403)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		origin := r.Header.Get("Origin")
		localOrigin := origin == "http://"+r.Host
		remoteOrigin := origin != "" && origin == webOrigin
		if origin != "" && !localOrigin && !remoteOrigin {
			http.Error(w, "forbidden", 403)
			return
		}
		if remoteOrigin {
			if !strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "forbidden", 403)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", webOrigin)
			w.Header().Add("Vary", "Origin")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-FS, X-FS-Token")
				if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
					w.Header().Set("Access-Control-Allow-Private-Network", "true")
				}
				w.Header().Set("Access-Control-Max-Age", "300")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			authorized := r.URL.Path == "/api/ping" ||
				(r.URL.Path != "/api/pair" && validPairingToken(r.Header.Get("X-FS-Token"))) ||
				(r.URL.Path == "/api/stream" && validStreamTicket(r.URL.Query().Get("ticket")))
			if !authorized {
				http.Error(w, "forbidden", 403)
				return
			}
		}
		if r.Method != http.MethodGet && r.Header.Get("X-FS") != "1" {
			http.Error(w, "forbidden", 403)
			return
		}
		h(w, r)
	}
}

func dirOK(p string) bool { st, err := os.Stat(p); return err == nil && st.IsDir() }
func within(a, b string) bool {
	a, b = strings.ToLower(filepath.Clean(a)), strings.ToLower(filepath.Clean(b))
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator))
}

func routes() http.Handler {
	mux := http.NewServeMux()
	page := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if name == "ui/agent.html" && r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			b, _ := uiFS.ReadFile(name)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			w.Write(b)
		}
	}
	mux.HandleFunc("/", guard(page("ui/agent.html")))
	mux.HandleFunc("/classic", guard(page("ui/classic.html")))
	mux.HandleFunc("/favicon.ico", guard(func(w http.ResponseWriter, r *http.Request) {
		b, _ := uiFS.ReadFile("ui/app.ico")
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "max-age=86400")
		w.Write(b)
	}))

	mux.HandleFunc("/api/agent", guard(func(w http.ResponseWriter, r *http.Request) {
		jMu.Lock()
		seq := jSeq
		jMu.Unlock()
		jMu.Lock()
		lg := append([]Ev{}, jRing...)
		jMu.Unlock()
		jw(w, map[string]any{"app": appName, "version": version, "uptime": int(time.Since(started).Seconds()), "startup": startupGet(), "seq": seq,
			"dataDir": dataDir, "windows": isWindows, "log": lg})
	}))
	mux.HandleFunc("/api/ping", guard(func(w http.ResponseWriter, r *http.Request) {
		jw(w, map[string]string{"app": appName, "version": version})
	}))
	mux.HandleFunc("/api/pair", guard(func(w http.ResponseWriter, r *http.Request) {
		jw(w, map[string]string{"token": webToken})
	}))
	mux.HandleFunc("/api/stream-ticket", guard(func(w http.ResponseWriter, r *http.Request) {
		ticket, err := newStreamTicket()
		if err != nil {
			jerr(w, http.StatusInternalServerError, "Could not create stream ticket.")
			return
		}
		jw(w, map[string]string{"ticket": ticket})
	}))
	mux.HandleFunc("/api/log", guard(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("rel")
		jMu.Lock()
		l := append([]Ev{}, jBy[id]...)
		if id != "" { // agent-level lines (start, etc.) belong to every relationship
			l = append(l, jBy[""]...)
		}
		jMu.Unlock()
		sort.Slice(l, func(i, j int) bool { return l[i].Seq < l[j].Seq })
		if len(l) > 200 {
			l = l[len(l)-200:]
		}
		jw(w, l)
	}))
	mux.HandleFunc("/api/startup", guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Enable bool }
		json.NewDecoder(r.Body).Decode(&in)
		exe, _ := os.Executable()
		if err := startupSet(in.Enable, exe); err != nil {
			jerr(w, 400, err.Error())
			return
		}
		jw(w, map[string]any{"startup": startupGet()})
	}))
	mux.HandleFunc("/api/quit", guard(func(w http.ResponseWriter, r *http.Request) {
		jw(w, map[string]bool{"ok": true})
		go func() { time.Sleep(300 * time.Millisecond); close(quit) }()
	}))
	mux.HandleFunc("/api/rels", guard(func(w http.ResponseWriter, r *http.Request) {
		relsMu.Lock()
		out := []map[string]any{}
		for _, x := range rels {
			x.mu.Lock()
			out = append(out, map[string]any{"rel": x.Rel, "trusted": x.trusted, "scanning": x.scanning, "syncing": x.syncing,
				"items": len(x.side[0]) + len(x.side[1]), "lastSync": x.lastSync})
			x.mu.Unlock()
		}
		relsMu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i]["rel"].(Rel).Name < out[j]["rel"].(Rel).Name })
		jw(w, out)
	}))
	mux.HandleFunc("/api/rels/add", guard(func(w http.ResponseWriter, r *http.Request) {
		var in Rel
		json.NewDecoder(r.Body).Decode(&in)
		in.A, in.B = filepath.Clean(strings.TrimSpace(in.A)), filepath.Clean(strings.TrimSpace(in.B))
		switch {
		case !dirOK(in.A) || !dirOK(in.B):
			jerr(w, 400, "Both folders must exist.")
			return
		case within(in.A, in.B) || within(in.B, in.A):
			jerr(w, 400, "Folders must be different and not inside each other.")
			return
		case !strings.Contains("one-a-b one-a-b-mirror one-b-a one-b-a-mirror two-merge two-mirror", in.Mode) || in.Mode == "":
			jerr(w, 400, "Unknown mode.")
			return
		}
		if strings.TrimSpace(in.Name) == "" {
			in.Name = filepath.Base(in.A) + " ⇄ " + filepath.Base(in.B)
		}
		b := make([]byte, 6)
		rand.Read(b)
		in.ID = hex.EncodeToString(b)
		x := &RS{Rel: in}
		relsMu.Lock()
		rels[in.ID] = x
		relsMu.Unlock()
		saveCfg()
		x.start()
		jw(w, in)
	}))
	mux.HandleFunc("/api/rels/delete", guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID string }
		json.NewDecoder(r.Body).Decode(&in)
		relsMu.Lock()
		x := rels[in.ID]
		delete(rels, in.ID)
		relsMu.Unlock()
		if x != nil {
			x.stop()
			os.Remove(x.stateFile())
		}
		saveCfg()
		jw(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/state", guard(func(w http.ResponseWriter, r *http.Request) {
		x := getRel(r.URL.Query().Get("rel"))
		if x == nil {
			jerr(w, 404, "no such relationship")
			return
		}
		jw(w, x.snapshot(r.URL.Query().Get("all") == "1"))
	}))
	mux.HandleFunc("/api/sync", guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Rel   string
			Items []Sel
		}
		json.NewDecoder(r.Body).Decode(&in)
		x := getRel(in.Rel)
		if x == nil {
			jerr(w, 404, "no such relationship")
			return
		}
		jw(w, x.runSync(in.Items))
	}))
	mux.HandleFunc("/api/undo", guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Rel string }
		json.NewDecoder(r.Body).Decode(&in)
		x := getRel(in.Rel)
		if x == nil {
			jerr(w, 404, "no such relationship")
			return
		}
		n, errs := x.undo()
		jw(w, map[string]any{"reverted": n, "failed": errs})
	}))
	mux.HandleFunc("/api/rescan", guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Rel string }
		json.NewDecoder(r.Body).Decode(&in)
		if x := getRel(in.Rel); x != nil {
			go x.fullScan("verification scan")
		}
		jw(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/browse", guard(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		if p == "" {
			jw(w, map[string]any{"path": "", "dirs": drives()})
			return
		}
		ents, err := os.ReadDir(p)
		if err != nil {
			jerr(w, 400, err.Error())
			return
		}
		var dirs []string
		for _, e := range ents {
			if e.IsDir() && !strings.HasPrefix(e.Name(), "$") && e.Name() != TRASH {
				dirs = append(dirs, e.Name())
			}
		}
		parent := filepath.Dir(filepath.Clean(p))
		if parent == filepath.Clean(p) {
			parent = ""
		}
		jw(w, map[string]any{"path": p, "parent": parent, "dirs": dirs})
	}))
	mux.HandleFunc("/api/stream", guard(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		c := make(chan []byte, 256)
		hub.mu.Lock()
		hub.subs[c] = true
		hub.mu.Unlock()
		defer func() { hub.mu.Lock(); delete(hub.subs, c); hub.mu.Unlock() }()
		fmt.Fprint(w, ": hello\n\n")
		fl.Flush()
		tk := time.NewTicker(20 * time.Second)
		defer tk.Stop()
		for {
			select {
			case b := <-c:
				fmt.Fprintf(w, "data: %s\n\n", b)
				fl.Flush()
			case <-tk.C:
				fmt.Fprint(w, ": ping\n\n")
				fl.Flush()
			case <-r.Context().Done():
				return
			}
		}
	}))
	return mux
}

// findAgent looks for a running agent on the small port range and returns its port (0 if none).
func findAgent() int {
	c := &http.Client{Timeout: 500 * time.Millisecond}
	for p := port; p < port+10; p++ {
		for _, endpoint := range []string{"/api/ping", "/api/agent"} {
			resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d%s", p, endpoint))
			if err != nil {
				continue
			}
			var v struct {
				App string `json:"app"`
			}
			json.NewDecoder(resp.Body).Decode(&v)
			resp.Body.Close()
			if v.App == appName {
				return p
			}
		}
	}
	return 0
}

func main() {
	background := flag.Bool("background", false, "start without opening a window")
	plain := flag.Bool("browser", false, "open in the normal browser instead of an app window")
	install := flag.Bool("install", false, "start with Windows (current user)")
	uninstall := flag.Bool("uninstall", false, "remove start with Windows")
	stop := flag.Bool("stop", false, "stop a running agent")
	flag.IntVar(&port, "port", port, "first local port to try")
	flag.StringVar(&webOrigin, "web-origin", defaultWebOrigin, "exact HTTPS origin allowed to connect from the hosted UI")
	flag.Parse()
	webOrigin = strings.TrimRight(webOrigin, "/")
	exe, _ := os.Executable()
	if !validWebOrigin(webOrigin) {
		fmt.Fprintln(os.Stderr, "web-origin must be an HTTPS origin without a path, query, or fragment")
		os.Exit(2)
	}

	if *install || *uninstall {
		if err := startupSet(*install, exe); err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		fmt.Println("done; start with Windows =", startupGet())
		return
	}
	if *stop {
		if p := findAgent(); p != 0 {
			req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/api/quit", p), nil)
			req.Header.Set("X-FS", "1")
			http.DefaultClient.Do(req)
		}
		return
	}
	if p := findAgent(); p != 0 { // already running: just show the window
		if !*background {
			openApp(fmt.Sprintf("http://127.0.0.1:%d/", p), *plain)
		}
		return
	}
	if v := os.Getenv("FSA_POLL"); v != "" {
		if n, err := time.ParseDuration(v); err == nil {
			pollMin = n
		}
	}
	if d := os.Getenv("FSA_DATA"); d != "" {
		dataDir = d
	} else {
		base, _ := os.UserConfigDir()
		dataDir = filepath.Join(base, "FolderSyncAgent")
	}
	os.MkdirAll(dataDir, 0o755)
	if err := loadWebToken(); err != nil {
		log.Printf("initialize web pairing token: %v", err)
		return
	}
	if lf, err := os.OpenFile(filepath.Join(dataDir, "agent.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(lf)
	}
	var ln net.Listener
	var err error
	first := port
	for p := first; p < first+10; p++ {
		if ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			port = p
			break
		}
	}
	if ln == nil {
		log.Println("no free port in range", first, "-", first+9)
		return
	}
	journalInit()
	loadCfg()
	journal("", "agent", "started", "v"+version)
	srv := &http.Server{Handler: routes()}
	go srv.Serve(ln)
	if startupGet() { // keep the startup entry pointing at this exe if it was moved
		startupSet(true, exe)
	}
	go func() { // periodic safety net: full verification scan every 6 hours
		for range time.Tick(6 * time.Hour) {
			relsMu.Lock()
			for _, x := range rels {
				go x.fullScan("scheduled verification")
			}
			relsMu.Unlock()
		}
	}()
	if !*background {
		openApp(fmt.Sprintf("http://127.0.0.1:%d/", port), *plain)
	}
	<-quit
	srv.Close()
}
