package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const lockedGrp = "120363000000000001@g.us"

func doWithHeaders(h http.Handler, method, path, auth, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestOwnerLaneSingleWriterEnforcement(t *testing.T) {
	dir := t.TempDir()
	policyPath := filepath.Join(dir, "chat-policy.json")
	policyJSON := `{"chats":{"` + lockedGrp + `":{"owner_lane":"client-chief"}}}`
	if err := os.WriteFile(policyPath, []byte(policyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	e := newGateEnv(t, func(c *Config) {
		c.AgentChats = []string{lockedGrp, grp}
		c.AgentReact = true
		c.PolicyPath = policyPath
	})
	e.st.UpsertChat(Chat{JID: lockedGrp, Name: "Fixture Locked Group", IsGroup: true})
	e.fl.groupInfo[lockedGrp] = GroupInfo{JID: lockedGrp, ParticipantCount: 2}
	e.st.PutMessage(Message{ChatJID: lockedGrp, ID: "in1", Sender: bob, TS: e.now.Unix() - 60, Kind: "text", Text: "status check"}, true)

	// Capture logs to verify rejected lane is logged without JID or body PII.
	var logBuf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	msgText := "fixture status note for locked chat"
	sendBody := `{"text":"` + msgText + `","kind":"proactive","key":"lane:send1"}`

	// 1. Missing X-Siso-Lane -> 403.
	w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/send", atok, sendBody, nil)
	if w.Code != 403 {
		t.Fatalf("missing X-Siso-Lane send: got %d %s, want 403", w.Code, w.Body)
	}
	var errResp map[string]string
	json.Unmarshal(w.Body.Bytes(), &errResp)
	if errResp["code"] != "owner_lane_mismatch" || errResp["error"] != "chat owned by another lane" {
		t.Errorf("unexpected 403 JSON: %v", errResp)
	}

	// 2. Wrong X-Siso-Lane -> 403.
	w = doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/send", atok, sendBody, map[string]string{"X-Siso-Lane": "ops-bot"})
	if w.Code != 403 {
		t.Fatalf("wrong X-Siso-Lane send: got %d %s, want 403", w.Code, w.Body)
	}

	// 3. Case mismatch X-Siso-Lane -> 403 (must be case-sensitive).
	w = doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/send", atok, sendBody, map[string]string{"X-Siso-Lane": "Client-Chief"})
	if w.Code != 403 {
		t.Fatalf("case-mismatched X-Siso-Lane send: got %d %s, want 403", w.Code, w.Body)
	}

	if len(e.fl.sent) != 0 {
		t.Fatalf("rejected sends reached WhatsApp: %d", len(e.fl.sent))
	}

	// Verify logs record the rejected lane and never leak JID or message body.
	logs := logBuf.String()
	if !strings.Contains(logs, "ops-bot") {
		t.Errorf("expected rejected lane in log output, got: %s", logs)
	}
	if strings.Contains(logs, lockedGrp) || strings.Contains(logs, "120363000000000001") {
		t.Errorf("log output leaked chat JID: %s", logs)
	}
	if strings.Contains(logs, msgText) {
		t.Errorf("log output leaked message body: %s", logs)
	}

	// 4. Matching X-Siso-Lane (with whitespace trimmed) -> 200.
	w = doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/send", atok, sendBody, map[string]string{"X-Siso-Lane": "  client-chief  "})
	if w.Code != 200 {
		t.Fatalf("matching X-Siso-Lane send: got %d %s, want 200", w.Code, w.Body)
	}
	var sentResp struct {
		ID string `json:"id"`
	}
	json.Unmarshal(w.Body.Bytes(), &sentResp)
	if sentResp.ID == "" {
		t.Fatalf("expected sent message id, got %s", w.Body)
	}
	// Seed the sent message into messages table so edit can find it.
	e.st.PutMessage(Message{ChatJID: lockedGrp, ID: sentResp.ID, FromMe: true, TS: e.now.Unix(), Kind: "text", Text: "✦ SISO assistant · " + msgText}, true)
	e.pace()

	// 5. Edit enforcement: missing/wrong lane -> 403, matching lane -> 200.
	editBody := `{"id":"` + sentResp.ID + `","text":"Updated status line."}`
	if w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/edit", atok, editBody, nil); w.Code != 403 {
		t.Fatalf("missing X-Siso-Lane edit: got %d %s, want 403", w.Code, w.Body)
	}
	if w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/edit", atok, editBody, map[string]string{"X-Siso-Lane": "ops-bot"}); w.Code != 403 {
		t.Fatalf("wrong X-Siso-Lane edit: got %d %s, want 403", w.Code, w.Body)
	}
	if w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/edit", atok, editBody, map[string]string{"X-Siso-Lane": "client-chief"}); w.Code != 200 {
		t.Fatalf("matching X-Siso-Lane edit: got %d %s, want 200", w.Code, w.Body)
	}
	e.pace()

	// 6. Poll enforcement: missing/wrong lane -> 403, matching lane -> 200.
	pollBody := `{"chat":"` + lockedGrp + `","question":"Ready for review?","options":["Yes","Later"],"key":"lane:poll1"}`
	if w := doWithHeaders(e.h, "POST", "/group/poll", atok, pollBody, nil); w.Code != 403 {
		t.Fatalf("missing X-Siso-Lane poll: got %d %s, want 403", w.Code, w.Body)
	}
	if w := doWithHeaders(e.h, "POST", "/group/poll", atok, pollBody, map[string]string{"X-Siso-Lane": "ops-bot"}); w.Code != 403 {
		t.Fatalf("wrong X-Siso-Lane poll: got %d %s, want 403", w.Code, w.Body)
	}
	if w := doWithHeaders(e.h, "POST", "/group/poll", atok, pollBody, map[string]string{"X-Siso-Lane": "client-chief"}); w.Code != 200 {
		t.Fatalf("matching X-Siso-Lane poll: got %d %s, want 200", w.Code, w.Body)
	}
	e.pace()

	// 7. React enforcement: missing/wrong lane -> 403, matching lane -> 200.
	reactBody := `{"id":"in1","emoji":"👍"}`
	if w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/react", atok, reactBody, nil); w.Code != 403 {
		t.Fatalf("missing X-Siso-Lane react: got %d %s, want 403", w.Code, w.Body)
	}
	if w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/react", atok, reactBody, map[string]string{"X-Siso-Lane": "client-chief"}); w.Code != 200 {
		t.Fatalf("matching X-Siso-Lane react: got %d %s, want 200", w.Code, w.Body)
	}
	e.pace()

	// 8. Main API token bypasses owner_lane lock on send, edit, poll, react without header.
	if w := doWithHeaders(e.h, "POST", "/chats/"+lockedGrp+"/send", tok, `{"text":"Operator message."}`, nil); w.Code != 200 {
		t.Fatalf("main token send on locked chat: got %d %s, want 200", w.Code, w.Body)
	}
	e.pace()
	if w := doWithHeaders(e.h, "POST", "/group/poll", tok, `{"chat":"`+lockedGrp+`","question":"Operator poll?","options":["A","B"]}`, nil); w.Code != 200 {
		t.Fatalf("main token poll on locked chat: got %d %s, want 200", w.Code, w.Body)
	}
	e.pace()

	// 9. Chat with unset owner_lane keeps existing behavior unchanged (no header required).
	if w := doWithHeaders(e.h, "POST", "/chats/"+grp+"/send", atok, `{"text":"Unlocked group update.","kind":"proactive","key":"unlocked:1"}`, nil); w.Code != 200 {
		t.Fatalf("agent send on unlocked chat without header: got %d %s, want 200", w.Code, w.Body)
	}
	e.pace()
	if w := doWithHeaders(e.h, "POST", "/group/poll", atok, `{"chat":"`+grp+`","question":"Unlocked poll?","options":["Yes","No"],"key":"unlocked:p1"}`, nil); w.Code != 200 {
		t.Fatalf("agent poll on unlocked chat without header: got %d %s, want 200", w.Code, w.Body)
	}
}

func TestOwnerLanePolicyValidation(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "chat-policy.json")

	// Valid owner_lane loads.
	os.WriteFile(p, []byte(`{"chats":{"`+lockedGrp+`":{"owner_lane":"client-chief"}}}`), 0o600)
	pol := NewPolicy(Config{PolicyPath: p})
	if err := pol.Load(); err != nil {
		t.Fatalf("valid owner_lane refused: %v", err)
	}
	if got := pol.For(lockedGrp).OwnerLane; got != "client-chief" {
		t.Fatalf("OwnerLane = %q, want client-chief", got)
	}

	// Invalid owner_lane values fail closed without leaking JID.
	for _, bad := range []string{`   `, "bad\nlane", strings.Repeat("a", 81)} {
		raw, _ := json.Marshal(map[string]any{"chats": map[string]any{lockedGrp: map[string]any{"owner_lane": bad}}})
		os.WriteFile(p, raw, 0o600)
		err := NewPolicy(Config{PolicyPath: p}).Load()
		if err == nil {
			t.Errorf("bad owner_lane %q was accepted", bad)
		} else if strings.Contains(err.Error(), lockedGrp) {
			t.Errorf("validation error leaked chat JID: %v", err)
		}
	}
}
