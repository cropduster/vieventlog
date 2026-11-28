package main

// server_stop.go — "Server beenden"-Button und .env-Loader fuer den Read-only-Fork.
// Der Shutdown-Handler loest NUR den sauberen Prozess-Shutdown aus (identisch zu
// SIGTERM/Ctrl+C: Restore aktiver Boost-Fenster, WAL-Commit) — er schreibt nie
// auf die Waermepumpe und ist deshalb nicht Teil der WriteGuard-Blockliste.

import (
	"bufio"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// serverShutdownHandler handles POST /api/shutdown — graceful self-stop.
func serverShutdownHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	log.Printf("SHUTDOWN: angefordert ueber /api/shutdown (Remote: %s) — fahre sauber herunter", r.RemoteAddr)
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"success":true,"message":"Server wird beendet (graceful shutdown, aktive Boost-Fenster werden vorher wiederhergestellt)."}`))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		time.Sleep(500 * time.Millisecond) // Antwort ausliefern, dann SIGTERM an den eigenen Prozess
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
}

// loadDotEnv liest ein .env aus VICARE_CONFIG_DIR (bevorzugt) oder dem aktuellen
// Verzeichnis. Bereits gesetzte Umgebungsvariablen gewinnen (expliziter Start
// ueberschreibt .env). Unterstuetzt KEY=VALUE, Kommentare (#) und einfache
// Anfuehrungszeichen. Ersetzt keine bestehende .env-Unterstützung in upstream —
// bewusst minimal und ohne neue Abhaengigkeit.
func loadDotEnv() {
	var f *os.File
	for _, dir := range []string{os.Getenv("VICARE_CONFIG_DIR"), "."} {
		if dir == "" {
			continue
		}
		if fh, err := os.Open(filepath.Join(dir, ".env")); err == nil {
			f = fh
			log.Printf("ENV: lade %s", filepath.Join(dir, ".env"))
			break
		}
	}
	if f == nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' && val[len(val)-1] == '"' || val[0] == '\'' && val[len(val)-1] == '\'') {
			val = val[1 : len(val)-1]
		}
		if key == "" || os.Getenv(key) != "" {
			continue
		}
		os.Setenv(key, val)
	}
}

// serveTLSRedirect laeuft auf redirAddr (Klartext-HTTP) und sendet 301 auf die
// TLS-Adresse desselben Hosts — damit http://-Eingaben am Handy trotzdem landen.
func serveTLSRedirect(redirAddr, tlsAddr string) {
	_, tlsPort, err := net.SplitHostPort(tlsAddr)
	if err != nil {
		log.Printf("TLS-Redirect: TLS-Adresse unlesbar (%v) — Redirect deaktiviert", err)
		return
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, herr := net.SplitHostPort(r.Host)
		if herr != nil {
			host = r.Host
		}
		http.Redirect(w, r, "https://"+net.JoinHostPort(host, tlsPort)+r.URL.RequestURI(), http.StatusPermanentRedirect)
	})
	if err := http.ListenAndServe(redirAddr, h); err != nil && err != http.ErrServerClosed {
		log.Printf("TLS-Redirect-Server beendet: %v", err)
	}
}
