package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"google.golang.org/protobuf/proto"
)

// newTestApp returns an app that isn't linked to an account (its own ID is uuid.Nil).
func newTestApp(t *testing.T) *App {
	t.Helper()
	a, err := NewApp(t.TempDir(), "test", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func textMsg(ts uint64, body string) *signalpb.DataMessage {
	return &signalpb.DataMessage{Timestamp: proto.Uint64(ts), Body: proto.String(body)}
}

func edit(target, ts uint64, body string) *signalpb.EditMessage {
	return &signalpb.EditMessage{TargetSentTimestamp: proto.Uint64(target), DataMessage: textMsg(ts, body)}
}

func TestEdits(t *testing.T) {
	a := newTestApp(t)
	ana := uuid.New()
	chat := ana.String()
	a.handleDataMessage(a.ctx, chat, ana, textMsg(1000, "one"), 0)
	text := func() string { return a.findMsg(a.ctx, chat, msgID(ana, 1000)).Text }

	a.handleEdit(a.ctx, chat, ana, edit(1000, 2000, "two"))
	// a second edit points at the first one, not at the original
	a.handleEdit(a.ctx, chat, ana, edit(2000, 3000, "three"))
	if text() != "three" {
		t.Fatalf("after two edits: %q", text())
	}
	a.handleEdit(a.ctx, chat, ana, edit(1000, 2500, "late"))
	if text() != "three" {
		t.Fatalf("an older edit arriving late won: %q", text())
	}
	a.handleDataMessage(a.ctx, chat, ana, textMsg(1000, "one"), 0)
	if text() != "three" {
		t.Fatalf("a duplicate delivery undid the edit: %q", text())
	}
	if _, ts, _ := a.findMsg(a.ctx, chat, msgID(ana, 1000)).target(); ts != 3000 {
		t.Fatalf("target timestamp %d", ts)
	}
	// reactions and deletes use the latest timestamp too
	a.applyReaction(a.ctx, chat, msgID(ana, 3000), ana, "👍", false, 3100)
	if m := a.findMsg(a.ctx, chat, msgID(ana, 1000)); len(m.Reactions) != 1 {
		t.Fatal("reaction to the edited message was lost")
	}
	a.applyDelete(a.ctx, chat, msgID(ana, 3000))
	if m := a.findMsg(a.ctx, chat, msgID(ana, 1000)); m.Kind != "deleted" {
		t.Fatal("delete of the edited message was lost")
	}
}

func TestFailedEditIsUndone(t *testing.T) {
	a := newTestApp(t)
	chat := uuid.NewString()
	ts := time.Now().UnixMilli()
	id := msgID(uuid.Nil, uint64(ts))
	a.storeIncoming(a.ctx, &Msg{ID: id, Chat: chat, TS: ts, Sender: uuid.Nil.String(), FromMe: true, Kind: "text", Text: "before", Status: "sent"}, nil, false)
	if err := a.Edit(chat, id, "after"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ { // not linked, so sending it fails
		if m := a.findMsg(a.ctx, chat, id); m.Text == "before" && !m.Edited && m.Rev == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("still %+v", a.findMsg(a.ctx, chat, id))
}

func TestTimerChangeKeepsMessage(t *testing.T) {
	a := newTestApp(t)
	ana := uuid.New()
	dm := textMsg(5000, "hi")
	dm.ExpireTimer, dm.ExpireTimerVersion = proto.Uint32(3600), proto.Uint32(2)
	a.handleDataMessage(a.ctx, ana.String(), ana, dm, 0)
	msgs, _, _ := a.st.ListMsgs(a.ctx, ana.String(), 10, 0, "")
	if len(msgs) != 2 || msgs[0].Text != "hi" || msgs[1].Kind != "system" {
		t.Fatalf("messages: %+v", msgs)
	}
	if c, _ := a.st.GetChat(a.ctx, ana.String()); c.Unread != 1 || c.Preview != "hi" || c.ExpireTimer != 3600 {
		t.Fatalf("chat: %+v", c)
	}
}

func TestInterruptedSend(t *testing.T) {
	a := newTestApp(t)
	put := func(id, text, status string) {
		_ = a.st.PutMsg(a.ctx, &Msg{ID: id, Chat: "c", TS: 1, FromMe: true, Kind: "text", Text: text, Status: status}, nil)
	}
	put("1", "x", "pending")
	put("2", `"status":"pending"`, "sent")
	a.failInterrupted()
	for id, want := range map[string]string{"1": "failed", "2": "sent"} {
		if m := a.findMsg(a.ctx, "c", id); m.Status != want {
			t.Fatalf("message %s: %s", id, m.Status)
		}
	}
}

func TestMediaFilesGoWithTheirMessage(t *testing.T) {
	a := newTestApp(t)
	dir := filepath.Join(a.dataDir, "media")
	_ = os.MkdirAll(dir, 0o700)
	chat := uuid.NewString()
	add := func(ts int64, expires int64) *Msg {
		m := &Msg{ID: msgID(uuid.Nil, uint64(ts)), Chat: chat, TS: ts, Kind: "media", Media: []Media{{Kind: "image"}, {Kind: "image"}}, ExpiresAt: expires}
		if err := a.st.PutMsg(a.ctx, m, []byte("[]")); err != nil {
			t.Fatal(err)
		}
		for i := range m.Media {
			for _, suffix := range []string{"", "-900-color.jpg"} {
				_ = os.WriteFile(filepath.Join(dir, mediaName(m, i)+suffix), []byte("x"), 0o600)
			}
		}
		return m
	}
	count := func(want int, when string) {
		t.Helper()
		if fs, _ := os.ReadDir(dir); len(fs) != want {
			t.Fatalf("%s: %d files, want %d", when, len(fs), want)
		}
	}
	m1, m2 := add(1000, 0), add(2000, 0)
	add(3000, 0)
	count(12, "start")
	a.applyDelete(a.ctx, chat, m1.ID)
	count(8, "deleted for everyone")
	if err := a.Delete(chat, m2.ID, false); err != nil {
		t.Fatal(err)
	}
	count(4, "deleted here")
	if err := a.ClearChat(a.ctx, chat); err != nil {
		t.Fatal(err)
	}
	count(0, "cleared chat")

	add(4000, 0)
	_ = os.WriteFile(filepath.Join(dir, "0123456789abcdef01234567"), nil, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "dl-123"), nil, 0o600)
	a.sweepMedia()
	count(4, "sweep")
}

func TestPreviewNeverWaits(t *testing.T) {
	a := newTestApp(t)
	dir := filepath.Join(a.dataDir, "media")
	_ = os.MkdirAll(dir, 0o700)
	m := &Msg{ID: "x:1", Chat: "c", TS: 1, Kind: "media", Media: []Media{{Kind: "image", Mime: "image/png"}, {Kind: "gif", Mime: "video/mp4"}}}
	_ = a.st.PutMsg(a.ctx, m, nil)
	_ = os.WriteFile(filepath.Join(dir, mediaName(m, 0)), []byte("not scaled yet"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, mediaName(m, 1)), []byte("mp4"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, mediaName(m, 0)+"-50.jpg"), []byte("scaled"), 0o600)

	mediaLock.Lock() // another attachment is downloading
	if b, _, err := a.Media(a.ctx, "c", m.ID, 0, 50, false, true); err != nil || string(b) != "scaled" {
		mediaLock.Unlock()
		t.Fatal(string(b), err)
	}
	_, _, err := a.Media(a.ctx, "c", m.ID, 0, 60, true, true)
	mediaLock.Unlock()
	if !errors.Is(err, errNotReady) {
		t.Fatal(err)
	}
	if b, mime, err := a.Media(a.ctx, "c", m.ID, 1, 50, false, false); err != nil || mime != "video/mp4" || string(b) != "mp4" {
		t.Fatal(string(b), mime, err)
	}
}

func TestReactUnknownEmoji(t *testing.T) {
	a := newTestApp(t)
	_ = a.st.PutMsg(a.ctx, &Msg{ID: "x:1", Chat: "c", TS: 1, Kind: "text", Text: "hi"}, nil)
	if err := a.React("c", "x:1", ":nosuchemoji:"); err == nil {
		t.Fatal("sent an emoji name as a reaction")
	}
}

func TestHugeImage(t *testing.T) {
	// 65535×65535 overflows a 32-bit int (as on the Kindle)
	path := filepath.Join(t.TempDir(), "x")
	_ = os.WriteFile(path, []byte("GIF89a\xff\xff\xff\xff\x00\x00\x00"), 0o600)
	if _, err := scaleImage(path, 100, false); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatal(err)
	}
}
