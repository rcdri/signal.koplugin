package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-signal/pkg/signalmeow"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
)

var mediaLock sync.Mutex // one download/decode at a time keeps memory use low

var errNotReady = errors.New("downloading; try again soon")

// background downloads started by cachedOnly requests
var (
	bgMu   sync.Mutex
	bgBusy = map[string]bool{}
)

// Photos bigger than this aren't fetched automatically for inline previews.
const autoDownloadMax = 8 << 20

const maxMediaBytes = 100 << 20

// Media returns attachment idx of a message. With maxDim > 0, images are
// scaled to fit maxDim×maxDim and returned as JPEG: grayscale (smaller, for
// black and white e-ink), or color if inColor is set.
func (a *App) Media(ctx context.Context, chat, id string, idx, maxDim int, inColor, cachedOnly bool) ([]byte, string, error) {
	m := a.findMsg(ctx, chat, id)
	if m == nil || idx < 0 || idx >= len(m.Media) {
		return nil, "", errors.New("no such attachment")
	}
	md := m.Media[idx]
	mime := md.Mime
	if mime == "" {
		mime = "application/octet-stream"
	}
	// Signal's GIFs are usually MP4 videos
	isImage := (md.Kind == "image" || md.Kind == "sticker" || md.Kind == "gif") && !strings.HasPrefix(mime, "video/")
	if maxDim > 0 && !isImage {
		maxDim = 0
	}
	dir := filepath.Join(a.dataDir, "media")
	_ = os.MkdirAll(dir, 0o700)
	orig := filepath.Join(dir, mediaName(m, idx))
	scaled := orig + "-" + strconv.Itoa(maxDim)
	if inColor {
		scaled += "-color"
	}
	scaled += ".jpg"

	if cachedOnly {
		if maxDim > 0 {
			if b, err := os.ReadFile(scaled); err == nil {
				return b, "image/jpeg", nil
			}
		}
		if _, err := os.Stat(orig); err != nil {
			if md.Size > autoDownloadMax {
				return nil, "", errors.New("too large for a preview")
			}
			a.backgroundFetch(m, idx, maxDim, inColor)
			return nil, "", errNotReady
		}
		if !mediaLock.TryLock() { // don't make the plugin wait for someone else's download
			a.backgroundFetch(m, idx, maxDim, inColor)
			return nil, "", errNotReady
		}
	} else {
		mediaLock.Lock()
	}
	defer mediaLock.Unlock()
	if maxDim > 0 {
		if b, err := os.ReadFile(scaled); err == nil {
			return b, "image/jpeg", nil
		}
	}
	if _, err := os.Stat(orig); err != nil {
		if a.demo {
			if err := demoMedia(m, idx, orig); err != nil {
				return nil, "", err
			}
		} else if err := a.download(ctx, m, idx, orig); err != nil {
			return nil, "", err
		}
	}
	if maxDim > 0 {
		b, err := scaleImage(orig, maxDim, inColor)
		if err == nil {
			// renamed into place: previews are read without the lock
			if err := os.WriteFile(scaled+".tmp", b, 0o600); err == nil {
				_ = os.Rename(scaled+".tmp", scaled)
			}
			return b, "image/jpeg", nil
		}
		a.log.Warn().Err(err).Msg("Image scaling failed; sending original")
	}
	b, err := os.ReadFile(orig)
	return b, mime, err
}

// mediaName is the cache file name of an attachment; scaled copies add a suffix.
func mediaName(m *Msg, idx int) string {
	key := sha256.Sum256([]byte(m.Chat + "|" + m.ID + "|" + strconv.Itoa(idx)))
	return hex.EncodeToString(key[:12])
}

// forgetMedia deletes the cached files of a message that is going away.
func (a *App) forgetMedia(m *Msg) {
	for i := range m.Media {
		files, _ := filepath.Glob(filepath.Join(a.dataDir, "media", mediaName(m, i)) + "*")
		for _, f := range files {
			_ = os.Remove(f)
		}
	}
}

// sweepMedia deletes cached files that no message refers to any more, and
// unfinished downloads. Only for startup, before anything is downloading.
func (a *App) sweepMedia() {
	dir := filepath.Join(a.dataDir, "media")
	files, err := os.ReadDir(dir)
	if err != nil || len(files) == 0 {
		return
	}
	keep := map[string]bool{}
	for _, m := range a.st.MsgsWithMedia(a.ctx, "") {
		for i := range m.Media {
			keep[mediaName(m, i)] = true
		}
	}
	for _, f := range files {
		name, _, _ := strings.Cut(f.Name(), "-")
		if !keep[name] || strings.HasSuffix(f.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}

// backgroundFetch downloads (and scales) an attachment, then tells the plugin.
func (a *App) backgroundFetch(m *Msg, idx, maxDim int, inColor bool) {
	key := m.Chat + "|" + m.ID + "|" + strconv.Itoa(idx)
	bgMu.Lock()
	if bgBusy[key] {
		bgMu.Unlock()
		return
	}
	bgBusy[key] = true
	bgMu.Unlock()
	go func() {
		defer func() {
			bgMu.Lock()
			delete(bgBusy, key)
			bgMu.Unlock()
		}()
		if _, _, err := a.Media(a.ctx, m.Chat, m.ID, idx, maxDim, inColor, false); err != nil {
			a.log.Debug().Err(err).Str("msg", m.ID).Msg("Preview download failed")
			return
		}
		cur := a.findMsg(a.ctx, m.Chat, m.ID)
		if cur == nil || len(cur.Media) == 0 {
			a.forgetMedia(m) // deleted while it was downloading
			return
		}
		a.names.fill(cur)
		a.bus.Publish(Event{Type: "media", Chat: m.Chat, Msg: cur})
	}()
}

func (a *App) download(ctx context.Context, m *Msg, idx int, dest string) error {
	raw, err := a.st.GetAtts(ctx, m.Chat, m.ID)
	if err != nil || len(raw) == 0 {
		return errors.New("attachment details missing")
	}
	var atts []storedAtt
	if err := json.Unmarshal(raw, &atts); err != nil || idx >= len(atts) {
		return errors.New("attachment details missing")
	}
	var ptr signalpb.AttachmentPointer
	if err := proto.Unmarshal(atts[idx].P, &ptr); err != nil {
		return err
	}
	if ptr.GetSize() > maxMediaBytes {
		return fmt.Errorf("file too large (%d MB)", ptr.GetSize()>>20)
	}
	if a.client() == nil {
		return errors.New("not linked")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	tmp, err := os.CreateTemp(filepath.Dir(dest), "dl-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = signalmeow.DownloadAttachmentWithPointer(ctx, &ptr, atts[idx].H, tmp)
	if err != nil && strings.Contains(err.Error(), "allocate") && ptr.GetSize() <= 32<<20 {
		// Some filesystems (FAT on old kernels) refuse pre-allocation: download into memory instead.
		a.log.Warn().Err(err).Msg("Download to file failed; retrying in memory")
		var data []byte
		if data, err = signalmeow.DownloadAttachmentWithPointer(ctx, &ptr, atts[idx].H, nil); err == nil {
			if _, err = tmp.Seek(0, io.SeekStart); err == nil {
				if err = tmp.Truncate(0); err == nil {
					_, err = tmp.Write(data)
				}
			}
		}
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if errors.Is(err, signalmeow.ErrAttachmentNotFound) {
			return errors.New("this attachment has expired on Signal's servers")
		}
		return err
	}
	return os.Rename(tmp.Name(), dest)
}

func scaleImage(path string, maxDim int, inColor bool) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if int64(cfg.Width)*int64(cfg.Height) > 40_000_000 { // int is 32 bits on the Kindle
		return nil, errors.New("image too large")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	src, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > maxDim || h > maxDim {
		if w >= h {
			h, w = max(1, h*maxDim/w), maxDim
		} else {
			w, h = max(1, w*maxDim/h), maxDim
		}
	}
	var dst draw.Image
	if r := image.Rect(0, 0, w, h); inColor {
		dst = image.NewRGBA(r)
	} else {
		dst = image.NewGray(r)
	}
	// Transparent stickers: paint white first
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
