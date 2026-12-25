package main

// The voice-note transcript route (issue #1123), against a fake link and a fake engine: no WhatsApp, no audio model.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

type fakeTranscriber struct {
	mu    sync.Mutex
	calls int
	got   []byte
	text  string
	err   error
	ready error
}

func (f *fakeTranscriber) Ready() error   { return f.ready }
func (f *fakeTranscriber) Engine() string { return "fake/1" }
func (f *fakeTranscriber) Transcribe(ctx context.Context, audio []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.got = audio
	return f.text, f.err
}

func voiceRaw(t *testing.T, secs uint32) []byte {
	t.Helper()
	b, err := proto.Marshal(&waE2E.Message{AudioMessage: &waE2E.AudioMessage{Seconds: proto.Uint32(secs), PTT: proto.Bool(true),
		Mimetype: proto.String("audio/ogg; codecs=opus")}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func setupVoice(t *testing.T, tr Transcriber) (*Store, *fakeLink, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "v1", Sender: bob, TS: 700, Kind: "audio", HasMedia: true, Raw: voiceRaw(t, 42)}, true)
	st.PutMessage(Message{ChatJID: grp2, ID: "v2", Sender: bob, TS: 710, Kind: "audio", HasMedia: true, Raw: voiceRaw(t, 3600)}, true)
	st.PutMessage(Message{ChatJID: grp2, ID: "t1", Sender: bob, TS: 720, Kind: "text", Text: "just text", Raw: textRaw(t)}, true)
	st.PutMessage(Message{ChatJID: alice, ID: "va", Sender: alice, TS: 730, Kind: "audio", HasMedia: true, Raw: voiceRaw(t, 5)}, true)
	fl := &fakeLink{status: LinkStatus{State: "connected"}, media: []byte("OggS fixture audio")}
	api := NewAPI(Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}}, st, fl, NewHub())
	api.tr = tr
	return st, fl, api.Handler()
}

func trPath(chat, id string) string { return "/chats/" + chat + "/messages/" + id + "/transcript" }

func TestTranscriptAgentInItsChatAndCached(t *testing.T) {
	ft := &fakeTranscriber{text: "fixture words from a voice note"}
	st, fl, h := setupVoice(t, ft)
	w := do(h, "GET", trPath(grp2, "v1"), atok, "")
	if w.Code != 200 {
		t.Fatalf("agent in its chat: %d %s", w.Code, w.Body)
	}
	var got Transcript
	json.Unmarshal(w.Body.Bytes(), &got)
	if got.Text != ft.text || got.Seconds != 42 || got.Engine != "fake/1" || got.Cached || got.ID != "v1" {
		t.Fatalf("first answer: %+v", got)
	}
	if string(ft.got) != "OggS fixture audio" {
		t.Fatal("the engine did not get the downloaded audio")
	}
	// The second ask comes from the store: no download, no engine.
	w = do(h, "GET", trPath(grp2, "v1"), atok, "")
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || !got.Cached || got.Text != ft.text || ft.calls != 1 || fl.downloads != 1 {
		t.Fatalf("second answer: %d %+v calls=%d downloads=%d", w.Code, got, ft.calls, fl.downloads)
	}
	// Kept sealed: the words are not in the database file in the clear.
	st.db.Exec("PRAGMA wal_checkpoint(FULL)")
	var enc []byte
	st.db.QueryRow(`SELECT text_enc FROM transcripts WHERE chat=? AND id=?`, grp2, "v1").Scan(&enc)
	if len(enc) == 0 || bytes.Contains(enc, []byte("fixture words")) {
		t.Fatal("the transcript is not sealed in the store")
	}
}

func TestTranscriptScopeAndRefusals(t *testing.T) {
	ft := &fakeTranscriber{text: "x"}
	_, _, h := setupVoice(t, ft)
	for _, c := range []struct {
		path, auth string
		code       int
	}{
		{trPath(alice, "va"), atok, 403},   // not the agent's chat
		{trPath(grp, "g1"), atok, 403},     // not the agent's chat
		{trPath(grp2, "v1"), "", 401},      // no token
		{trPath(grp2, "v1"), "wrong", 401}, // a wrong token
		{trPath(grp2, "nope"), atok, 404},  // no such message
		{trPath(grp2, "t1"), atok, 415},    // not a voice note
		{trPath(grp2, "v2"), atok, 413},    // an hour long
		{trPath(alice, "va"), tok, 200},    // the API token reaches every chat
	} {
		if w := do(h, "GET", c.path, c.auth, ""); w.Code != c.code {
			t.Errorf("%s (auth %q): %d, want %d: %s", c.path, c.auth, w.Code, c.code, w.Body)
		}
	}
	if w := do(h, "POST", trPath(grp2, "v1"), atok, ""); w.Code != 403 {
		t.Errorf("POST by the agent: %d, want 403", w.Code)
	}
}

func TestTranscriptNotSetUpAndFailures(t *testing.T) {
	_, _, h := setupVoice(t, &fakeTranscriber{ready: errNoTranscribe})
	if w := do(h, "GET", trPath(grp2, "v1"), atok, ""); w.Code != 503 {
		t.Fatalf("engine not ready: %d", w.Code)
	}
	_, _, h = setupVoice(t, nil)
	if w := do(h, "GET", trPath(grp2, "v1"), atok, ""); w.Code != 503 {
		t.Fatalf("no engine: %d", w.Code)
	}
	ft := &fakeTranscriber{err: errors.New("boom")}
	st, _, h := setupVoice(t, ft)
	if w := do(h, "GET", trPath(grp2, "v1"), atok, ""); w.Code != 502 {
		t.Fatalf("engine failed: %d", w.Code)
	}
	if _, ok := st.Transcript(grp2, "v1"); ok {
		t.Fatal("a failed transcription was kept")
	}
	_, fl, h := setupVoice(t, &fakeTranscriber{text: "x"})
	fl.media = nil
	if w := do(h, "GET", trPath(grp2, "v1"), atok, ""); w.Code != 502 {
		t.Fatalf("download failed: %d", w.Code)
	}
}

func TestTranscriptLogHidesIDs(t *testing.T) {
	p := trPath(grp2, "3EB0FIXTUREID")
	if s := pathShape(p); strings.Contains(s, "3EB0") || strings.Contains(s, "@") || s != "/chats/<id>/messages/<id>/transcript" {
		t.Fatalf("pathShape: %s", s)
	}
}

func TestCleanTranscript(t *testing.T) {
	if got := cleanTranscript("\n [BLANK_AUDIO]\n Hello there.\n  How are you?\x07\n"); got != "Hello there. How are you?" {
		t.Fatalf("got %q", got)
	}
}

// The real engine, end to end, only where whisper-cli and a model are installed (the Mini): WA_TEST_WHISPER=1.
func TestWhisperCppReal(t *testing.T) {
	if os.Getenv("WA_TEST_WHISPER") != "1" {
		t.Skip("set WA_TEST_WHISPER=1 on a machine with whisper-cli and a model")
	}
	w := newWhisperCpp(t.TempDir())
	if err := w.Ready(); err != nil {
		t.Fatal(err)
	}
	audio, err := os.ReadFile(os.Getenv("WA_TEST_AUDIO"))
	if err != nil {
		t.Fatal("WA_TEST_AUDIO: ", err)
	}
	text, err := w.Transcribe(context.Background(), audio)
	if err != nil || strings.TrimSpace(text) == "" {
		t.Fatalf("transcribe: %q %v", text, err)
	}
	t.Logf("engine %s, %d characters", w.Engine(), len(text))
}

func textRaw(t *testing.T) []byte {
	b, err := proto.Marshal(&waE2E.Message{Conversation: proto.String("just text")})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
