// Budget – Desktop-App für Windows (Go-Server + Edge-App-Fenster).
// Arbeitet mit frei wählbaren Budget-Dateien; in %APPDATA% steht nur der Pfad der zuletzt benutzten.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

//go:embed index.html
var indexHTML []byte

const (
	version = "2026.12.30.A"
	// Ältere Versionen (bis 2026.12.29.D) belegen 47811. Jede Version meldet sich mit eigener
	// Kennung, damit nie die Oberfläche einer anderen, noch laufenden Version erscheint.
	firstPort = 47812
	lastPort  = 47819
	pingReply = "budget-app-" + version
)

var (
	dataDir      string // Einstellungen und Browser-Profil, keine Budgetdaten
	settingsFile string

	fileMu   sync.Mutex            // schützt docs und alle Dateizugriffe
	docs     = map[string]string{} // Dokument-ID -> Pfad; die Seite kennt nur IDs und kann keine Pfade vorgeben
	dialogMu sync.Mutex            // höchstens ein Dateidialog gleichzeitig

	idle   atomic.Int32 // Ticks (5 s) seit dem letzten Ping
	pinged atomic.Bool
)

func main() {
	base := os.Getenv("APPDATA")
	if base == "" {
		base, _ = os.UserConfigDir()
	}
	dataDir = filepath.Join(base, "BudgetApp")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		fail(err)
	}
	settingsFile = filepath.Join(dataDir, "settings.json")
	indexHTML = bytes.ReplaceAll(indexHTML, []byte("{{VERSION}}"), []byte(version))

	var ln net.Listener
	for port := firstPort; port <= lastPort && ln == nil; port++ {
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		l, err := net.Listen("tcp", addr)
		if err == nil {
			ln = l
		} else if url := "http://" + addr + "/"; alreadyRunning(url) {
			openWindow(url)
			return
		}
	}
	if ln == nil {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			fail(err)
		}
		ln = l
	}
	addr := ln.Addr().String()

	srv := &http.Server{Handler: handler(addr), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	openWindow("http://" + addr + "/")

	// Ticks statt Uhrzeit: im Standby läuft der Zähler nicht weiter.
	for range time.NewTicker(5 * time.Second).C {
		n := idle.Add(1)
		if (pinged.Load() && n > 36) || (!pinged.Load() && n > 24) {
			srv.Close()
			return
		}
	}
}

type docReply struct {
	ID   string          `json:"id"`
	Path string          `json:"path"`
	Name string          `json:"name"`
	Hash string          `json:"hash"`
	Data json.RawMessage `json:"data,omitempty"`
}

func handler(addr string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(indexHTML)
	})
	mux.HandleFunc("POST /api/ping", func(w http.ResponseWriter, r *http.Request) {
		idle.Store(0)
		pinged.Store(true)
		io.WriteString(w, pingReply)
	})
	// Zuletzt benutzte Datei laden
	mux.HandleFunc("GET /api/start", func(w http.ResponseWriter, r *http.Request) {
		last := lastFile()
		if last == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		d, err := openDoc(last)
		if err != nil {
			reply(w, map[string]string{"error": err.Error(), "path": last})
			return
		}
		reply(w, d)
	})
	mux.HandleFunc("POST /api/open", func(w http.ResponseWriter, r *http.Request) {
		dir := filepath.Dir(lastFile())
		if lastFile() == "" {
			dir = dataDir // dort liegen die Daten der früheren Versionen
		}
		path, ok := pick(w, false, dir, "")
		if !ok {
			return
		}
		d, err := openDoc(path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		setLastFile(path)
		reply(w, d)
	})
	mux.HandleFunc("GET /api/reload", func(w http.ResponseWriter, r *http.Request) {
		path := docPath(r)
		if path == "" {
			http.Error(w, "Datei ist nicht mehr geöffnet", http.StatusNotFound)
			return
		}
		d, err := openDoc(path)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		reply(w, d)
	})
	mux.HandleFunc("POST /api/saveas", func(w http.ResponseWriter, r *http.Request) {
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		dir, name := "", "Budget.json"
		if p := docPath(r); p != "" {
			dir, name = filepath.Dir(p), filepath.Base(p)
		} else if last := lastFile(); last != "" {
			dir = filepath.Dir(last)
		}
		path, ok := pick(w, true, dir, name)
		if !ok {
			return
		}
		fileMu.Lock()
		defer fileMu.Unlock()
		if err := writeFile(path, body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		setLastFile(path)
		reply(w, register(path, body))
	})
	// Speichern in die geöffnete Datei; X-Base = Prüfsumme des Stands, auf dem die Änderung beruht
	mux.HandleFunc("PUT /api/data", func(w http.ResponseWriter, r *http.Request) {
		body, ok := readBody(w, r)
		if !ok {
			return
		}
		path := docPath(r)
		if path == "" {
			http.Error(w, "Datei ist nicht mehr geöffnet", http.StatusNotFound)
			return
		}
		fileMu.Lock()
		defer fileMu.Unlock()
		if r.URL.Query().Get("force") != "1" {
			old, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				http.Error(w, "Datei fehlt", http.StatusGone)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if hash(old) != r.Header.Get("X-Base") {
				http.Error(w, "Datei wurde geändert", http.StatusConflict)
				return
			}
		}
		if err := writeFile(path, body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		reply(w, map[string]string{"hash": hash(body)})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Nur die eigene Seite darf zugreifen: fremde Webseiten können weder den
		// Host fälschen noch den Zusatz-Header ohne CORS-Freigabe senden.
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		api := strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/ping"
		if host != "127.0.0.1" || r.Host != addr || (api && r.Header.Get("X-Budget") != "1") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 20<<20))
	if err != nil || checkBudget(body) != nil {
		http.Error(w, "ungültige Daten", http.StatusBadRequest)
		return nil, false
	}
	return body, true
}

/* ---------- Dateien ---------- */

func hash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// checkBudget prüft den Aufbau, damit nie eine fremde JSON-Datei geöffnet und überschrieben wird.
func checkBudget(b []byte) error {
	type list = *[]json.RawMessage
	var d struct {
		Meta   *map[string]any
		Groups *[]struct {
			Subs *[]struct{ Items list }
		}
		Income *struct{ Monthly, Annual list }
	}
	bad := errors.New("Diese Datei enthält keine gültigen Budget-Daten")
	if json.Unmarshal(b, &d) != nil || d.Meta == nil || d.Groups == nil || d.Income == nil ||
		d.Income.Monthly == nil || d.Income.Annual == nil {
		return bad
	}
	for _, g := range *d.Groups {
		if g.Subs == nil {
			return bad
		}
		for _, s := range *g.Subs {
			if s.Items == nil {
				return bad
			}
		}
	}
	return nil
}

func openDoc(path string) (*docReply, error) {
	fileMu.Lock()
	defer fileMu.Unlock()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, errors.New("Die Datei wurde nicht gefunden")
	}
	if err != nil {
		return nil, err
	}
	data := bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	if err := checkBudget(data); err != nil {
		return nil, err
	}
	d := register(path, b)
	d.Data = data
	return d, nil
}

// register vergibt eine neue ID; fileMu muss gehalten werden.
func register(path string, content []byte) *docReply {
	var r [16]byte
	rand.Read(r[:])
	id := hex.EncodeToString(r[:])
	docs[id] = path
	return &docReply{ID: id, Path: path, Name: filepath.Base(path), Hash: hash(content)}
}

func docPath(r *http.Request) string {
	fileMu.Lock()
	defer fileMu.Unlock()
	return docs[r.URL.Query().Get("id")]
}

// writeFile sichert den bisherigen Stand als .bak und ersetzt die Datei in einem Schritt.
func writeFile(path string, body []byte) error {
	if old, err := os.ReadFile(path); err == nil && !bytes.Equal(old, body) {
		os.WriteFile(path+".bak", old, 0o600)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return germanErr(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return germanErr(err)
	}
	return nil
}

func germanErr(err error) error {
	if os.IsPermission(err) {
		return errors.New("Kein Schreibzugriff. Die Datei oder der Ordner ist schreibgeschützt oder gerade gesperrt.")
	}
	return err
}

type settings struct {
	LastFile string `json:"lastFile"`
}

func lastFile() string {
	var s settings
	if b, err := os.ReadFile(settingsFile); err == nil {
		json.Unmarshal(b, &s)
	}
	return s.LastFile
}

func setLastFile(path string) {
	b, _ := json.Marshal(settings{path})
	os.WriteFile(settingsFile, b, 0o600)
}

/* ---------- Windows-Dateidialog ---------- */

type openFileName struct {
	size                         uint32
	owner, instance              uintptr
	filter, customFilter         *uint16
	maxCustomFilter, filterIndex uint32
	file                         *uint16
	maxFile                      uint32
	fileTitle                    *uint16
	maxFileTitle                 uint32
	initialDir, title            *uint16
	flags                        uint32
	fileOffset, fileExtension    uint16
	defExt                       *uint16
	custData, hook               uintptr
	templateName                 *uint16
	reserved1                    uintptr
	reserved2, flagsEx           uint32
}

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	comdlg32 = syscall.NewLazyDLL("comdlg32.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")
)

// pick zeigt den Dialog. Bei Abbruch oder Fehler ist die Antwort schon geschrieben und ok=false.
func pick(w http.ResponseWriter, save bool, dir, name string) (path string, ok bool) {
	if !dialogMu.TryLock() {
		http.Error(w, "Es ist bereits ein Dateidialog offen", http.StatusLocked)
		return "", false
	}
	defer dialogMu.Unlock()
	path, err := fileDialog(save, dir, name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return "", false
	}
	if path == "" {
		w.WriteHeader(http.StatusNoContent)
		return "", false
	}
	return path, true
}

func fileDialog(save bool, dir, name string) (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if hr, _, _ := ole32.NewProc("CoInitializeEx").Call(0, 2); int32(hr) >= 0 {
		defer ole32.NewProc("CoUninitialize").Call()
	}
	buf := make([]uint16, 32768)
	copy(buf[:len(buf)-1], utf16.Encode([]rune(name)))
	filter := utf16.Encode([]rune("Budget-Dateien (*.json)\x00*.json\x00Alle Dateien (*.*)\x00*.*\x00\x00"))
	title, proc := "Budget-Datei öffnen", "GetOpenFileNameW"
	flags := uint32(0x80000 | 0x800 | 0x8 | 0x4) // EXPLORER | PATHMUSTEXIST | NOCHANGEDIR | HIDEREADONLY
	if save {
		title, proc = "Budget speichern unter", "GetSaveFileNameW"
		flags |= 0x2 // OVERWRITEPROMPT
	} else {
		flags |= 0x1000 // FILEMUSTEXIST
	}
	o := openFileName{owner: budgetWindow(), filter: &filter[0], file: &buf[0], maxFile: uint32(len(buf)), flags: flags}
	o.size = uint32(unsafe.Sizeof(o))
	o.title, _ = syscall.UTF16PtrFromString(title)
	o.defExt, _ = syscall.UTF16PtrFromString("json")
	if dir != "" {
		o.initialDir, _ = syscall.UTF16PtrFromString(dir)
	}
	if ret, _, _ := comdlg32.NewProc(proc).Call(uintptr(unsafe.Pointer(&o))); ret == 0 {
		if code, _, _ := comdlg32.NewProc("CommDlgExtendedError").Call(); code != 0 {
			return "", fmt.Errorf("Dateidialog nicht verfügbar (Fehler 0x%X)", code)
		}
		return "", nil
	}
	return syscall.UTF16ToString(buf), nil
}

// budgetWindow liefert das App-Fenster, in dem gerade geklickt wurde, damit der Dialog davor erscheint.
func budgetWindow() uintptr {
	h, _, _ := user32.NewProc("GetForegroundWindow").Call()
	var b [512]uint16
	user32.NewProc("GetWindowTextW").Call(h, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	if strings.Contains(syscall.UTF16ToString(b[:]), "– Budget") {
		return h
	}
	return 0
}

/* ---------- Fenster ---------- */

func alreadyRunning(url string) bool {
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Post(url+"api/ping", "text/plain", nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b) == pingReply
}

func findBrowser() string {
	var cands []string
	for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
		v := os.Getenv(env)
		if v == "" {
			continue
		}
		cands = append(cands,
			filepath.Join(v, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(v, "Google", "Chrome", "Application", "chrome.exe"))
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func openWindow(url string) {
	if b := findBrowser(); b != "" {
		profile := filepath.Join(dataDir, "browser")
		cmd := exec.Command(b, "--app="+url, "--user-data-dir="+profile,
			"--window-size=1300,900", "--no-first-run", "--no-default-browser-check",
			"--disable-features=Translate")
		if cmd.Start() == nil {
			go cmd.Wait()
			return
		}
	}
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func fail(err error) {
	msgBox("Budget", "Die App konnte nicht gestartet werden:\n\n"+err.Error())
	os.Exit(1)
}

func msgBox(title, text string) {
	proc := user32.NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	proc.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10)
}
