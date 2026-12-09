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
	"encoding/hex"
	"encoding/json"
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
	token string
	shell string
)

func main() {
	addr := flag.String("addr", defaultAddr, "listen address; the default port 0 picks a free one")
	shellFlag := flag.String("shell", "", "shell to run (default: auto-detect $SHELL, then bash/zsh/sh)")
	expose := flag.String("expose", "none", "publish via a tunnel: none|cloudflare|ngrok|tailscale")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("shell-over-http", version)
		return
	}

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
	mux.HandleFunc("/", handleIndex) // browser chat UI (token entered in-page)
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/exec", auth(handleExec))         // stateless one-shot
	mux.HandleFunc("/run", auth(handleRun))           // conversational: one turn, state persists
	mux.HandleFunc("/run/", auth(handleRunSession))   // DELETE a conversation
	mux.HandleFunc("/sessions", auth(handleSessions)) // raw PTY: create
	mux.HandleFunc("/sessions/", auth(handleSession)) // raw PTY: input/output/delete

	srv := &http.Server{Handler: logReq(mux)}
	banner(actualAddr, exposer.Name(), publicURL, generatedToken)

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
		"  Auth    : send it as  X-Token: <token>  or  Authorization: Bearer <token>",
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
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func logReq(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s %s", r.RemoteAddr, r.Method, r.URL.Path)
		h.ServeHTTP(w, r)
	})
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
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req execReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cmd == "" {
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

	mu     sync.Mutex
	buf    []byte
	closed bool
	notify chan struct{} // signalled when new data arrives or the shell exits
}

var (
	sessMu   sync.Mutex
	sessions = map[string]*session{}
	seq      int
)

func handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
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
	s := &session{id: id, ptmx: ptmx, cmd: c, notify: make(chan struct{}, 1)}
	sessions[id] = s
	sessMu.Unlock()

	go s.pump()

	writeJSON(w, map[string]string{"id": id})
}

func (s *session) pump() {
	b := make([]byte, 4096)
	for {
		n, err := s.ptmx.Read(b)
		if n > 0 {
			s.mu.Lock()
			s.buf = append(s.buf, b[:n]...)
			s.mu.Unlock()
			s.signal()
		}
		if err != nil {
			s.mu.Lock()
			s.closed = true
			s.mu.Unlock()
			s.signal()
			return
		}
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
	case action == "input" && r.Method == http.MethodPost:
		data, _ := io.ReadAll(r.Body)
		if _, err := s.ptmx.Write(data); err != nil {
			http.Error(w, "write: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case action == "output" && r.Method == http.MethodGet:
		waitMs, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		s.readOutput(w, waitMs)

	case action == "" && r.Method == http.MethodDelete:
		s.ptmx.Close()
		_ = s.cmd.Process.Kill()
		sessMu.Lock()
		delete(sessions, id)
		sessMu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "use POST /input, GET /output, or DELETE /sessions/{id}", http.StatusBadRequest)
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

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
