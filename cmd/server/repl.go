package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"
)

// This is the conversational interface: one request = one turn. You POST a line
// of input and get the command's output and exit code back in the SAME
// response, and the shell REMEMBERS what you did (cwd, env, variables) across
// turns — like typing into a terminal you keep open, not like stateless REST.
//
// It keeps one shell per session behind a PTY (so output is never buffered out
// of sight), with terminal echo off and no prompt, and brackets each command
// with a unique marker to know when it finished and what it exited with. The
// result is clean output: no prompt, no echoed command. For full-screen
// programs (vim, top) use the raw PTY /sessions API instead.

type repl struct {
	id   string
	ptmx *os.File
	cmd  *exec.Cmd
	rd   *bufio.Reader
	// The marker is sent as two halves (mkA, mkB) so the echoed command line
	// never contains the full marker; only the command's OUTPUT does, which is
	// what we scan for. Without this split we would match the echo of our own
	// command and desync every turn.
	mkA, mkB, marker string
	mu               sync.Mutex // one command at a time per session
	alive            bool
	lastUse          atomic.Int64 // unix nanos; read lock-free by the idle reaper
}

var (
	replMu  sync.Mutex
	repls   = map[string]*repl{}
	replSeq int
)

func randID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// aliveReplCount counts live conversations. Call with replMu held.
func aliveReplCount() int {
	n := 0
	for _, r := range repls {
		if r.alive {
			n++
		}
	}
	return n
}

// getOrCreateREPL returns the session named id, starting a shell for it on
// first use. An empty id gets a generated one.
func getOrCreateREPL(id string) (*repl, error) {
	replMu.Lock()
	defer replMu.Unlock()
	if id == "" {
		replSeq++
		id = "r" + strconv.Itoa(replSeq)
	}
	if r, ok := repls[id]; ok && r.alive {
		r.lastUse.Store(time.Now().UnixNano())
		return r, nil
	}
	if aliveReplCount() >= maxSessions {
		return nil, errCapacity
	}

	// Non-interactive shell (no prompt), on a PTY (no hidden buffering).
	c := exec.Command(shell)
	c.Env = append(os.Environ(), "TERM=dumb", "PS1=", "PS2=")
	ptmx, err := pty.Start(c)
	if err != nil {
		return nil, err
	}
	mkA, mkB := randID(6), randID(6)
	r := &repl{
		id:     id,
		ptmx:   ptmx,
		cmd:    c,
		rd:     bufio.NewReader(ptmx),
		mkA:    mkA,
		mkB:    mkB,
		marker: mkA + mkB,
		alive:  true,
	}
	r.lastUse.Store(time.Now().UnixNano())
	// First turn turns off terminal echo so later commands aren't mirrored into
	// the output; its own noise is swallowed by syncing on the marker.
	if _, _, _, err := r.run("stty -echo 2>/dev/null", 5*time.Second); err != nil {
		r.close()
		return nil, err
	}
	repls[id] = r
	return r, nil
}

// run feeds one input to the shell and collects everything it prints until the
// command finishes, returning clean output and the exit code.
func (r *repl) run(input string, timeout time.Duration) (out string, exit int, timedOut bool, err error) {
	r.lastUse.Store(time.Now().UnixNano())
	r.mu.Lock()
	defer r.mu.Unlock()

	// Send the command, then print the marker (assembled from two halves) with
	// the real exit status, so the echoed command line never carries the marker.
	script := input + "\nprintf '%s%s %d\\n' '" + r.mkA + "' '" + r.mkB + "' \"$?\"\n"
	_ = r.ptmx.SetReadDeadline(time.Now().Add(timeout))
	defer r.ptmx.SetReadDeadline(time.Time{})
	if _, err = io.WriteString(r.ptmx, script); err != nil {
		return "", -1, false, err
	}

	var b strings.Builder
	for {
		line, readErr := r.rd.ReadString('\n')
		if i := strings.Index(line, r.marker); i >= 0 {
			fields := strings.Fields(line[i+len(r.marker):])
			code := 0
			if len(fields) >= 1 {
				code, _ = strconv.Atoi(fields[0])
			}
			return clean(b.String()), code, false, nil
		}
		b.WriteString(line)
		if readErr != nil {
			if os.IsTimeout(readErr) {
				return clean(b.String()), -1, true, nil
			}
			r.alive = false
			return clean(b.String()), -1, false, readErr
		}
	}
}

// clean normalises PTY line endings for a chat-friendly payload.
func clean(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

func (r *repl) close() {
	if r.ptmx != nil {
		r.ptmx.Close()
	}
	if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	r.alive = false
}

// ---- HTTP ----

type runReq struct {
	Session    string `json:"session"`
	Input      string `json:"input"`
	TimeoutSec int    `json:"timeout_sec"`
}
type runResp struct {
	Session string `json:"session"`
	Output  string `json:"output"`
	Exit    int    `json:"exit"`
	Timeout bool   `json:"timeout,omitempty"`
	Error   string `json:"error,omitempty"`
}

func handleRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "POST or GET only", http.StatusMethodNotAllowed)
		return
	}
	body, err := effectiveBody(r)
	if err != nil {
		http.Error(w, "invalid base64url in p", http.StatusBadRequest)
		return
	}
	var req runReq
	if json.Unmarshal(body, &req) != nil || req.Input == "" {
		http.Error(w, `body must be JSON {"input":"...","session":"optional"}`, http.StatusBadRequest)
		return
	}
	timeout := 60 * time.Second
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
	}

	rp, err := getOrCreateREPL(req.Session)
	if err == errCapacity {
		http.Error(w, "too many sessions", http.StatusTooManyRequests)
		return
	}
	if err != nil {
		writeJSON(w, runResp{Error: "start shell: " + err.Error(), Exit: -1})
		return
	}
	out, exit, timedOut, err := rp.run(req.Input, timeout)
	resp := runResp{Session: rp.id, Output: out, Exit: exit, Timeout: timedOut}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, resp)
}

// handleRunSession deletes a conversational session: DELETE /run/{id}
func handleRunSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "DELETE only", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/run/")
	replMu.Lock()
	rp := repls[id]
	delete(repls, id)
	replMu.Unlock()
	if rp == nil {
		http.Error(w, "no such session", http.StatusNotFound)
		return
	}
	rp.close()
	w.WriteHeader(http.StatusNoContent)
}
