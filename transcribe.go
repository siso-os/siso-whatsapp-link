package main

// Voice-note transcripts (issue sisodias/siso#1123). A client's agent can read text in its chat but could not hear a
// voice note, so the client had to type it again. GET /chats/{jid}/messages/{id}/transcript returns the words of one
// voice note, never the audio, and is scoped like GET /chats/{jid}/messages (the agent token: its bound chats only).
//
// The audio is transcribed on this machine: whatsmeow downloads it, ffmpeg turns it into 16 kHz mono WAV in a private
// temp folder, whisper.cpp (whisper-cli) reads it with a local model, and the folder is removed. No cloud, no key. The
// transcript is kept sealed (AES-GCM, like message text) in the store's transcripts table, so a second ask is instant.
// The log line says the route, the status and the time only; never the words, the chat or the message id.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const (
	maxVoiceBytes   = 16 << 20        // a WhatsApp voice note of about 30 minutes; anything bigger is refused
	maxVoiceSeconds = 30 * 60         // the same, judged by the message's own duration when it has one
	transcribeLimit = 4 * time.Minute // one transcription, ffmpeg and whisper together
	maxTranscript   = 20000           // characters kept and returned
)

var (
	errNotVoice     = errors.New("not a voice note")
	errNoTranscribe = errors.New("transcription is not set up on this machine")
	errTooLong      = errors.New("the voice note is too long to transcribe")
)

// Transcriber turns audio bytes (any format ffmpeg reads; WhatsApp sends Opus in Ogg) into text.
type Transcriber interface {
	Ready() error
	Engine() string
	Transcribe(ctx context.Context, audio []byte) (string, error)
}

// whisperCpp is the local engine: ffmpeg, then whisper-cli with a ggml model.
type whisperCpp struct {
	ffmpeg, whisper, model, tmpRoot string
	lang                            string
	mu                              sync.Mutex // one at a time: the model is large and the Mini is shared
}

func firstExisting(cands ...string) string {
	for _, c := range cands {
		if c == "" {
			continue
		}
		if strings.ContainsRune(c, '/') {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c
			}
			continue
		}
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// newWhisperCpp reads WA_FFMPEG, WA_WHISPER_BIN, WA_WHISPER_MODEL and WA_WHISPER_LANG; the defaults are Homebrew's
// binaries and the model under ~/.local/share/siso-whisper. Missing pieces make Ready() say what is missing.
func newWhisperCpp(dataDir string) *whisperCpp {
	home, _ := os.UserHomeDir()
	model := os.Getenv("WA_WHISPER_MODEL")
	if model == "" {
		model = firstExisting(
			filepath.Join(home, ".local/share/siso-whisper/ggml-large-v3-turbo-q5_0.bin"),
			filepath.Join(home, ".local/share/siso-whisper/ggml-large-v3-turbo.bin"),
			filepath.Join(home, ".local/share/siso-whisper/ggml-small.bin"),
			filepath.Join(home, ".local/share/siso-whisper/ggml-base.en.bin"))
	}
	return &whisperCpp{
		ffmpeg:  firstExisting(os.Getenv("WA_FFMPEG"), "/opt/homebrew/bin/ffmpeg", "/usr/local/bin/ffmpeg", "ffmpeg"),
		whisper: firstExisting(os.Getenv("WA_WHISPER_BIN"), "/opt/homebrew/bin/whisper-cli", "/usr/local/bin/whisper-cli", "whisper-cli"),
		model:   model,
		tmpRoot: filepath.Join(dataDir, "tmp"),
		lang:    env("WA_WHISPER_LANG", "auto"),
	}
}

func (w *whisperCpp) Ready() error {
	var miss []string
	if w.ffmpeg == "" {
		miss = append(miss, "ffmpeg")
	}
	if w.whisper == "" {
		miss = append(miss, "whisper-cli (brew install whisper-cpp)")
	}
	if w.model == "" {
		miss = append(miss, "a ggml model in ~/.local/share/siso-whisper (or WA_WHISPER_MODEL)")
	}
	if len(miss) > 0 {
		return fmt.Errorf("%w: missing %s", errNoTranscribe, strings.Join(miss, ", "))
	}
	return nil
}

func (w *whisperCpp) Engine() string {
	return "whisper.cpp/" + strings.TrimSuffix(strings.TrimPrefix(filepath.Base(w.model), "ggml-"), ".bin")
}

func (w *whisperCpp) Transcribe(ctx context.Context, audio []byte) (string, error) {
	if err := w.Ready(); err != nil {
		return "", err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := os.MkdirAll(w.tmpRoot, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(w.tmpRoot, "voice-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	in, wav := filepath.Join(dir, "in.audio"), filepath.Join(dir, "in.wav")
	if err := os.WriteFile(in, audio, 0o600); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, transcribeLimit)
	defer cancel()
	ff := exec.CommandContext(ctx, w.ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-i", in,
		"-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav)
	if err := ff.Run(); err != nil {
		return "", errors.New("ffmpeg could not read the audio")
	}
	var out bytes.Buffer
	wh := exec.CommandContext(ctx, w.whisper, "-m", w.model, "-f", wav, "-l", w.lang, "-nt", "-np", "-t", "4")
	wh.Stdout = &out
	if err := wh.Run(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("transcription timed out")
		}
		return "", errors.New("whisper failed")
	}
	return cleanTranscript(out.String()), nil
}

// cleanTranscript joins whisper's lines, drops its blank-audio markers and control characters, and caps the length.
func cleanTranscript(s string) string {
	var parts []string
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || ln == "[BLANK_AUDIO]" || ln == "(silence)" {
			continue
		}
		parts = append(parts, ln)
	}
	t := strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' {
			return -1
		}
		return r
	}, strings.Join(parts, " "))
	if utf8.RuneCountInString(t) > maxTranscript {
		t = string([]rune(t)[:maxTranscript])
	}
	return t
}

// voiceInfo reads the stored message's audio part: its duration in seconds, or errNotVoice.
func voiceInfo(raw []byte) (int, error) {
	var m waE2E.Message
	if raw == nil || proto.Unmarshal(raw, &m) != nil || m.GetAudioMessage() == nil {
		return 0, errNotVoice
	}
	return int(m.GetAudioMessage().GetSeconds()), nil
}

type Transcript struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	Seconds int    `json:"seconds,omitempty"`
	Engine  string `json:"engine"`
	Cached  bool   `json:"cached"`
	At      int64  `json:"at"`
}

// transcript is GET /chats/{jid}/messages/{id}/transcript. 404 no such message · 415 not a voice note · 413 too long ·
// 503 not set up here · 502 the download or the engine failed. A 200 with "text": "" means the note held no speech.
func (a *API) transcript(w http.ResponseWriter, r *http.Request) {
	jid, id := jidParam(r), r.PathValue("id")
	if t, ok := a.st.Transcript(jid, id); ok {
		t.Cached = true
		writeJSON(w, 200, t)
		return
	}
	raw := a.st.Raw(jid, id)
	if raw == nil {
		writeJSON(w, 404, map[string]string{"error": "no such message"})
		return
	}
	secs, err := voiceInfo(raw)
	if err != nil {
		writeJSON(w, 415, map[string]string{"error": err.Error()})
		return
	}
	if secs > maxVoiceSeconds {
		writeJSON(w, 413, map[string]string{"error": errTooLong.Error()})
		return
	}
	if a.tr == nil {
		writeJSON(w, 503, map[string]string{"error": errNoTranscribe.Error()})
		return
	}
	if err := a.tr.Ready(); err != nil {
		writeJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	audio, _, err := a.link.Download(ctx, raw)
	cancel()
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "the voice note could not be downloaded"})
		return
	}
	if len(audio) > maxVoiceBytes {
		writeJSON(w, 413, map[string]string{"error": errTooLong.Error()})
		return
	}
	text, err := a.tr.Transcribe(r.Context(), audio)
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "transcription failed: " + err.Error()})
		return
	}
	t := Transcript{ID: id, Text: text, Seconds: secs, Engine: a.tr.Engine(), At: time.Now().Unix()}
	if err := a.st.PutTranscript(jid, t); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not keep the transcript"})
		return
	}
	writeJSON(w, 200, t)
}
