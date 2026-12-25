package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestEmojiNames(t *testing.T) {
	in := "Hi 👍 ❤️ 👨‍👩‍👧 🇵🇹 1️⃣ ©"
	names := emojiToNames(in)
	if names != "Hi :thumbsup: :heart: :family_man_woman_girl: :flag_for_portugal: :one: ©" {
		t.Fatalf("emojiToNames: %q", names)
	}
	if back := namesToEmoji(":thumbsup: :heart: :nonexistent: 10:30"); back != "👍 ❤️ :nonexistent: 10:30" {
		t.Fatalf("namesToEmoji: %q", back)
	}
}

func TestIDs(t *testing.T) {
	u := uuid.New()
	id := msgID(u, 1700000000123)
	pu, ts, err := parseMsgID(id)
	if err != nil || pu != u || ts != 1700000000123 {
		t.Fatalf("parseMsgID(%q) = %v %v %v", id, pu, ts, err)
	}
	if isGroupChat(u.String()) || !isGroupChat("ZGVtby1ib29rLWNsdWItZ3JvdXAtaWRlbnRpZmllcjAxMjM0NQ==") || isGroupChat("PNI:"+u.String()) {
		t.Fatal("isGroupChat")
	}
}

func TestPreview(t *testing.T) {
	m := &Msg{Kind: "media", Text: "look", Media: []Media{{Kind: "image"}}}
	if p := m.Preview(); p != "[Photo] look" {
		t.Fatal(p)
	}
	if p := (&Msg{Kind: "deleted"}).Preview(); p != "This message was deleted" {
		t.Fatal(p)
	}
	if fmtDuration(604800) != "1 week" || fmtDuration(3600*8) != "8 hours" || fmtDuration(30) != "30 seconds" {
		t.Fatal("fmtDuration")
	}
}

func TestScaleImage(t *testing.T) {
	// left half red, right half fully transparent (like a sticker)
	src := image.NewNRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 200; x++ {
			src.Set(x, y, color.NRGBA{220, 20, 20, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, src); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "in")
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, inColor := range []bool{false, true} {
		out, err := scaleImage(path, 100, inColor)
		if err != nil {
			t.Fatal(err)
		}
		img, format, err := image.Decode(bytes.NewReader(out))
		if err != nil || format != "jpeg" {
			t.Fatal(format, err)
		}
		if s := img.Bounds().Size(); s != image.Pt(100, 50) {
			t.Fatalf("inColor=%v: size %v", inColor, s)
		}
		if _, isGray := img.(*image.Gray); isGray == inColor {
			t.Fatalf("inColor=%v: got %T", inColor, img)
		}
		r, g, _, _ := img.At(20, 25).RGBA()
		if isRed := r>>8 > 190 && g>>8 < 60; isRed != inColor {
			t.Fatalf("inColor=%v: photo pixel %v", inColor, img.At(20, 25))
		}
		if r, g, b, _ := img.At(80, 25).RGBA(); min(r, g, b)>>8 < 245 {
			t.Fatalf("inColor=%v: transparent pixel %v isn't white", inColor, img.At(80, 25))
		}
	}
}
