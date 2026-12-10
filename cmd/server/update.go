package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// repoSlug is the GitHub repository self-update pulls releases from.
const repoSlug = "eduvhc/shell-over-http"

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// fetchLatestRelease returns the newest published (non-pre-release) release.
func fetchLatestRelease(ctx context.Context) (*ghRelease, error) {
	url := "https://api.github.com/repos/" + repoSlug + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "shell-over-http-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github api: %s", resp.Status)
	}
	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	if rel.TagName == "" {
		return nil, errors.New("release has no tag_name")
	}
	return &rel, nil
}

// runUpdate checks GitHub for the latest release and, unless checkOnly, replaces
// the running binary with it. The download's SHA-256 is verified against the
// release's SHA256SUMS before anything is replaced, so a failed, partial, or
// tampered download never overwrites the installed binary (fail-safe).
func runUpdate(checkOnly bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	rel, err := fetchLatestRelease(ctx)
	if err != nil {
		return err
	}

	fmt.Printf("current: %s\nlatest:  %s\n", version, rel.TagName)
	if version != "dev" && !versionNewer(rel.TagName, version) {
		fmt.Println("already up to date.")
		return nil
	}
	if checkOnly {
		fmt.Printf("a newer version is available: run `%s update`\n", filepath.Base(os.Args[0]))
		return nil
	}

	assetName := fmt.Sprintf("shell-over-http_%s_%s_%s", rel.TagName, runtime.GOOS, runtime.GOARCH)
	var assetURL, sumsURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case assetName:
			assetURL = a.URL
		case "SHA256SUMS":
			sumsURL = a.URL
		}
	}
	if assetURL == "" {
		return fmt.Errorf("no release asset for %s/%s (looked for %s)", runtime.GOOS, runtime.GOARCH, assetName)
	}
	if sumsURL == "" {
		return errors.New("release has no SHA256SUMS; refusing to update unverified")
	}

	fmt.Printf("downloading %s ...\n", assetName)
	bin, err := download(ctx, assetURL)
	if err != nil {
		return err
	}

	sums, err := download(ctx, sumsURL)
	if err != nil {
		return fmt.Errorf("fetch SHA256SUMS: %w", err)
	}
	want, ok := sumFor(sums, assetName)
	if !ok {
		return fmt.Errorf("no checksum for %s in SHA256SUMS", assetName)
	}
	got := fmt.Sprintf("%x", sha256.Sum256(bin))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("checksum mismatch for %s:\n  got  %s\n  want %s", assetName, got, want)
	}
	fmt.Println("checksum verified.")

	if err := replaceSelf(bin); err != nil {
		return err
	}
	fmt.Printf("updated to %s. restart shell-over-http to run it.\n", rel.TagName)
	return nil
}

// download fetches a URL into memory (capped) with the request context.
func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "shell-over-http-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 100<<20)) // 100 MB cap
}

// sumFor parses a sha256sum-style file ("<hex>  <name>") for name's checksum. The
// name field may be bare, "*name", or a path; it is matched on its base name.
func sumFor(sums []byte, name string) (string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 {
			n := strings.TrimPrefix(f[len(f)-1], "*")
			if filepath.Base(n) == name {
				return f[0], true
			}
		}
	}
	return "", false
}

// replaceSelf atomically swaps the running executable for new bytes. It writes a
// temp file beside the current binary, flushes it, matches the binary's mode, then
// renames it over the original — atomic on a single filesystem. The bytes are
// already checksum-verified and the original is untouched until the rename, so any
// failure leaves the existing install intact. Unix only: renaming over a running
// binary is fine because the running process keeps the old inode open.
func replaceSelf(bin []byte) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}

	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".shell-over-http.new-*")
	if err != nil {
		return fmt.Errorf("cannot write to %s (need write permission there; try sudo or SOH_INSTALL_DIR): %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // harmless no-op once the rename succeeds

	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	mode := os.FileMode(0o755)
	if fi, err := os.Stat(exe); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}

	if err := os.Rename(tmpName, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	return nil
}

// versionNewer reports whether tag (e.g. "v1.2.0") is a newer release than cur.
func versionNewer(tag, cur string) bool {
	return cmpSemver(tag, cur) > 0
}

func cmpSemver(a, b string) int {
	pa, pb := parseSemver(a), parseSemver(b)
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] > pb[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

// parseSemver extracts MAJOR.MINOR.PATCH from a tag, ignoring a leading "v" and
// any -prerelease/+build suffix. Missing or non-numeric parts count as 0.
func parseSemver(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, p := range strings.SplitN(v, ".", 3) {
		if i > 2 {
			break
		}
		n, _ := strconv.Atoi(p)
		out[i] = n
	}
	return out
}

// notifyIfOutdated prints a one-line notice to stderr when a newer release exists.
// It is best-effort: a short timeout and all errors swallowed, so it can never
// delay or break startup. Disable with SHELL_HTTP_NO_UPDATE_CHECK=1.
func notifyIfOutdated() {
	if version == "dev" || os.Getenv("SHELL_HTTP_NO_UPDATE_CHECK") != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rel, err := fetchLatestRelease(ctx)
	if err != nil || rel == nil {
		return
	}
	if versionNewer(rel.TagName, version) {
		fmt.Fprintf(os.Stderr, "A new version is available: %s (you have %s). Run `shell-over-http update`.\n", rel.TagName, version)
	}
}
