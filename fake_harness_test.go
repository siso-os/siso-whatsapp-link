package main

// Test-only harness exposing apps/whatsapp-link's real Store, Hub, API.Handler() and fakeLink
// on an ephemeral localhost port for end-to-end integration tests with Business OS.
// Skipped unless WA_HARNESS=1; never compiled into production binaries.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

type harnessLink struct {
	*fakeLink
	qmu    sync.Mutex
	qrCode string
	qrOn   bool
}

func (h *harnessLink) QR() (string, bool) {
	h.qmu.Lock()
	defer h.qmu.Unlock()
	return h.qrCode, h.qrOn
}

func (h *harnessLink) StartPairing() error {
	h.qmu.Lock()
	h.qrCode = "2@test-pairing-qr-code-for-business-os"
	h.qrOn = true
	h.qmu.Unlock()
	h.setStatus(LinkStatus{State: "pairing", LoggedIn: false, Connected: false})
	return nil
}

func TestFakeLinkHarness(t *testing.T) {
	if os.Getenv("WA_HARNESS") != "1" {
		t.Skip("set WA_HARNESS=1 to run the fake whatsapp-link HTTP server")
	}
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	token := os.Getenv("WA_HARNESS_TOKEN")
	if token == "" {
		token = "harness-test-token-" + newHex()[:16]
	}
	hub := NewHub()
	fl := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true, Since: time.Now().Unix()}}
	hl := &harnessLink{fakeLink: fl}
	api := NewAPI(Config{Token: token, SendEnabled: true}, st, hl, hub)
	apiHandler := api.Handler()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /_harness/inbound", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Chat       string `json:"chat"`
			Name       string `json:"name"`
			IsGroup    bool   `json:"isGroup"`
			ID         string `json:"id"`
			Sender     string `json:"sender"`
			SenderName string `json:"senderName"`
			Text       string `json:"text"`
			TS         int64  `json:"ts"`
			Kind       string `json:"kind"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if in.TS == 0 {
			in.TS = time.Now().Unix()
		}
		if in.Kind == "" {
			in.Kind = "text"
		}
		if in.Sender == "" {
			in.Sender = in.Chat
		}
		st.UpsertChat(Chat{JID: in.Chat, Name: in.Name, IsGroup: in.IsGroup})
		if _, err := st.PutMessage(Message{
			ChatJID:    in.Chat,
			ID:         in.ID,
			Sender:     in.Sender,
			SenderName: in.SenderName,
			FromMe:     false,
			TS:         in.TS,
			Kind:       in.Kind,
			Text:       in.Text,
		}, true); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		hub.Publish(Event{Type: "message", Chat: in.Chat})
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /_harness/sent", func(w http.ResponseWriter, r *http.Request) {
		fl.mu.Lock()
		sent := append([]string(nil), fl.sent...)
		texts := append([]string(nil), fl.texts...)
		replies := append([]string(nil), fl.replies...)
		fl.mu.Unlock()
		writeJSON(w, 200, map[string]any{"sent": sent, "texts": texts, "replies": replies})
	})

	mux.HandleFunc("POST /_harness/state", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			State     string `json:"state"`
			Connected bool   `json:"connected"`
			LoggedIn  bool   `json:"loggedIn"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		hl.setStatus(LinkStatus{State: in.State, Connected: in.Connected, LoggedIn: in.LoggedIn})
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	doneCh := make(chan struct{})
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(doneCh) }) }

	mux.HandleFunc("POST /_harness/stop", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true})
		go stop()
	})

	mux.Handle("/", apiHandler)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer func() {
		close(api.closing)
		srv.Close()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	ready, _ := json.Marshal(map[string]string{
		"url":   "http://" + ln.Addr().String(),
		"token": token,
	})
	fmt.Printf("READY %s\n", ready)

	// Stay alive until /_harness/stop, SIGTERM/SIGINT, or a 3-minute safety timeout.
	select {
	case <-doneCh:
	case <-sigCh:
	case <-time.After(3 * time.Minute):
	}
}
