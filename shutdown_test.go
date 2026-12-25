package main

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 21 Dec 2026: an open /events stream held Shutdown for its full timeout, so launchd killed the process (SIGKILL)
// before the WhatsApp session and the store were closed.
func TestShutdownDoesNotWaitForOpenEventStreams(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "stop.db"), bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	api := NewAPI(Config{Token: tok}, st, &fakeLink{status: LinkStatus{Connected: true}}, NewHub())
	ts := httptest.NewUnstartedServer(nil)
	ts.Config = newServer(api)
	ts.Start()
	defer ts.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); !strings.HasPrefix(line, "event: hello") {
		t.Fatalf("stream did not open: %q", line)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ts.Config.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown with an open stream: %v, want a clean stop", err)
	}
}
