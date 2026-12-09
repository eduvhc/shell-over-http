package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Exposer turns a local loopback port into a public (or tailnet) URL by driving
// a tunnel provider's CLI. Implementations are thin wrappers: they shell out to
// the provider, extract the URL it prints, and keep the tunnel alive until
// Close. Adding a provider means adding one type that satisfies this interface
// and one line in newExposer.
type Exposer interface {
	// Name is the provider's short id, as used on the -expose flag.
	Name() string
	// Expose starts the tunnel to 127.0.0.1:port and returns the public URL.
	// The passed context cancels the underlying process on shutdown.
	Expose(ctx context.Context, port int) (publicURL string, err error)
	// Close tears the tunnel down. Safe to call even if Expose failed.
	Close() error
}

// newExposer maps a provider id to its implementation. "" and "none" mean no
// tunnel (local only).
func newExposer(id string) (Exposer, error) {
	switch strings.ToLower(id) {
	case "", "none", "local":
		return noneExposer{}, nil
	case "cloudflare", "cloudflared":
		return &cloudflaredExposer{}, nil
	case "ngrok":
		return &ngrokExposer{}, nil
	case "tailscale", "funnel":
		return &tailscaleExposer{}, nil
	default:
		return nil, fmt.Errorf("unknown exposer %q (want: none, cloudflare, ngrok, tailscale)", id)
	}
}

// ---- none ----

type noneExposer struct{}

func (noneExposer) Name() string                                { return "none" }
func (noneExposer) Expose(context.Context, int) (string, error) { return "", nil }
func (noneExposer) Close() error                                { return nil }

// ---- helpers ----

func mustCLI(name, install string) error {
	if _, err := exec.LookPath(name); err != nil {
		return fmt.Errorf("%q not found on PATH. Install it first: %s", name, install)
	}
	return nil
}

// scanForURL reads r line by line until re matches or the context/deadline
// ends, returning the first capture. It keeps draining r afterwards (via the
// caller's goroutine) so the child never blocks on a full pipe.
func scanForURL(ctx context.Context, r io.Reader, re *regexp.Regexp, timeout time.Duration) (string, error) {
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			if m := re.FindString(sc.Text()); m != "" {
				select {
				case found <- m:
				default:
				}
			}
		}
	}()
	select {
	case u := <-found:
		return u, nil
	case <-time.After(timeout):
		return "", fmt.Errorf("timed out after %s waiting for the tunnel URL", timeout)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ---- cloudflare (quick tunnel via cloudflared) ----

var cfURLRe = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)

type cloudflaredExposer struct{ cmd *exec.Cmd }

func (*cloudflaredExposer) Name() string { return "cloudflare" }

func (e *cloudflaredExposer) Expose(ctx context.Context, port int) (string, error) {
	if err := mustCLI("cloudflared", "https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/"); err != nil {
		return "", err
	}
	// A quick tunnel needs no account: cloudflared prints a *.trycloudflare.com URL.
	e.cmd = exec.CommandContext(ctx, "cloudflared", "tunnel",
		"--url", fmt.Sprintf("http://127.0.0.1:%d", port))
	stderr, err := e.cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := e.cmd.Start(); err != nil {
		return "", err
	}
	return scanForURL(ctx, stderr, cfURLRe, 30*time.Second)
}

func (e *cloudflaredExposer) Close() error {
	if e.cmd != nil && e.cmd.Process != nil {
		return e.cmd.Process.Kill()
	}
	return nil
}

// ---- ngrok ----

type ngrokExposer struct{ cmd *exec.Cmd }

func (*ngrokExposer) Name() string { return "ngrok" }

func (e *ngrokExposer) Expose(ctx context.Context, port int) (string, error) {
	if err := mustCLI("ngrok", "https://ngrok.com/download (and `ngrok config add-authtoken ...`)"); err != nil {
		return "", err
	}
	e.cmd = exec.CommandContext(ctx, "ngrok", "http", strconv.Itoa(port), "--log", "stderr")
	if err := e.cmd.Start(); err != nil {
		return "", err
	}
	// ngrok exposes a local inspection API; poll it for the https tunnel URL.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		if u := ngrokPublicURL(); u != "" {
			return u, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return "", fmt.Errorf("timed out waiting for ngrok tunnel (is the agent authed?)")
}

func ngrokPublicURL() string {
	resp, err := http.Get("http://127.0.0.1:4040/api/tunnels")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var body struct {
		Tunnels []struct {
			PublicURL string `json:"public_url"`
			Proto     string `json:"proto"`
		} `json:"tunnels"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil {
		return ""
	}
	for _, t := range body.Tunnels {
		if t.Proto == "https" {
			return t.PublicURL
		}
	}
	if len(body.Tunnels) > 0 {
		return body.Tunnels[0].PublicURL
	}
	return ""
}

func (e *ngrokExposer) Close() error {
	if e.cmd != nil && e.cmd.Process != nil {
		return e.cmd.Process.Kill()
	}
	return nil
}

// ---- tailscale funnel ----

type tailscaleExposer struct{ port int }

func (*tailscaleExposer) Name() string { return "tailscale" }

func (e *tailscaleExposer) Expose(ctx context.Context, port int) (string, error) {
	if err := mustCLI("tailscale", "https://tailscale.com/download (then `tailscale up`, and enable Funnel for the node)"); err != nil {
		return "", err
	}
	e.port = port
	// Funnel proxies the tailnet node's public HTTPS to the local port, in the
	// background so our process keeps owning its own lifecycle.
	out, err := exec.CommandContext(ctx, "tailscale", "funnel", "--bg", strconv.Itoa(port)).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("tailscale funnel failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// Prefer a URL printed by funnel; otherwise derive it from the node's DNS name.
	if u := cfURLRe.FindString(string(out)); u != "" {
		return u, nil
	}
	if u := firstHTTPS(string(out)); u != "" {
		return u, nil
	}
	name, err := tailscaleDNSName(ctx)
	if err != nil {
		return "", err
	}
	return "https://" + name, nil
}

var httpsRe = regexp.MustCompile(`https://[^\s]+`)

func firstHTTPS(s string) string { return httpsRe.FindString(s) }

func tailscaleDNSName(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return "", fmt.Errorf("tailscale status: %w", err)
	}
	var st struct {
		Self struct {
			DNSName string `json:"DNSName"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return "", err
	}
	name := strings.TrimSuffix(st.Self.DNSName, ".")
	if name == "" {
		return "", fmt.Errorf("could not determine tailnet DNS name")
	}
	return name, nil
}

func (e *tailscaleExposer) Close() error {
	// Best-effort: stop serving the funnel for our port.
	_ = exec.Command("tailscale", "funnel", "--bg", strconv.Itoa(e.port), "off").Run()
	_ = exec.Command("tailscale", "funnel", "off").Run()
	return nil
}
