package main

// 0.7 tests: the edit route, the bot's own label and a chat's own breaker limits. Fixture jids, ids and words only.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// botEnv: grp2 is an agent chat whose policy names a bot label and no quiet hours; grp is an agent chat with none.
func botEnv(t *testing.T, extra string, mod func(*Config)) *gateEnv {
	t.Helper()
	pf := filepath.Join(t.TempDir(), "chat-policy.json")
	if extra != "" {
		extra = "," + extra
	}
	os.WriteFile(pf, []byte(`{"chats":{"`+grp2+`":{"botPrefix":"🤖 ","quiet":null`+extra+`}}}`), 0o600)
	e := newGateEnv(t, func(c *Config) {
		c.PolicyPath, c.Quiet, c.AgentChats = pf, "", []string{grp, grp2}
		if mod != nil {
			mod(c)
		}
	})
	return e
}

// agentSaid stores a message the agent token sent (the fake link keeps no rows): its ledger row and its words.
func (e *gateEnv) agentSaid(chat, id, kind, text string, ago time.Duration) {
	e.t.Helper()
	e.st.LogSendKind(chat, id, true, true, "", kind, "")
	if _, err := e.st.PutMessage(Message{ChatJID: chat, ID: id, FromMe: true, TS: e.now.Add(-ago).Unix(), Kind: "text", Text: text}, true); err != nil {
		e.t.Fatal(err)
	}
	e.pace()
}

func (e *gateEnv) edit(token, chat, id, text string) (int, map[string]any) {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"id": id, "text": text})
	w := do(e.h, "POST", "/chats/"+chat+"/edit", token, string(b))
	out := map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestAReplyWearsTheBotLabelAndACardTheAssistants(t *testing.T) {
	e := botEnv(t, "", nil)
	e.clientSays("c1", "can you check the schedule page for me?", time.Minute)
	e.mustCode2(e.proactive("The schedule page is ready to look at on DEV.", "card:v1"))
	e.pace()
	e.mustCode2(e.reply("Task set · check the schedule page", "c1"))
	e.pace()
	// a follow-up hours later is proactive, and says it is the bot's
	e.mustCode2(e.post(grp2, map[string]any{"text": "Task done · the schedule page", "kind": "proactive", "key": "task:1:done", "voice": "bot", "replyTo": "c1"}))
	e.pace()
	// a label a caller typed is taken off, never doubled
	e.mustCode2(e.post(grp2, map[string]any{"text": "🤖 ✦ one label only", "kind": "proactive", "key": "task:2:set", "voice": "bot"}))
	want := []string{"✦ SISO assistant · The schedule page is ready to look at on DEV.", "🤖 Task set · check the schedule page",
		"🤖 Task done · the schedule page", "🤖 one label only"}
	if strings.Join(e.fl.texts, "|") != strings.Join(want, "|") {
		t.Fatalf("labels:\n got %q\nwant %q", e.fl.texts, want)
	}
	if e.fl.replies[2] != "c1" {
		t.Errorf("the follow-up quotes the client's message: %q", e.fl.replies)
	}
	e.pace()
	// a reply may still ask for the assistant's label; a voice nobody knows is refused
	e.clientSays("c2", "and what about the stock page?", time.Second)
	e.mustCode2(e.post(grp2, map[string]any{"text": "It is next.", "kind": "reply", "replyTo": "c2", "voice": "card"}))
	if got := e.fl.texts[len(e.fl.texts)-1]; got != "✦ It is next." {
		t.Errorf("voice card on a reply: %q", got)
	}
	if code, out := e.post(grp2, map[string]any{"text": "x", "kind": "proactive", "key": "v:1", "voice": "owen"}); code != 400 || out["code"] != "bad_voice" {
		t.Errorf("an unknown voice: %d %v, want 400 bad_voice", code, out)
	}
}

func (e *gateEnv) mustCode2(code int, out map[string]any) {
	e.t.Helper()
	if code != 200 {
		e.t.Fatalf("send: %d %v, want 200", code, out)
	}
}

func TestAChatWithNoBotLabelKeepsItsOneLabel(t *testing.T) {
	e := botEnv(t, "", nil)
	e.st.PutMessage(Message{ChatJID: grp, ID: "k1", Sender: bob, TS: e.now.Add(-time.Minute).Unix(), Kind: "text", Text: "is the report ready yet?"}, true)
	e.mustCode2(e.post(grp, map[string]any{"text": "First post.", "kind": "proactive", "key": "one:v1"}))
	e.pace()
	e.mustCode2(e.post(grp, map[string]any{"text": "It is with the team.", "kind": "reply", "replyTo": "k1"}))
	e.pace()
	e.mustCode2(e.post(grp, map[string]any{"text": "A follow-up.", "kind": "proactive", "key": "one:v2", "voice": "bot"}))
	want := "✦ SISO assistant · First post.|✦ It is with the team.|✦ A follow-up."
	if got := strings.Join(e.fl.texts, "|"); got != want {
		t.Fatalf("one label: %q, want %q", got, want)
	}
}

func TestAQueuedBotPostWearsTheBotLabelInTheMorning(t *testing.T) {
	pf := filepath.Join(t.TempDir(), "chat-policy.json")
	os.WriteFile(pf, []byte(`{"chats":{"`+grp2+`":{"botPrefix":"🤖 "}}}`), 0o600)
	e := newGateEnv(t, func(c *Config) { c.PolicyPath = pf })
	e.at(23, 30, 0)
	code, out := e.post(grp2, map[string]any{"text": "Task done · the stock page", "kind": "proactive", "key": "task:9:done", "voice": "bot"})
	e.mustCode(code, out, 202, "a bot post in quiet hours")
	e.at(7, 31, 1)
	if n := e.api.DrainOutbox(t.Context(), e.now); n != 1 {
		t.Fatalf("drained %d, want 1", n)
	}
	if got := e.fl.texts[0]; got != "🤖 Task done · the stock page" {
		t.Errorf("the queued bot post: %q", got)
	}
}

func TestEditChangesTheAgentsOwnWordsAndKeepsItsLabel(t *testing.T) {
	e := botEnv(t, "", nil)
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set · check the schedule page", 3*time.Minute)
	code, out := e.edit(atok, grp2, "B1", "✅ Task done · the schedule page is fixed on DEV")
	if code != 200 || out["edited"] != true {
		t.Fatalf("edit: %d %v", code, out)
	}
	if len(e.fl.edits) != 1 || e.fl.edits[0] != "B1 🤖 ✅ Task done · the schedule page is fixed on DEV" {
		t.Fatalf("what reached WhatsApp: %q", e.fl.edits)
	}
	if m, _ := e.st.Own(grp2, "B1"); m.Text != "🤖 ✅ Task done · the schedule page is fixed on DEV" || !m.Edited {
		t.Errorf("the stored message: %+v", m)
	}
	// the same words again: nothing is sent twice
	e.pace()
	if code, out := e.edit(atok, grp2, "B1", "🤖 ✅ Task done · the schedule page is fixed on DEV"); code != 200 || out["unchanged"] != true || len(e.fl.edits) != 1 {
		t.Errorf("the same words again: %d %v, edits %d", code, out, len(e.fl.edits))
	}
	// an edit is not a message: the breaker's counts do not move, and the message is still the agent's
	if n, _ := e.st.AgentSentToChat(grp2, time.Unix(0, 0)); n != 1 {
		t.Errorf("agent sends counted: %d, want 1 (an edit is not one)", n)
	}
	if k, ok := e.st.AgentSend(grp2, "B1"); !ok || k != "reply" {
		t.Errorf("the ledger after an edit: %q %v", k, ok)
	}
	// a card keeps the assistant's label, and the intro it was sent with
	e.agentSaid(grp2, "B2", "proactive", "✦ SISO assistant · The page is ready.", time.Minute)
	if code, out := e.edit(atok, grp2, "B2", "The page is ready on DEV."); code != 200 {
		t.Fatalf("edit a card: %d %v", code, out)
	}
	if got := e.fl.edits[len(e.fl.edits)-1]; got != "B2 ✦ SISO assistant · The page is ready on DEV." {
		t.Errorf("a card's label after an edit: %q", got)
	}
}

func TestEditOnlyTouchesTheAgentsOwnMessages(t *testing.T) {
	e := botEnv(t, "", nil)
	e.clientSays("c1", "can you check the schedule page?", time.Minute)
	// The owner typed this one on the phone: it is ours (fromMe) but no agent sent it
	e.st.PutMessage(Message{ChatJID: grp2, ID: "S1", FromMe: true, TS: e.now.Add(-time.Minute).Unix(), Kind: "text", Text: "on it mate"}, true)
	for _, id := range []string{"c1", "S1", "nope"} {
		for _, token := range []string{atok, tok} {
			if code, out := e.edit(token, grp2, id, "changed"); code != 404 || out["code"] != "not_agent_message" {
				t.Errorf("edit %s: %d %v, want 404 not_agent_message", id, code, out)
			}
		}
	}
	// a reaction or an earlier edit is a ledger row, never a message to edit
	e.st.LogSendKind(grp2, "c1", true, true, "", "react", "")
	if code, _ := e.edit(atok, grp2, "c1", "changed"); code != 404 {
		t.Errorf("a reacted-to client message: %d, want 404", code)
	}
	if len(e.fl.edits) != 0 {
		t.Fatalf("nothing may reach WhatsApp: %q", e.fl.edits)
	}
	// the agent token never reaches a chat that is not its own, or a personal chat
	e.agentSaid(alice, "A9", "proactive", "✦ hello", time.Minute)
	if code, _ := e.edit(atok, alice, "A9", "changed"); code != 403 {
		t.Errorf("an edit in a chat that is not an agent chat: %d, want 403", code)
	}
	// the main token may correct an agent's message; the label stays on
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set · the schedule page", time.Minute)
	if code, out := e.edit(tok, grp2, "B1", "Task set · the stock page"); code != 200 {
		t.Fatalf("the main token edits an agent message: %d %v", code, out)
	}
	if e.fl.edits[0] != "B1 🤖 Task set · the stock page" {
		t.Errorf("label after the main token's edit: %q", e.fl.edits)
	}
}

func TestEditWindowClosesAndTheCallerIsTold(t *testing.T) {
	e := botEnv(t, "", nil)
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set · the schedule page", 14*time.Minute)
	e.agentSaid(grp2, "B2", "reply", "🤖 Task set · the stock page", 16*time.Minute)
	if code, out := e.edit(atok, grp2, "B1", "✅ Task done · the schedule page"); code != 200 {
		t.Fatalf("inside the window: %d %v", code, out)
	}
	e.pace()
	code, out := e.edit(atok, grp2, "B2", "✅ Task done · the stock page")
	if code != 409 || out["code"] != "edit_window_closed" || out["windowMin"] != float64(15) {
		t.Fatalf("past the window: %d %v, want 409 edit_window_closed", code, out)
	}
	if len(e.fl.edits) != 1 {
		t.Errorf("a late edit must not reach WhatsApp: %q", e.fl.edits)
	}
}

func TestEditIsHeldToTheSameWallAsASend(t *testing.T) {
	e := botEnv(t, `"liveFreeze":true,"client":true`, func(c *Config) { c.LiveFrozen = true })
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set · the booking page", time.Minute)
	e.agentSaid(grp2, "B2", "proactive", "✦ The booking page is ready on DEV.", time.Minute)
	e.st.LogSendKind(grp2, "IMG9", true, true, "", "proactive", "")
	e.st.PutMessage(Message{ChatJID: grp2, ID: "IMG9", FromMe: true, TS: e.now.Unix(), Kind: "image", Text: "✦ a caption"}, true)
	e.pace()
	for _, c := range []struct {
		id, text, word string
		code           int
	}{
		{"B1", "✅ Task done · the booking page is live on production now", "unclean", 422},
		{"B1", "✅ Task done · see https://example.com/page", "unclean", 422},
		{"B1", "It's Owen here, all done", "unclean", 422},
		{"B1", strings.Repeat("a", 701), "reply_too_long", 422},
		{"B2", strings.Repeat("a", 501), "too_long", 422},
		{"B2", "1\n2\n3\n4\n5\n6\n7", "too_many_lines", 422},
		{"B2", "merged in PR #812", "jargon", 422},
		{"IMG9", "a new caption", "not_text", 409},
	} {
		if code, out := e.edit(atok, grp2, c.id, c.text); code != c.code || out["code"] != c.word {
			t.Errorf("%q: %d %v, want %d %s", c.text[:min(len(c.text), 30)], code, out, c.code, c.word)
		}
	}
	if code, _ := e.edit(atok, grp2, "B1", "  "); code != 400 {
		t.Errorf("empty words: %d, want 400", code)
	}
	// a chat that said stop stays stopped for edits too
	e.st.Pause(grp2, "stop intent")
	if code, out := e.edit(atok, grp2, "B1", "✅ Task done · the booking page"); code != 423 || out["code"] != "chat_paused" {
		t.Errorf("a paused chat: %d %v, want 423", code, out)
	}
	if len(e.fl.edits) != 0 {
		t.Fatalf("nothing refused may reach WhatsApp: %q", e.fl.edits)
	}
}

func TestEditKeepsThePaceAndSurvivesADownLink(t *testing.T) {
	e := botEnv(t, "", func(c *Config) { c.ConnectWait = 10 * time.Millisecond })
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set · the schedule page", time.Minute)
	e.st.LogSend(grp2, "OTHER", true, false, "") // a send a moment ago
	code, out := e.edit(atok, grp2, "B1", "✅ Task done")
	if code != 429 || out["error"] != "too fast" || out["retryAfterMs"] == nil {
		t.Fatalf("inside the 4 s gap: %d %v, want 429 too fast", code, out)
	}
	e.pace()
	e.fl.editErr = ErrLinkDown
	rows := func() (n int) { e.st.db.QueryRow(`SELECT COUNT(*) FROM sends WHERE kind='edit'`).Scan(&n); return }
	if code, out := e.edit(atok, grp2, "B1", "✅ Task done"); code != 503 || out["retryAfterMs"] == nil || rows() != 0 {
		t.Fatalf("link down mid-edit: %d %v (ledger rows %d), want 503 and no row", code, out, rows())
	}
	e.fl.editErr = nil
	e.fl.setStatus(LinkStatus{State: "disconnected"})
	if code, _ := e.edit(atok, grp2, "B1", "✅ Task done"); code != 503 {
		t.Errorf("link down before the edit: %d, want 503", code)
	}
	e.fl.setStatus(LinkStatus{State: "connected", LoggedIn: true, Connected: true})
	if code, out := e.edit(atok, grp2, "B1", "✅ Task done"); code != 200 || rows() != 1 {
		t.Errorf("the retry: %d %v (ledger rows %d)", code, out, rows())
	}
}

func TestEditIsOffWhenSendingIsOff(t *testing.T) {
	e := botEnv(t, "", func(c *Config) { c.SendEnabled = false })
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set", time.Minute)
	if code, _ := e.edit(atok, grp2, "B1", "✅ Task done"); code != 403 {
		t.Errorf("edit with sending off: %d, want 403", code)
	}
}

func TestAChatMayNameItsOwnUnansweredLimits(t *testing.T) {
	// grp2 turns the proactive rule off and names its own unanswered limit; grp keeps the gateway's 3 proactive in a row
	// (the older lock, set by hand here; the day's limit has its own test).
	e := botEnv(t, `"proactiveUnanswered":0,"unanswered":5`, func(c *Config) { c.ProactiveUnanswered = 3; c.ProactivePerDay = -1; c.AgentBurst = 50 })
	// The ledger runs on the real clock: the last client message is two days back on either clock.
	e.clientSays("c1", "morning all", 48*time.Hour)
	e.st.PutMessage(Message{ChatJID: grp, ID: "k1", Sender: bob, TS: e.now.Add(-48 * time.Hour).Unix(), Kind: "text", Text: "morning"}, true)
	send := func(chat string, i int) (int, map[string]any) {
		code, out := e.post(chat, map[string]any{"text": "Update number " + string(rune('A'+i)) + " is ready to look at.", "kind": "proactive", "key": "u:" + string(rune('a'+i))})
		e.pace()
		return code, out
	}
	for i := 0; i < 5; i++ {
		if code, out := send(grp2, i); code != 200 {
			t.Fatalf("grp2 proactive %d: %d %v (its own policy turns the proactive rule off)", i+1, code, out)
		}
	}
	if code, out := send(grp2, 5); code != 429 || !strings.Contains(out["error"].(string), "5 agent sends in a row") {
		t.Fatalf("grp2 send 6: %d %v, want its own unanswered limit of 5", code, out)
	}
	for i := 0; i < 3; i++ {
		if code, out := send(grp, 10+i); code != 200 {
			t.Fatalf("grp proactive %d: %d %v", i+1, code, out)
		}
	}
	if code, out := send(grp, 13); code != 429 || !strings.Contains(out["error"].(string), "3 proactive messages in a row") {
		t.Fatalf("grp proactive 4: %d %v, want the gateway's limit of 3", code, out)
	}
	// a person writing in grp2 opens it again, as before
	e.st.PutMessage(Message{ChatJID: grp2, ID: "c2", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "thanks, looking now, what changed on the page?"}, true)
	if code, out := send(grp2, 6); code != 200 {
		t.Errorf("grp2 after a client message: %d %v", code, out)
	}
}

func TestPolicyRefusesABadBotLabelOrLimit(t *testing.T) {
	for _, bad := range []string{`"botPrefix":"  "`, `"botPrefix":"two\nlines"`, `"botPrefix":"a label that runs on far too long"`,
		`"unanswered":-1`, `"proactiveUnanswered":5000`} {
		p := filepath.Join(t.TempDir(), "chat-policy.json")
		os.WriteFile(p, []byte(`{"chats":{"`+grp2+`":{`+bad+`}}}`), 0o600)
		err := NewPolicy(Config{PolicyPath: p}).Load()
		if err == nil {
			t.Errorf("%s: loaded, want an error", bad)
		} else if strings.Contains(err.Error(), grp2) {
			t.Errorf("%s: the error names the chat: %v", bad, err)
		}
	}
	p := filepath.Join(t.TempDir(), "chat-policy.json")
	os.WriteFile(p, []byte(`{"default":{"unanswered":9},"chats":{"`+grp2+`":{"botPrefix":"🤖 ","proactiveUnanswered":0}}}`), 0o600)
	pol := NewPolicy(Config{PolicyPath: p})
	if err := pol.Load(); err != nil {
		t.Fatal(err)
	}
	c, other := pol.For(grp2), pol.For(grp)
	if c.BotPrefix != "🤖 " || c.ProactiveUnanswered != -1 || c.Unanswered != 9 || other.BotPrefix != "" || other.ProactiveUnanswered != 0 {
		t.Errorf("policy: %+v / %+v", c, other)
	}
	if limitOr(c.ProactiveUnanswered, 3) != 0 || limitOr(other.ProactiveUnanswered, 3) != 3 || limitOr(c.Unanswered, 15) != 9 {
		t.Error("limitOr: a chat's own limit wins, 0 is off, unset takes the gateway's")
	}
}

func TestHealthNamesTheEditWindow(t *testing.T) {
	e := botEnv(t, "", nil)
	w := do(e.h, "GET", "/health", atok, "")
	var hl struct {
		Version string
		Gate    struct{ EditWindowSec int }
	}
	json.Unmarshal(w.Body.Bytes(), &hl)
	if hl.Version != version || hl.Gate.EditWindowSec != 900 {
		t.Errorf("health: %+v", hl)
	}
}

// /health says which agent chats are shut and why, in numbers only (0.7; a chat stayed shut for days unseen).
func TestHealthShowsAHeldAndAPausedChat(t *testing.T) {
	e := botEnv(t, `"proactiveUnanswered":2`, func(c *Config) { c.AgentBurst = 50 })
	state := func() chatState {
		var hl struct{ AgentChatState map[string]chatState }
		json.Unmarshal(do(e.h, "GET", "/health", atok, "").Body.Bytes(), &hl)
		s, ok := hl.AgentChatState[grp2]
		if !ok {
			t.Fatalf("health names no state for the agent chat: %+v", hl)
		}
		return s
	}
	if s := state(); s.Held != "" || s.Paused || s.ProactiveLimit != 2 || s.UnansweredLimit != agentUnansweredDefault {
		t.Fatalf("a fresh chat: %+v", s)
	}
	e.st.LogSendKind(grp2, "p1", true, true, "k1", string(KindProactive), "")
	e.st.LogSendKind(grp2, "p2", true, true, "k2", string(KindProactive), "")
	if s := state(); s.Held != "proactive" || s.Proactive != 2 || s.Unanswered != 2 {
		t.Errorf("two updates with no answer at a limit of two: %+v", s)
	}
	// The ledger keeps whole seconds and counts a send in the client's own second as after it: write a moment later.
	e.st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Add(2 * time.Second).Unix(), Kind: "text", Text: "can you check the booking page"}, true)
	if s := state(); s.Held != "" || s.Unanswered != 0 || s.LastClient == 0 {
		t.Errorf("a person wrote: %+v", s)
	}
	e.st.Pause(grp2, "stop intent")
	if s := state(); !s.Paused {
		t.Errorf("a paused chat: %+v", s)
	}
	body := do(e.h, "GET", "/health", atok, "").Body.String()
	if strings.Contains(body, "booking") {
		t.Error("health carries a message's words")
	}
}

// A sandbox chat (a group only the owner is in) lets the whole reply path be drilled: typed messages there are a client's
// words, what the agent token sent never is, and no other chat changes.
func TestASandboxChatTreatsHisOwnTypedWordsAsAClients(t *testing.T) {
	e := botEnv(t, `"sandbox":true,"proactiveUnanswered":2`, func(c *Config) { c.ProactiveUnanswered = 0; c.AgentBurst = 50 })
	own := func(chat, id, text string, ago time.Duration) {
		e.st.PutMessage(Message{ChatJID: chat, ID: id, FromMe: true, Sender: alice, TS: e.now.Add(-ago).Unix(), Kind: "text", Text: text}, true)
	}
	own(grp2, "s1", "TEST ZEST: can you check the schedule page for me?", time.Minute)
	if code, out := e.reply("Task set · check the schedule page", "s1"); code != 200 {
		t.Fatalf("a reply to his own typed message in the sandbox: %d %v", code, out)
	}
	if e.fl.texts[0] != "🤖 Task set · check the schedule page" || e.fl.replies[0] != "s1" {
		t.Errorf("what was sent: %q quoting %q", e.fl.texts, e.fl.replies)
	}
	e.pace()
	// what the agent sent is never a client's, in the sandbox either
	e.agentSaid(grp2, "B1", "reply", "🤖 Task set · check the schedule page", time.Second)
	if code, out := e.reply("answering myself", "B1"); code != 403 || out["code"] != "reply_needs_inbound" {
		t.Errorf("a reply to the agent's own message: %d %v, want 403", code, out)
	}
	// banter and stop read the same there
	own(grp2, "s2", "lol", 0)
	if code, out := e.reply("ha", "s2"); code != 422 || out["code"] != "banter" {
		t.Errorf("banter in the sandbox: %d %v, want 422 banter", code, out)
	}
	// outside a sandbox his own words are never a client's
	own(grp, "s3", "TEST ZEST: can you check the stock page for me?", time.Minute)
	if code, out := e.post(grp, map[string]any{"text": "On it.", "kind": "reply", "replyTo": "s3"}); code != 403 || out["code"] != "reply_needs_inbound" {
		t.Errorf("a reply to his own message in an ordinary chat: %d %v, want 403", code, out)
	}
	// the breaker opens again when he types in the sandbox (real clock: the ledger's)
	e.st.db.Exec(`DELETE FROM messages WHERE chat=?`, grp2)
	e.st.PutMessage(Message{ChatJID: grp2, ID: "s4", FromMe: true, TS: time.Now().Add(-time.Hour).Unix(), Kind: "text", Text: "TEST ZEST: anything new?"}, true)
	e.st.db.Exec(`UPDATE sends SET ts=ts-7200`)
	for i, want := range []int{200, 200, 429} {
		code, out := e.post(grp2, map[string]any{"text": "Update " + string(rune('A'+i)) + " is ready to look at.", "kind": "proactive", "key": "sb:" + string(rune('a'+i))})
		if code != want {
			t.Fatalf("sandbox proactive %d: %d %v, want %d", i+1, code, out, want)
		}
		e.pace()
	}
	e.st.PutMessage(Message{ChatJID: grp2, ID: "s5", FromMe: true, TS: time.Now().Unix(), Kind: "text", Text: "TEST ZEST: looking now, what changed?"}, true)
	if code, out := e.post(grp2, map[string]any{"text": "Update D is ready to look at.", "kind": "proactive", "key": "sb:d"}); code != 200 {
		t.Errorf("after he typed in the sandbox: %d %v", code, out)
	}
}

func TestSandboxIsOnlyEverOneNamedGroup(t *testing.T) {
	for _, bad := range []string{`{"default":{"sandbox":true}}`, `{"chats":{"` + alice + `":{"sandbox":true}}}`} {
		p := filepath.Join(t.TempDir(), "chat-policy.json")
		os.WriteFile(p, []byte(bad), 0o600)
		err := NewPolicy(Config{PolicyPath: p}).Load()
		if err == nil {
			t.Errorf("%s: loaded, want an error", bad)
		} else if strings.Contains(err.Error(), alice) {
			t.Errorf("the error names the chat: %v", err)
		}
	}
}

// A chat names its own daily number of unprompted posts (0.7): an owner's update channel takes more than a client's
// group, a chat may turn the limit off, and a chat that names none keeps the gateway's.
func TestAChatMayNameItsOwnDailyLimit(t *testing.T) {
	e := botEnv(t, `"proactivePerDay":2`, func(c *Config) { c.ProactivePerDay = 3; c.ProactiveUnanswered = 0; c.AgentBurst = 50 })
	send := func(chat string, i int) (int, map[string]any) {
		code, out := e.post(chat, map[string]any{"text": "Update number " + string(rune('A'+i)) + " is ready to look at.", "kind": "proactive", "key": "d:" + string(rune('a'+i))})
		e.pace()
		return code, out
	}
	for i := 0; i < 2; i++ {
		e.mustCode2(send(grp2, i))
	}
	if code, out := send(grp2, 2); code != 429 || out["rule"] != "day" || !strings.Contains(out["error"].(string), "2 updates to this chat in 24 h") {
		t.Fatalf("grp2's third update in a day: %d %v, want its own limit of 2", code, out)
	}
	for i := 0; i < 3; i++ {
		e.mustCode2(send(grp, 10+i))
	}
	if code, out := send(grp, 13); code != 429 || out["rule"] != "day" {
		t.Fatalf("grp's fourth update in a day: %d %v, want the gateway's limit of 3", code, out)
	}
	off := botEnv(t, `"proactivePerDay":0,"unanswered":0`, func(c *Config) { c.ProactivePerDay = 1; c.ProactiveUnanswered = 0; c.AgentBurst = 50 })
	for i := 0; i < 6; i++ {
		code, out := off.post(grp2, map[string]any{"text": "Line " + string(rune('A'+i)) + " of a busy day.", "kind": "proactive", "key": "o:" + string(rune('a'+i))})
		off.mustCode2(code, out)
		off.pace()
	}
	pf := filepath.Join(t.TempDir(), "chat-policy.json")
	os.WriteFile(pf, []byte(`{"chats":{"`+grp2+`":{"proactivePerDay":-1}}}`), 0o600)
	if err := NewPolicy(Config{PolicyPath: pf}).Load(); err == nil || !strings.Contains(err.Error(), "proactivePerDay") {
		t.Errorf("a negative daily limit loaded: %v", err)
	}
}

// A hideIntro chat's first agent post wears the plain mark, never the intro that names the agency.
func TestAHideIntroChatsFirstPostCarriesNoCompanyWord(t *testing.T) {
	e := botEnv(t, `"liveFreeze":true`, nil)
	e.mustCode2(e.proactive("The schedule page is ready to look at.", "first:hide"))
	e.pace()
	e.mustCode2(e.post(grp, map[string]any{"text": "The schedule page is ready to look at.", "kind": "proactive", "key": "first:other"}))
	if len(e.fl.texts) != 2 || e.fl.sent[0] != grp2 || e.fl.sent[1] != grp {
		t.Fatalf("sent %q to %v, want one post to each chat", e.fl.texts, e.fl.sent)
	}
	if got := e.fl.texts[0]; got != "✦ The schedule page is ready to look at." {
		t.Errorf("the hideIntro chat's first post: %q, want the plain mark and no company word", got)
	}
	if got := e.fl.texts[1]; !strings.HasPrefix(got, "✦ SISO assistant · ") {
		t.Errorf("another chat's first post keeps its intro: %q", got)
	}
}

func TestOwnerSelfChatDraftEditAndPhoneInvariant(t *testing.T) {
	const selfChat = "447000000001@s.whatsapp.net"
	e := botEnv(t, "", nil)
	e.st.UpsertChat(Chat{JID: selfChat, Name: "Self"})

	// 1. Draft sent via owner token API (sends row with agent=0, ok=1, kind="") in self-chat.
	e.st.LogSendKind(selfChat, "DRAFT1", true, false, "draft:1", "", "")
	if _, err := e.st.PutMessage(Message{ChatJID: selfChat, ID: "DRAFT1", FromMe: true, TS: e.now.Add(-2 * time.Minute).Unix(), Kind: "text", Text: "Draft v1 for Marek"}, true); err != nil {
		t.Fatal(err)
	}
	// 2. Message typed on phone in self-chat (from_me=1, NO sends row).
	if _, err := e.st.PutMessage(Message{ChatJID: selfChat, ID: "PHONE1", FromMe: true, TS: e.now.Add(-2 * time.Minute).Unix(), Kind: "text", Text: "my own note"}, true); err != nil {
		t.Fatal(err)
	}
	// 3. Stale owner-API-sent draft older than 15m.
	e.st.LogSendKind(selfChat, "DRAFT_OLD", true, false, "draft:old", "", "")
	if _, err := e.st.PutMessage(Message{ChatJID: selfChat, ID: "DRAFT_OLD", FromMe: true, TS: e.now.Add(-16 * time.Minute).Unix(), Kind: "text", Text: "Old draft"}, true); err != nil {
		t.Fatal(err)
	}
	e.pace()

	// Owner token edits API-sent self-chat draft inside 15m -> succeeds, unlabelled (no "✦ " added!).
	if code, out := e.edit(tok, selfChat, "DRAFT1", "Draft v2 for Marek"); code != 200 || out["edited"] != true {
		t.Fatalf("owner edit self-chat draft: %d %v, want 200 edited", code, out)
	}
	if len(e.fl.edits) != 1 || e.fl.edits[0] != "DRAFT1 Draft v2 for Marek" {
		t.Fatalf("edited text: %q, want unlabelled 'DRAFT1 Draft v2 for Marek'", e.fl.edits)
	}
	// Same words again -> 200 unchanged.
	e.pace()
	if code, out := e.edit(tok, selfChat, "DRAFT1", "Draft v2 for Marek"); code != 200 || out["unchanged"] != true {
		t.Fatalf("unchanged owner edit: %d %v, want 200 unchanged", code, out)
	}
	// Human-typed message on phone -> ALWAYS refused 404 not_agent_message even with owner token!
	if code, out := e.edit(tok, selfChat, "PHONE1", "tampered"); code != 404 || out["code"] != "not_agent_message" {
		t.Fatalf("human-typed phone message edit: %d %v, want 404 not_agent_message", code, out)
	}
	// Stale draft >15m -> 409 edit_window_closed.
	if code, out := e.edit(tok, selfChat, "DRAFT_OLD", "too late"); code != 409 || out["code"] != "edit_window_closed" {
		t.Fatalf("stale owner draft edit: %d %v, want 409 edit_window_closed", code, out)
	}
	// Agent token NEVER edits an owner-API-sent message (403 on personal chat, 404 on agent group).
	if code, _ := e.edit(atok, selfChat, "DRAFT1", "agent hijack"); code != 403 {
		t.Fatalf("agent edit self-chat: %d, want 403", code)
	}
	e.st.LogSendKind(grp2, "OWNER_GRP", true, false, "draft:grp", "", "")
	e.st.PutMessage(Message{ChatJID: grp2, ID: "OWNER_GRP", FromMe: true, TS: e.now.Add(-time.Minute).Unix(), Kind: "text", Text: "owner draft"}, true)
	if code, out := e.edit(atok, grp2, "OWNER_GRP", "agent hijack"); code != 404 || out["code"] != "not_agent_message" {
		t.Fatalf("agent edit owner group msg: %d %v, want 404 not_agent_message", code, out)
	}
}

func TestEditRespectsInternalOpsAndTierLimits(t *testing.T) {
	e := botEnv(t, `"internalOps":true,"tier":"ops","liveFreeze":true`, func(c *Config) { c.LiveFrozen = true })
	e.agentSaid(grp2, "OPS1", "proactive", "✦ P0 initial alert", time.Minute)
	// InternalOps edit allows PR#, SHA, LIVE wording, and 2000 chars.
	longOps := "P0 updated · PR #412 sha a1b2c3d deployed to live\n" + strings.Repeat("ok ", 600)
	if code, out := e.edit(atok, grp2, "OPS1", longOps); code != 200 || out["edited"] != true {
		t.Fatalf("ops edit: %d %v, want 200 edited", code, out)
	}
	e.pace()
	// Still refuses sk- key and Owen impersonation on edit!
	if code, out := e.edit(atok, grp2, "OPS1", "leaked sk-live-abcdefghijklmnop1234"); code != 422 || out["code"] != "unclean" {
		t.Fatalf("ops edit key leak: %d %v, want 422 unclean", code, out)
	}
	if code, out := e.edit(atok, grp2, "OPS1", "Owen here, fixed"); code != 422 || out["code"] != "unclean" {
		t.Fatalf("ops edit impersonation: %d %v, want 422 unclean", code, out)
	}
	if code, out := e.edit(atok, grp2, "OPS1", strings.Repeat("a", 2501)); code != 422 || out["code"] != "too_long" {
		t.Fatalf("ops edit >2500: %d %v, want 422 too_long", code, out)
	}
}
