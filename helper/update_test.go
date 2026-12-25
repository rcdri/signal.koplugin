package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.3", "0.2", true}, {"0.2", "0.2", false}, {"0.2", "0.3", false}, {"0.10", "0.9", true},
		{"0.2.1", "0.2", true}, {"0.2", "0.2.0", false}, {"1.0", "1.0-beta.1", true},
		{"1.0-beta.1", "1.0", false}, {"0.1", "dev", true},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%s, %s) = %v", c.a, c.b, got)
		}
	}
	if parseVersion("../x") != nil || parseVersion("") != nil {
		t.Error("parseVersion accepted nonsense")
	}
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, text := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(text))
	}
	_ = z.Close()
	return b.Bytes()
}

func TestUpdater(t *testing.T) {
	good := map[string]string{
		"signal.koplugin/_meta.lua":            `return { version = "0.3" }`,
		"signal.koplugin/bin/sig-helper-armhf": "program",
	}
	with := func(name, text string) map[string]string {
		m := map[string]string{name: text}
		for k, v := range good {
			if _, ok := m[k]; !ok {
				m[k] = v
			}
		}
		return m
	}
	for _, c := range []struct {
		name, want, wantErr string
		files               map[string]string
		damaged             bool
	}{
		{name: "good", want: "0.3", files: good},
		{name: "damaged", want: "0.3", files: good, damaged: true, wantErr: "checksum"},
		{name: "other version", want: "0.3", files: with("signal.koplugin/_meta.lua", `version = "0.1"`), wantErr: "expected version"},
		{name: "outside the folder", want: "0.3", files: with("signal.koplugin/../../evil", "x"), wantErr: "unexpected file"},
		{name: "another folder", want: "0.3", files: with("other/x", "x"), wantErr: "unexpected file"},
		{name: "moved on", want: "0.2.5", files: good, wantErr: "check again"},
	} {
		t.Run(c.name, func(t *testing.T) {
			data := makeZip(t, c.files)
			sum := sha256.Sum256(data)
			if c.damaged {
				data[len(data)/2] ^= 1
			}
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/latest":
					_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.3", "assets": []any{
						map[string]any{"name": "signal.koplugin-v0.3.zip", "size": len(data), "browser_download_url": srv.URL + "/moved"},
						map[string]any{"name": "SHA256SUMS", "browser_download_url": srv.URL + "/sums"},
					}})
				case "/moved":
					http.Redirect(w, r, "/zip", http.StatusFound)
				case "/zip":
					_, _ = w.Write(data)
				case "/sums":
					_, _ = w.Write([]byte(hex.EncodeToString(sum[:]) + "  signal.koplugin-v0.3.zip\n"))
				}
			}))
			defer srv.Close()
			oldAPI := updateAPI
			updateAPI, updateAllowHTTP = srv.URL+"/latest", true
			defer func() { updateAPI, updateAllowHTTP = oldAPI, false }()

			dir := filepath.Join(t.TempDir(), "work")
			code := runUpdater("download", dir, "0.2", c.want)
			var st updateStatus
			b, _ := os.ReadFile(filepath.Join(dir, "status.json"))
			if err := json.Unmarshal(b, &st); err != nil {
				t.Fatal(err)
			}
			if c.wantErr != "" {
				if code == 0 || st.State != "error" || !strings.Contains(st.Error, c.wantErr) {
					t.Fatalf("code %d, status %+v", code, st)
				}
				if _, err := os.Stat(filepath.Join(dir, "new")); err == nil {
					t.Fatal("left files to install behind")
				}
				return
			}
			if code != 0 || st.State != "ready" || !st.Newer || !slices.Contains(st.Files, "bin/sig-helper-armhf") {
				t.Fatalf("code %d, status %+v", code, st)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "new", "bin", "sig-helper-armhf")); string(b) != "program" {
				t.Fatalf("unpacked %q", b)
			}
		})
	}
}

func TestUpdaterNeedsHTTPS(t *testing.T) {
	if _, err := newUpdater(t.TempDir()).get(context.Background(), "http://example.com/"); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatal(err)
	}
}

func TestCheckEmoji(t *testing.T) {
	defaults := []string{":heart:", ":thumbsup:", ":thumbsdown:", ":joy:", ":open_mouth:", ":cry:"}
	names, unknown := checkEmoji(strings.Join(defaults, " "))
	if !slices.Equal(names, defaults) || len(unknown) != 0 {
		t.Fatalf("the defaults changed: %v %v", names, unknown)
	}
	names, unknown = checkEmoji("fire, :Pink_Heart:  🔥 hart_eyes")
	if !slices.Equal(names, []string{":fire:", ":pink_heart:"}) {
		t.Fatalf("names %v", names)
	}
	if len(unknown) != 1 || unknown[0].Name != "hart_eyes" || len(unknown[0].Similar) == 0 {
		t.Fatalf("unknown %+v", unknown)
	}
}
