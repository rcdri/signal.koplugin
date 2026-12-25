package main

// The plugin's updater. KOReader's own HTTPS doesn't check certificates, which
// isn't good enough for fetching a program to run, so the helper finds,
// downloads and checks releases. It runs as a separate process for this
// (sig-helper -update check|download); the plugin then swaps the files.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// variables only so that tests and demo builds can use another server
var (
	updateAPI       = "https://api.github.com/repos/rcdri/signal.koplugin/releases/latest"
	updateAllowHTTP = false
)

const (
	updateRoot     = "signal.koplugin/" // folder inside the zip
	updateMaxZip   = 100 << 20
	updateMaxFiles = 200
	updateMaxSize  = 300 << 20 // unpacked
	updateStall    = 60 * time.Second
)

// updateStatus is what the plugin reads (as JSON) to follow the updater.
type updateStatus struct {
	State   string   `json:"state"` // working, ready, error
	Version string   `json:"version,omitempty"`
	Newer   bool     `json:"newer,omitempty"`
	Size    int64    `json:"size,omitempty"`
	Done    int64    `json:"done,omitempty"`
	Files   []string `json:"files,omitempty"` // unpacked, relative to dir/new
	Error   string   `json:"error,omitempty"`
}

type ghRelease struct {
	Tag    string `json:"tag_name"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

type updater struct {
	dir  string // work folder: status.json, and new/ with the unpacked release
	http *http.Client
}

func newUpdater(dir string) *updater {
	return &updater{dir: dir, http: &http.Client{
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 5 {
				return errors.New("too many redirects")
			}
			return checkUpdateURL(r.URL.String())
		},
	}}
}

func checkUpdateURL(u string) error {
	if !strings.HasPrefix(u, "https://") && !updateAllowHTTP {
		return errors.New("refusing a download that isn't HTTPS")
	}
	return nil
}

// runUpdater does what -update asks for and returns the exit code.
func runUpdater(action, dir, current, want string) int {
	if dir == "" {
		fmt.Fprintln(os.Stderr, "-update needs -update-dir")
		return 2
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	u := newUpdater(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var st updateStatus
	var err error
	switch action {
	case "check":
		st, _, err = u.check(ctx, current)
	case "download":
		st, err = u.download(ctx, current, want)
	default:
		err = errors.New("unknown -update action")
	}
	st.State = "ready"
	if err != nil {
		st = updateStatus{State: "error", Error: friendlyUpdateError(err)}
		fmt.Fprintln(os.Stderr, "update:", err)
	}
	if werr := u.report(st); werr != nil {
		fmt.Fprintln(os.Stderr, "update:", werr)
		return 1
	}
	if err != nil {
		return 1
	}
	return 0
}

func friendlyUpdateError(err error) string {
	s := err.Error()
	switch {
	case strings.Contains(s, "certificate"):
		return "GitHub's certificate couldn't be verified. Check the date and time."
	case strings.Contains(s, "no such host"), strings.Contains(s, "network is unreachable"),
		strings.Contains(s, "server misbehaving"), strings.Contains(s, "connection refused"):
		return "Can't reach GitHub. Check the Wi-Fi."
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "The connection is too slow or was lost."
	case strings.Contains(s, "no space left"):
		return "There isn't enough free space."
	}
	return s
}

func (u *updater) report(st updateStatus) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dest := filepath.Join(u.dir, "status.json")
	if err := os.WriteFile(dest+".tmp", b, 0o644); err != nil {
		return err
	}
	return os.Rename(dest+".tmp", dest)
}

// get starts a request that is given up when no data arrives for a while.
func (u *updater) get(ctx context.Context, url string) (io.ReadCloser, error) {
	if err := checkUpdateURL(url); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("User-Agent", "signal.koplugin")
	body := &stallReader{cancel: cancel, timer: time.AfterFunc(updateStall, cancel)}
	resp, err := u.http.Do(req)
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	body.ReadCloser = resp.Body
	if resp.StatusCode != http.StatusOK {
		_ = body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, errors.New("no release found on GitHub")
		case http.StatusForbidden, http.StatusTooManyRequests:
			return nil, errors.New("GitHub is refusing requests for now; try again in an hour")
		}
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	return body, nil
}

type stallReader struct {
	io.ReadCloser
	cancel context.CancelFunc
	timer  *time.Timer
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	if n > 0 {
		s.timer.Reset(updateStall)
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.timer.Stop()
	s.cancel()
	if s.ReadCloser != nil {
		return s.ReadCloser.Close()
	}
	return nil
}

func (u *updater) getSmall(ctx context.Context, url string) ([]byte, error) {
	r, err := u.get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, 1<<20))
}

func (u *updater) check(ctx context.Context, current string) (updateStatus, *ghRelease, error) {
	b, err := u.getSmall(ctx, updateAPI)
	if err != nil {
		return updateStatus{}, nil, err
	}
	var rel ghRelease
	if err := json.Unmarshal(b, &rel); err != nil {
		return updateStatus{}, nil, fmt.Errorf("unexpected answer from GitHub: %w", err)
	}
	v := strings.TrimPrefix(rel.Tag, "v")
	if parseVersion(v) == nil {
		return updateStatus{}, nil, fmt.Errorf("unexpected release name %q", rel.Tag)
	}
	st := updateStatus{Version: v, Newer: newerVersion(v, current)}
	for _, a := range rel.Assets {
		if a.Name == updateZipName(v) {
			st.Size = a.Size
		}
	}
	return st, &rel, nil
}

func updateZipName(version string) string { return "signal.koplugin-v" + version + ".zip" }

// download fetches release want, checks it against its published checksum and
// unpacks it into dir/new.
func (u *updater) download(ctx context.Context, current, want string) (updateStatus, error) {
	st, rel, err := u.check(ctx, current)
	if err != nil {
		return st, err
	}
	if st.Version != want {
		return st, fmt.Errorf("the latest release is now %s; check again", st.Version)
	}
	var zipURL, sumsURL string
	for _, a := range rel.Assets {
		switch a.Name {
		case updateZipName(want):
			zipURL = a.URL
		case "SHA256SUMS":
			sumsURL = a.URL
		}
	}
	if zipURL == "" || sumsURL == "" {
		return st, errors.New("this release has no plugin download")
	}
	sums, err := u.getSmall(ctx, sumsURL)
	if err != nil {
		return st, err
	}
	sum := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == updateZipName(want) {
			sum = strings.ToLower(f[0])
		}
	}
	if len(sum) != 64 {
		return st, errors.New("this release has no checksum")
	}

	zipPath := filepath.Join(u.dir, "release.zip")
	defer os.Remove(zipPath)
	got, err := u.fetchZip(ctx, zipURL, zipPath, st)
	if err != nil {
		return st, err
	}
	if got != sum {
		return st, errors.New("the download is damaged (wrong checksum); try again")
	}
	dest := filepath.Join(u.dir, "new")
	if err := os.RemoveAll(dest); err != nil {
		return st, err
	}
	if st.Files, err = unpackRelease(zipPath, dest); err != nil {
		_ = os.RemoveAll(dest)
		return st, err
	}
	meta, err := os.ReadFile(filepath.Join(dest, "_meta.lua"))
	if err != nil || !bytes.Contains(meta, []byte(`version = "`+want+`"`)) {
		_ = os.RemoveAll(dest)
		return st, errors.New("the download isn't the expected version")
	}
	return st, nil
}

func (u *updater) fetchZip(ctx context.Context, url, dest string, st updateStatus) (string, error) {
	r, err := u.get(ctx, url)
	if err != nil {
		return "", err
	}
	defer r.Close()
	f, err := os.Create(dest)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st.State = "working"
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var last time.Time
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			st.Done += int64(n)
			if st.Done > updateMaxZip {
				return "", errors.New("the download is too large")
			}
			h.Write(buf[:n])
			if _, err := f.Write(buf[:n]); err != nil {
				return "", err
			}
			if time.Since(last) > time.Second {
				last = time.Now()
				_ = u.report(st)
			}
		}
		if rerr == io.EOF {
			break
		} else if rerr != nil {
			return "", rerr
		}
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// unpackRelease extracts the plugin folder of a release zip and lists its files.
func unpackRelease(zipPath, dest string) ([]string, error) {
	z, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	if len(z.File) > updateMaxFiles {
		return nil, errors.New("too many files in the download")
	}
	var files []string
	left := int64(updateMaxSize)
	for _, zf := range z.File {
		if strings.HasSuffix(zf.Name, "/") {
			continue
		}
		name, ok := strings.CutPrefix(zf.Name, updateRoot)
		if !ok || !filepath.IsLocal(name) || path.Clean(name) != name || strings.ContainsAny(name, "\\\n") ||
			strings.HasPrefix(name, ".") || !zf.Mode().IsRegular() {
			return nil, fmt.Errorf("unexpected file in the download: %q", zf.Name)
		}
		n, err := unpackFile(zf, filepath.Join(dest, name), left)
		if err != nil {
			return nil, err
		}
		left -= n
		files = append(files, name)
	}
	return files, nil
}

func unpackFile(zf *zip.File, dest string, limit int64) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, err
	}
	r, err := zf.Open()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644|zf.Mode().Perm()&0o111)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if err == nil && n > limit {
		err = errors.New("the download is too large")
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// parseVersion splits 1.2.3 or 1.2.3-beta.1; nil if it isn't a version.
func parseVersion(v string) []int {
	v, _, _ = strings.Cut(v, "-")
	var out []int
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// newerVersion tells if version a comes after b. Anything comes after a
// version that can't be read (such as "dev"), and 1.0 comes after 1.0-beta.
func newerVersion(a, b string) bool {
	va, vb := parseVersion(a), parseVersion(b)
	if vb == nil {
		return true
	}
	for i := 0; i < max(len(va), len(vb)); i++ {
		var x, y int
		if i < len(va) {
			x = va[i]
		}
		if i < len(vb) {
			y = vb[i]
		}
		if x != y {
			return x > y
		}
	}
	return strings.Contains(b, "-") && !strings.Contains(a, "-")
}
