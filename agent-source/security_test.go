package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGuardRestrictsHostedAccessToPairedOrigin(t *testing.T) {
	oldPort, oldOrigin, oldToken := port, webOrigin, webToken
	port, webOrigin, webToken = 47831, "https://glaciercold101.github.io", "test-pairing-token-1234567890123456"
	defer func() { port, webOrigin, webToken = oldPort, oldOrigin, oldToken }()

	handler := guard(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	tests := []struct {
		name       string
		host       string
		origin     string
		token      string
		method     string
		path       string
		custom     string
		wantStatus int
	}{
		{"paired hosted request", "127.0.0.1:47831", webOrigin, webToken, http.MethodGet, "/api/agent", "", http.StatusOK},
		{"paired hosted mutation", "127.0.0.1:47831", webOrigin, webToken, http.MethodPost, "/api/action", "1", http.StatusOK},
		{"hosted mutation needs custom header", "127.0.0.1:47831", webOrigin, webToken, http.MethodPost, "/api/action", "", http.StatusForbidden},
		{"unpaired hosted request", "127.0.0.1:47831", webOrigin, "", http.MethodGet, "/api/agent", "", http.StatusForbidden},
		{"health probe needs no pairing", "127.0.0.1:47831", webOrigin, "", http.MethodGet, "/api/ping", "", http.StatusOK},
		{"other origin rejected", "127.0.0.1:47831", "https://attacker.example", webToken, http.MethodGet, "/api/agent", "", http.StatusForbidden},
		{"non-loopback host rejected", "attacker.example:47831", webOrigin, webToken, http.MethodGet, "/api/agent", "", http.StatusForbidden},
		{"local UI remains available", "127.0.0.1:47831", "http://127.0.0.1:47831", "", http.MethodGet, "/api/agent", "", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "http://"+tt.host+tt.path, nil)
			req.Host = tt.host
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			if tt.token != "" {
				req.Header.Set("X-FS-Token", tt.token)
			}
			if tt.custom != "" {
				req.Header.Set("X-FS", tt.custom)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("got status %d, want %d", rec.Code, tt.wantStatus)
			}
		})
	}
}

func TestGuardAllowsOnlyPairedOriginPreflight(t *testing.T) {
	oldPort, oldOrigin := port, webOrigin
	port, webOrigin = 47831, "https://glaciercold101.github.io"
	defer func() { port, webOrigin = oldPort, oldOrigin }()

	handler := guard(func(w http.ResponseWriter, _ *http.Request) { t.Fatal("preflight reached handler") })
	req := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:47831/api/agent", nil)
	req.Host = "127.0.0.1:47831"
	req.Header.Set("Origin", webOrigin)
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "content-type,x-fs,x-fs-token")
	req.Header.Set("Access-Control-Request-Private-Network", "true")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusNoContent)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != webOrigin {
		t.Fatalf("allowed origin %q, want exact origin %q", got, webOrigin)
	}
	if got := rec.Header().Get("Access-Control-Allow-Private-Network"); got != "true" {
		t.Fatalf("private-network permission header = %q, want true", got)
	}
}

func TestValidWebOriginRequiresHTTPSOriginOnly(t *testing.T) {
	for _, origin := range []string{
		"https://glaciercold101.github.io",
		"https://sync.example.com",
	} {
		if !validWebOrigin(origin) {
			t.Errorf("validWebOrigin(%q) = false", origin)
		}
	}
	for _, origin := range []string{
		"http://glaciercold101.github.io",
		"https://glaciercold101.github.io/agentfoldersync/",
		"https://glaciercold101.github.io/",
		"https://glaciercold101.github.io?redirect=attacker",
		"https://user@glaciercold101.github.io",
		"*",
	} {
		if validWebOrigin(origin) {
			t.Errorf("validWebOrigin(%q) = true; want false", origin)
		}
	}

}

func TestPairingTokenPersistsAndStreamTicketsExpire(t *testing.T) {
	oldDir, oldToken := dataDir, webToken
	dataDir, webToken = t.TempDir(), ""
	defer func() { dataDir, webToken = oldDir, oldToken }()

	if err := loadWebToken(); err != nil {
		t.Fatal(err)
	}
	first := webToken
	if len(first) != 64 || !validPairingToken(first) {
		t.Fatal("generated pairing token is not a valid 256-bit token")
	}
	if err := loadWebToken(); err != nil {
		t.Fatal(err)
	}
	if webToken != first {
		t.Fatal("pairing token changed across reload")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "web-pairing-token")); err != nil {
		t.Fatalf("pairing token was not persisted: %v", err)
	}
	if validPairingToken(strings.Repeat("0", len(first))) {
		t.Fatal("accepted an incorrect pairing token")
	}

	ticket, err := newStreamTicket()
	if err != nil {
		t.Fatal(err)
	}
	if !validStreamTicket(ticket) {
		t.Fatal("new stream ticket is invalid")
	}
	ticketMu.Lock()
	streamTickets[ticket] = time.Now().Add(-time.Second)
	ticketMu.Unlock()
	if validStreamTicket(ticket) {
		t.Fatal("accepted an expired stream ticket")
	}
}
