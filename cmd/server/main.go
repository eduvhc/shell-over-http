// shell-over-http is a small, self-contained HTTP service that exposes a shell
// on the machine it runs on. Any client that can reach it and presents the
// shared token can run commands — over plain HTTP, no SSH involved. It is meant
// for driving a machine from an agent, a bot, or a script.
//
// It is deliberately unrestricted: there is no allow-list and no sandbox. The
// token is the only gate, and whoever holds it gets a full shell as the user
// running the process. The operator is responsible for who can reach the port
// and who holds the token. The startup banner states this plainly.
//
// Cross-platform: it drives a POSIX shell, auto-detected from $SHELL (zsh on a
// typical macOS, bash on a typical Linux), so shell-native syntax works.
//
// Exposure: by default it listens on loopback. Pass -expose to publish it
// through a tunnel provider (cloudflare, ngrok, tailscale); the provider
// terminates TLS, which is why this program carries none of its own.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// version is stamped at build time with -ldflags "-X main.version=..."; it is
// "dev" for a plain `go build`.
var version = "dev"

// Defaults: a free loopback port chosen by the OS, and a token generated at
// startup if none is supplied. Run it with no arguments and it just works.
const defaultAddr = "127.0.0.1:0"

var (
	token       string
	shell       string
	maxSessions int
	idleTimeout time.Duration
	sessionDir  string
)

// errCapacity is returned when the concurrent-session cap is reached.
var errCapacity = errors.New("too many sessions")

func main() {
	// `shell-over-http update [--check]` self-updates from the latest GitHub
	// release (checksum-verified, atomic). Handled before flag parsing since it is
	// a subcommand, not a flag.
	if len(os.Args) > 1 && os.Args[1] == "update" {
		checkOnly := false
		for _, a := range os.Args[2:] {
			if a == "--check" || a == "-check" {
				checkOnly = true
			}
		}
		if err := runUpdate(checkOnly); err != nil {
			log.Fatalf("update: %v", err)
		}
		return
	}

	addr := flag.String("addr", defaultAddr, "listen address; the default port 0 picks a free one")
	shellFlag := flag.String("shell", "", "shell to run (default: auto-detect $SHELL, then bash/zsh/sh)")
	expose := flag.String("expose", "none", "publish via a tunnel: none|cloudflare|ngrok|tailscale")
	idle := flag.Duration("idle-timeout", 30*time.Minute, "close a session after this long with no activity")
	maxSess := flag.Int("max-sessions", 8, "max concurrent sessions (applies to /run and /sessions each)")
	sessDir := flag.String("session-dir", filepath.Join(os.TempDir(), "shell-over-http-sessions"), "directory for per-session output logs")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("shell-over-http", version)
		return
	}

	idleTimeout = *idle
	maxSessions = *maxSess
	sessionDir = *sessDir
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		log.Fatalf("session-dir: %v", err)
	}
	go reaper()

	// Token: use SHELL_HTTP_TOKEN if set, otherwise generate one and show it in
	// the banner so the operator can copy it.
	token = os.Getenv("SHELL_HTTP_TOKEN")
	generatedToken := false
	if token == "" {
		token = generateToken()
		generatedToken = true
	}
	shell = resolveShell(*shellFlag)

	exposer, err := newExposer(*expose)
	if err != nil {
		log.Fatal(err)
	}

	ln, err := listen(*addr)
	if err != nil {
		log.Fatal(err)
	}
	actualAddr := ln.Addr().String()
	port := ln.Addr().(*net.TCPAddr).Port

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	publicURL := ""
	if exposer.Name() != "none" {
		log.Printf("starting %s tunnel to 127.0.0.1:%d ...", exposer.Name(), port)
		publicURL, err = exposer.Expose(ctx, port)
		if err != nil {
			_ = ln.Close()
			log.Fatalf("%s: %v", exposer.Name(), err)
		}
		defer exposer.Close()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex)        // browser terminal (token entered in-page)
	mux.HandleFunc("/live", handleLive)     // read-only session watcher
	mux.Handle("/assets/", assetsHandler()) // embedded xterm.js assets
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/exec", auth(handleExec))         // stateless one-shot
	mux.HandleFunc("/run", auth(handleRun))           // conversational: one turn, state persists
	mux.HandleFunc("/run/", auth(handleRunSession))   // DELETE a conversation
	mux.HandleFunc("/sessions", auth(handleSessions)) // raw PTY: create
	mux.HandleFunc("/sessions/", auth(handleSession)) // raw PTY: input/output/delete

	srv := &http.Server{Handler: withURLToken(logReq(mux))}
	banner(actualAddr, exposer.Name(), publicURL, generatedToken)
	go notifyIfOutdated() // best-effort; disable with SHELL_HTTP_NO_UPDATE_CHECK=1

	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down ...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	_ = exposer.Close()
}

// listen binds the address. If a fixed port is taken, it falls back to a free
// one so the service always comes up on a discoverable port.
func listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, nil
	}
	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return nil, err
	}
	log.Printf("could not bind %s (%v); picking a free port on %s", addr, err, host)
	return net.Listen("tcp", net.JoinHostPort(host, "0"))
}

// resolveShell picks the shell to drive. An explicit -shell wins; otherwise it
// honours the user's $SHELL (zsh on a typical macOS, bash on a typical Linux),
// falling back to the first of bash, zsh, sh that exists on PATH.
func resolveShell(override string) string {
	if override != "" {
		return override
	}
	if s := os.Getenv("SHELL"); s != "" {
		if _, err := exec.LookPath(s); err == nil {
			return s
		}
	}
	for _, cand := range []string{"bash", "zsh", "sh"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return "/bin/sh"
}

// banner prints, at startup, exactly what this service exposes so the operator
// runs it knowingly. There is no allow-list and no sandbox by design.
func banner(addr, exposer, publicURL string, generatedToken bool) {
	line := "============================================================"
	lines := []string{
		"",
		line,
		fmt.Sprintf("  shell-over-http %s  --  a shell, served over HTTP", version),
		line,
		fmt.Sprintf("  Local   : http://%s", addr),
		fmt.Sprintf("  Chat UI : http://%s/  (open in a browser)", addr),
	}
	if publicURL != "" {
		lines = append(lines,
			fmt.Sprintf("  Public  : %s   (via %s)", publicURL, exposer),
			"            ^ reachable from the internet while this runs")
	} else if exposer != "none" {
		lines = append(lines, fmt.Sprintf("  Tunnel  : %s (no URL reported)", exposer))
	} else {
		lines = append(lines, "  Public  : not exposed (loopback only)")
	}
	lines = append(lines, fmt.Sprintf("  Shell   : %s (%s)", shell, filepath.Base(shell)))
	if generatedToken {
		lines = append(lines,
			fmt.Sprintf("  Token   : %s", token),
			"            ^ generated for this run; set SHELL_HTTP_TOKEN to pin it")
	} else {
		lines = append(lines, fmt.Sprintf("  Token   : from SHELL_HTTP_TOKEN (fp %s)", tokenFingerprint(token)))
	}
	lines = append(lines,
		"  Auth    : X-Token / Bearer header, /t/<token>/... path, or ?token=<token>",
		fmt.Sprintf("  Sessions: max %d each, idle %s, logs in %s", maxSessions, idleTimeout, sessionDir),
		line,
		"  WHAT THIS GRANTS:",
		"  * Any client that reaches the address above AND knows the token can",
		fmt.Sprintf("    run ANY command on this machine as user %q.", currentUser()),
		"  * That includes destructive and system commands (rm -rf, shutdown,",
		"    reboot) and any file this user can read or write.",
		"  * There is NO allow-list and NO sandbox. The token is the only gate.",
		"  * Treat the token like a password. Whoever holds it has this shell.",
		"  * You are responsible for who can reach the address and who holds the",
		"    token. Stop the process (Ctrl-C) to close any tunnel and the port.",
	)
	if publicURL != "" {
		lines = append(lines,
			"  * The tunnel provides HTTPS to the public URL; the token is still",
			"    your only access control. Rotate it if it leaks.")
	}
	lines = append(lines, line, "")
	for _, l := range lines {
		fmt.Fprintln(os.Stderr, l)
	}
}

// generateToken returns a fresh random token for runs that don't supply one.
func generateToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("could not generate a token: %v", err)
	}
	return hex.EncodeToString(b)
}

// tokenFingerprint returns a short, non-reversible id so the operator can
// confirm WHICH token is live without the secret appearing in logs.
func tokenFingerprint(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:4])
}

func currentUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return os.Getenv("USER")
}

// ---- auth + logging ----

func auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Token")
		if got == "" {
			const p = "Bearer "
			if a := r.Header.Get("Authorization"); strings.HasPrefix(a, p) {
				got = a[len(p):]
			}
		}
		if got == "" {
			got = r.URL.Query().Get("token") // last resort for header-less clients
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// withURLToken lets the token travel in the path, as /t/<token>/<rest>. It moves
// the token into the X-Token header and rewrites the path to <rest> before
// routing, so downstream handlers and logging never see it. The path form is
// preferred; the header, Bearer, and ?token= forms keep working. Note that a
// token in a URL can leak into proxy logs and browser history — see docs.
func withURLToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/t/") {
			rest := r.URL.Path[len("/t/"):]
			if i := strings.IndexByte(rest, '/'); i >= 0 {
				r.Header.Set("X-Token", rest[:i])
				r.URL.Path = rest[i:] // keeps the leading slash
			} else {
				r.Header.Set("X-Token", rest)
				r.URL.Path = "/"
			}
		}
		next.ServeHTTP(w, r)
	})
}

func logReq(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Path only: never log the query string, which may carry ?token= or ?p=.
		log.Printf("%s %s %s", r.RemoteAddr, r.Method, r.URL.Path)
		h.ServeHTTP(w, r)
	})
}

// effectiveBody returns the request payload: the raw POST body, or for a GET the
// base64-decoded `p` query parameter. This gives every POST route a GET form for
// clients that can only issue GETs.
func effectiveBody(r *http.Request) ([]byte, error) {
	if r.Method == http.MethodGet {
		p := r.URL.Query().Get("p")
		if p == "" {
			return nil, nil
		}
		return decodeP(p)
	}
	return io.ReadAll(io.LimitReader(r.Body, 1<<20))
}

// decodeP decodes the `p` query value as base64, leniently, so clients don't have
// to produce strictly URL-safe base64 for the GET form to work. It accepts both
// the URL-safe (-_) and standard (+/) alphabets, with or without `=` padding, and
// treats a space as `+`: a literal '+' in a query string is delivered to handlers
// as a space by form decoding, which would otherwise corrupt standard base64.
func decodeP(p string) ([]byte, error) {
	p = strings.ReplaceAll(p, " ", "+")                    // query '+' arrives as a space
	p = strings.NewReplacer("-", "+", "_", "/").Replace(p) // URL-safe -> standard alphabet
	p = strings.TrimRight(p, "=")                          // tolerate padding (or none)
	return base64.RawStdEncoding.DecodeString(p)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintln(w, "ok")
}

// ---- one-shot exec ----

type execReq struct {
	Cmd        string `json:"cmd"`
	TimeoutSec int    `json:"timeout_sec"`
}
type execResp struct {
	Exit   int    `json:"exit"`
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

func handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "POST or GET only", http.StatusMethodNotAllowed)
		return
	}
	body, err := effectiveBody(r)
	if err != nil {
		http.Error(w, "invalid base64 in p", http.StatusBadRequest)
		return
	}
	var req execReq
	if json.Unmarshal(body, &req) != nil || req.Cmd == "" {
		http.Error(w, "body must be JSON {\"cmd\":\"...\"}", http.StatusBadRequest)
		return
	}
	timeout := 60 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}

	cmd := exec.Command(shell, "-lc", req.Cmd)
	type result struct {
		b   []byte
		err error
	}
	out := make(chan result, 1)
	go func() {
		b, err := cmd.CombinedOutput()
		out <- result{b, err}
	}()

	resp := execResp{}
	select {
	case res := <-out:
		resp.Output = string(res.b)
		if res.err != nil {
			if ee, ok := res.err.(*exec.ExitError); ok {
				resp.Exit = ee.ExitCode()
			} else {
				resp.Exit = -1
				resp.Error = res.err.Error()
			}
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		resp.Exit = -1
		resp.Error = "timeout"
		resp.Output = "(killed after timeout)"
	}
	writeJSON(w, resp)
}

// ---- interactive PTY sessions ----

type session struct {
	id   string
	ptmx *os.File
	cmd  *exec.Cmd

	mu      sync.Mutex
	buf     []byte
	closed  bool
	file    *os.File      // per-session output log, kept after the session ends
	fname   string        // path to that log, for the read-only /log tail
	lastUse time.Time     // for the idle reaper
	notify  chan struct{} // signalled when new data arrives or the shell exits
}

// sessionBufMax bounds the in-memory output buffer; older bytes are dropped from
// the front once it is exceeded (the full stream is still on disk).
const sessionBufMax = 512 << 10 // 512 KB

var (
	sessMu   sync.Mutex
	sessions = map[string]*session{}
	seq      int
)

// aliveSessionCount counts non-closed sessions. Call with sessMu held.
func aliveSessionCount() int {
	n := 0
	for _, s := range sessions {
		s.mu.Lock()
		if !s.closed {
			n++
		}
		s.mu.Unlock()
	}
	return n
}

func handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "POST or GET only", http.StatusMethodNotAllowed)
		return
	}
	// GET /sessions?list=1 lists sessions instead of creating one.
	if r.Method == http.MethodGet && r.URL.Query().Get("list") != "" {
		listSessions(w)
		return
	}

	sessMu.Lock()
	if aliveSessionCount() >= maxSessions {
		sessMu.Unlock()
		http.Error(w, "too many sessions", http.StatusTooManyRequests)
		return
	}
	sessMu.Unlock()

	c := exec.Command(shell, "-i")
	c.Env = append(os.Environ(), "TERM=xterm-256color")
	ptmx, err := pty.Start(c)
	if err != nil {
		http.Error(w, "pty start: "+err.Error(), http.StatusInternalServerError)
		return
	}
	sessMu.Lock()
	seq++
	id := "s" + strconv.Itoa(seq)
	fname := filepath.Join(sessionDir, id+"-"+randID(4)+".log")
	f, _ := os.OpenFile(fname, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	s := &session{id: id, ptmx: ptmx, cmd: c, file: f, fname: fname, lastUse: time.Now(), notify: make(chan struct{}, 1)}
	sessions[id] = s
	sessMu.Unlock()

	go s.pump()

	writeJSON(w, map[string]string{"id": id})
}

// listSessions reports the live sessions so a watcher can pick one.
func listSessions(w http.ResponseWriter) {
	type info struct {
		ID      string `json:"id"`
		Closed  bool   `json:"closed"`
		Bytes   int64  `json:"bytes"`
		IdleSec int    `json:"idle_sec"`
	}
	now := time.Now()
	out := []info{}
	sessMu.Lock()
	for _, s := range sessions {
		s.mu.Lock()
		it := info{ID: s.id, Closed: s.closed, IdleSec: int(now.Sub(s.lastUse).Seconds())}
		if fi, err := os.Stat(s.fname); err == nil {
			it.Bytes = fi.Size()
		}
		s.mu.Unlock()
		out = append(out, it)
	}
	sessMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, out)
}

func (s *session) pump() {
	b := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(b)
		if n > 0 {
			s.mu.Lock()
			s.buf = append(s.buf, b[:n]...)
			if len(s.buf) > sessionBufMax {
				s.buf = append([]byte(nil), s.buf[len(s.buf)-sessionBufMax:]...)
			}
			s.lastUse = time.Now()
			if s.file != nil {
				_, _ = s.file.Write(b[:n])
			}
			s.mu.Unlock()
			s.signal()
		}
		if err != nil {
			s.mu.Lock()
			s.closed = true
			if s.file != nil {
				_ = s.file.Close() // flush and release; the file stays on disk
				s.file = nil
			}
			s.mu.Unlock()
			s.signal()
			return
		}
	}
}

// touch marks a session as recently active, for the idle reaper.
func touch(s *session) {
	s.mu.Lock()
	s.lastUse = time.Now()
	s.mu.Unlock()
}

// reaper closes idle sessions and conversations once a minute.
func reaper() {
	for range time.NewTicker(time.Minute).C {
		now := time.Now()

		sessMu.Lock()
		for id, s := range sessions {
			s.mu.Lock()
			idle := now.Sub(s.lastUse) > idleTimeout
			s.mu.Unlock()
			if idle {
				s.ptmx.Close()
				if s.cmd.Process != nil {
					_ = s.cmd.Process.Kill()
				}
				delete(sessions, id)
			}
		}
		sessMu.Unlock()

		replMu.Lock()
		for id, rp := range repls {
			if now.Sub(time.Unix(0, rp.lastUse.Load())) > idleTimeout {
				rp.close()
				delete(repls, id)
			}
		}
		replMu.Unlock()
	}
}

func (s *session) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func handleSession(w http.ResponseWriter, r *http.Request) {
	// /sessions/{id}[/input|/output]
	rest := strings.TrimPrefix(r.URL.Path, "/sessions/")
	id, action := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		id, action = rest[:i], rest[i+1:]
	}
	sessMu.Lock()
	s := sessions[id]
	sessMu.Unlock()
	if s == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}

	switch {
	case action == "input" && (r.Method == http.MethodPost || r.Method == http.MethodGet):
		var data []byte
		if r.Method == http.MethodGet {
			var err error
			if data, err = effectiveBody(r); err != nil {
				http.Error(w, "invalid base64 in p", http.StatusBadRequest)
				return
			}
		} else {
			data, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
		}
		touch(s)
		if _, err := s.ptmx.Write(data); err != nil {
			http.Error(w, "write: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case action == "output" && r.Method == http.MethodGet:
		waitMs, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		if waitMs > 15000 { // cap long-polls; clamp rather than error
			waitMs = 15000
		}
		if waitMs < 0 {
			waitMs = 0
		}
		touch(s)
		s.readOutput(w, waitMs)

	case action == "log" && r.Method == http.MethodGet:
		// Read-only tail of the on-disk log from a byte offset. Does NOT drain the
		// live /output buffer, so watching never steals bytes from the driver.
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		waitMs, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		if waitMs > 15000 {
			waitMs = 15000
		}
		if waitMs < 0 {
			waitMs = 0
		}
		s.serveLog(w, offset, waitMs)

	case action == "" && r.Method == http.MethodDelete:
		s.ptmx.Close()
		_ = s.cmd.Process.Kill()
		sessMu.Lock()
		delete(sessions, id)
		sessMu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "use POST/GET /input, GET /output, GET /log, or DELETE /sessions/{id}", http.StatusBadRequest)
	}
}

func (s *session) readOutput(w http.ResponseWriter, waitMs int) {
	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	for {
		s.mu.Lock()
		data := s.buf
		s.buf = nil
		closed := s.closed
		s.mu.Unlock()

		if len(data) > 0 || closed || waitMs <= 0 || time.Now().After(deadline) {
			writeJSON(w, map[string]interface{}{
				"data":   string(data),
				"closed": closed,
			})
			return
		}
		select {
		case <-s.notify:
		case <-time.After(time.Until(deadline)):
		}
	}
}

// serveLog streams the session's on-disk log from a byte offset, long-polling
// (up to waitMs) for growth. It never touches the live /output buffer, so any
// number of watchers can observe a session without stealing its output. The next
// offset to request and the closed state come back as response headers.
func (s *session) serveLog(w http.ResponseWriter, offset int64, waitMs int) {
	size := func() (int64, bool) {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		var sz int64
		if fi, err := os.Stat(s.fname); err == nil {
			sz = fi.Size()
		}
		return sz, closed
	}

	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	for {
		sz, closed := size()
		if sz > offset || closed || waitMs <= 0 || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-s.notify:
		case <-time.After(time.Until(deadline)):
		}
	}

	_, closed := size()
	var data []byte
	if f, err := os.Open(s.fname); err == nil {
		if _, err := f.Seek(offset, io.SeekStart); err == nil {
			data, _ = io.ReadAll(f)
		}
		f.Close()
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Next-Offset", strconv.FormatInt(offset+int64(len(data)), 10))
	w.Header().Set("X-Closed", strconv.FormatBool(closed))
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
