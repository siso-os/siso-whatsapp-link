package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 0.5.1: WA_BREAKER_UNANSWERED, and what counts as an answer. Fixture jids and ids only.
// 0.6: only a real client message counts as an answer: not time, not a reaction, not the owner typing, not a sticker, not
// another bot, not one of our own labels.

const bot = "100000000099@s.whatsapp.net" // another bot in the group

func setupUnanswered(t *testing.T, n int) (*Store, *fakeLink, func(string) (int, string)) {
	st, fl, _, send := setupUnansweredH(t, n)
	return st, fl, send
}

func setupUnansweredH(t *testing.T, n int) (*Store, *fakeLink, http.Handler, func(string) (int, string)) {
	t.Helper()
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true, AgentUnanswered: n, ProactiveUnanswered: 1000, BotSenders: []string{bot}})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Add(-5 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	return st, fl, h, func(text string) (int, string) {
		w := asend(h, grp2, text)
		return w.Code, w.Body.String()
	}
}

func TestParseUnanswered(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want int
	}{
		{nil, 0}, {[]string{""}, 0}, {[]string{"abc"}, 0}, {[]string{"-3"}, 0},
		{[]string{"0"}, -1}, {[]string{"20"}, 20}, {[]string{" 7 "}, 7},
		{[]string{"", "9"}, 9},    // the new name unset: the older one still works
		{[]string{"20", "9"}, 20}, // the new name wins
		{[]string{"0", "9"}, -1},
	} {
		if got := parseUnanswered(c.in...); got != c.want {
			t.Errorf("parseUnanswered(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	for _, c := range []struct{ stored, limit int }{{0, 15}, {-1, 0}, {20, 20}} {
		if got := (Config{AgentUnanswered: c.stored}).unanswered(); got != c.limit {
			t.Errorf("Config{%d}.unanswered() = %d, want %d", c.stored, got, c.limit)
		}
	}
}

func TestUnansweredDefaultIs15(t *testing.T) {
	st, _, send := setupUnanswered(t, 0)
	agentSent(st, grp2, agentUnansweredDefault-1, 2*time.Hour) // 14 unanswered: still goes
	if code, body := send("fifteenth"); code != 200 {
		t.Fatalf("15th unanswered: %d %s", code, body)
	}
	if code, body := send("sixteenth"); code != 429 || !strings.Contains(body, "runaway breaker") {
		t.Fatalf("16th unanswered: %d %s, want 429 runaway", code, body)
	}
	if agentUnansweredDefault != 15 {
		t.Errorf("default is %d, want 15", agentUnansweredDefault)
	}
}

func TestUnansweredConfigurable(t *testing.T) {
	st, _, send := setupUnanswered(t, 20)
	agentSent(st, grp2, 19, 2*time.Hour)
	if code, body := send("twentieth"); code != 200 {
		t.Fatalf("20th with limit 20: %d %s", code, body)
	}
	if code, _ := send("twenty-first"); code != 429 {
		t.Fatalf("21st with limit 20: %d, want 429", code)
	}
}

func TestUnansweredOffKeepsBurstAndDuplicate(t *testing.T) {
	st, fl, h, send := setupUnansweredH(t, -1) // WA_BREAKER_UNANSWERED=0
	agentSent(st, grp2, 60, 2*time.Hour)       // far past any unanswered limit, outside the 10 min burst window, under the link's 150 a day
	if code, body := send("still allowed"); code != 200 {
		t.Fatalf("unanswered rule off: %d %s", code, body)
	}
	if code, body := send("still allowed"); code != 200 || !strings.Contains(body, "deduped") {
		t.Fatalf("the same words under the same key: %d %s", code, body)
	}
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"still allowed","kind":"proactive","key":"another-key"}`); w.Code != 409 || !strings.Contains(w.Body.String(), "duplicate") {
		t.Fatalf("the duplicate check still holds: %d %s", w.Code, w.Body)
	}
	agentSent(st, grp2, agentBurstDefault, time.Minute) // a real loop: 8 in the last 10 minutes
	if code, body := send("loop line"); code != 429 || !strings.Contains(body, "burst breaker") || !strings.Contains(body, "retryAfterMs") {
		t.Fatalf("the burst breaker still holds: %d %s", code, body)
	}
	if len(fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(fl.sent))
	}
}

func TestHealthReportsUnanswered(t *testing.T) {
	for _, c := range []struct{ stored, shown int }{{0, 15}, {20, 20}, {-1, 0}} {
		_, _, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, AgentUnanswered: c.stored})
		var hl struct {
			AgentBreaker struct{ Burst, Unanswered, DedupeSec int }
		}
		json.Unmarshal(do(h, "GET", "/health", atok, "").Body.Bytes(), &hl)
		if hl.AgentBreaker.Unanswered != c.shown || hl.AgentBreaker.Burst != agentBurstDefault || hl.AgentBreaker.DedupeSec != 60 {
			t.Errorf("stored %d: health breaker %+v, want unanswered %d, burst 8, dedupe 60", c.stored, hl.AgentBreaker, c.shown)
		}
	}
}

// Only a real client message opens the unanswered rule (0.6, Red Team A1/A2). Everything else leaves it shut.
func TestUnansweredOpensOnlyOnARealClientMessage(t *testing.T) {
	now := time.Now()
	blocked := func(t *testing.T) (*Store, func(string) (int, string)) {
		st, _, send := setupUnanswered(t, 0)
		agentSent(st, grp2, agentUnansweredDefault, 2*time.Hour)
		if code, _ := send("blocked"); code != 429 {
			t.Fatalf("setup: %d, want 429", code)
		}
		return st, send
	}
	shut := func(t *testing.T, what string, send func(string) (int, string)) {
		t.Helper()
		if code, body := send("still blocked after " + what); code != 429 || !strings.Contains(body, "runaway breaker") {
			t.Fatalf("%s opened the breaker: %d %s", what, code, body)
		}
	}
	t.Run("a real client message", func(t *testing.T) {
		st, send := blocked(t)
		st.PutMessage(Message{ChatJID: grp2, ID: "c9", Sender: bob, TS: now.Unix(), Kind: "text", Text: "can you check the booking page"}, true)
		if code, body := send("after the client wrote"); code != 200 {
			t.Fatalf("after a real client message: %d %s", code, body)
		}
	})
	t.Run("the clock never opens it", func(t *testing.T) {
		// The client last wrote three days ago and the agent's posts are two days old: more than 24 h on every side.
		st, _, send := setupUnanswered(t, 0)
		st.db.Exec(`UPDATE messages SET ts=? WHERE id='c0'`, now.Add(-72*time.Hour).Unix())
		agentSent(st, grp2, agentUnansweredDefault, 48*time.Hour)
		shut(t, "72 hours of silence", send)
		st.db.Exec(`UPDATE sends SET ts=ts-86400*30`)
		st.db.Exec(`UPDATE messages SET ts=ts-86400*30 WHERE id='c0'`)
		shut(t, "30 more days of silence", send)
	})
	t.Run("a reaction", func(t *testing.T) {
		st, send := blocked(t)
		st.NoteReaction(grp2, now.Unix())
		shut(t, "a thumbs-up", send)
	})
	t.Run("the owner typing", func(t *testing.T) {
		st, send := blocked(t)
		st.PutMessage(Message{ChatJID: grp2, ID: "own1", FromMe: true, TS: now.Unix(), Kind: "text", Text: "typed on the phone"}, true)
		shut(t, "the owner typing", send)
	})
	t.Run("a sticker", func(t *testing.T) {
		st, send := blocked(t)
		st.PutMessage(Message{ChatJID: grp2, ID: "s1", Sender: bob, TS: now.Unix(), Kind: "sticker"}, true)
		shut(t, "a sticker", send)
	})
	t.Run("another bot", func(t *testing.T) {
		st, send := blocked(t)
		st.PutMessage(Message{ChatJID: grp2, ID: "b1", Sender: bot, TS: now.Unix(), Kind: "text", Text: "build 41 is queued"}, true)
		shut(t, "another bot", send)
	})
	t.Run("a post wearing our label", func(t *testing.T) {
		st, send := blocked(t)
		for i, l := range []string{"SISO agent: hi", "✦ hi", "✦ SISO assistant · hi"} {
			st.PutMessage(Message{ChatJID: grp2, ID: "l" + string(rune('a'+i)), Sender: bob, TS: now.Unix(), Kind: "text", Text: l}, true)
		}
		shut(t, "a message wearing an agent label", send)
	})
	t.Run("the agent's own stored send", func(t *testing.T) {
		st, send := blocked(t)
		st.PutMessage(Message{ChatJID: grp2, ID: "agent1", FromMe: true, TS: now.Unix(), Kind: "text", Text: "✦ hi"}, true)
		st.LogSend(grp2, "agent1", true, true, "")
		shut(t, "its own send", send)
	})
}

// The older lock, when a gateway still asks for it (WA_PROACTIVE_UNANSWERED): three proactive cards in a row with no
// client message between, and a chat that never answers stops being written to.
func TestTheOlderProactiveLockStillHoldsWhenSet(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true,
		ProactiveUnanswered: 3, ProactivePerDay: -1})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Add(-90 * 24 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	for i, text := range []string{"card one", "card two", "card three"} {
		st.db.Exec(`UPDATE sends SET ts=ts-86400`) // a day apart, then a week apart: time is not the limit
		if w := asend(h, grp2, text); w.Code != 200 {
			t.Fatalf("card %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	st.db.Exec(`UPDATE sends SET ts=ts-86400*7`)
	if w := asend(h, grp2, "card four"); w.Code != 429 || !strings.Contains(w.Body.String(), "proactive") {
		t.Fatalf("4th proactive card to a silent chat, a week on: %d %s, want 429", w.Code, w.Body)
	}
	// A reply to a real client message is not held by it: the client is talking.
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "can you check the booking page"}, true)
	if w := areply(h, grp2, "checking now", "c1"); w.Code != 200 {
		t.Fatalf("reply after the client wrote: %d %s", w.Code, w.Body)
	}
	if len(fl.sent) != 4 {
		t.Errorf("sent %d, want 4", len(fl.sent))
	}
}

// 0.7: an unprompted post is held to a rate, not a lock. A chat gets its few a day whether or not
// anyone types back (an owner who reads "your job is done" never does), the fifth in a day waits, a reply is never
// counted, and only a long run with nobody there stops the chat.
func TestAnUnpromptedPostIsHeldToARateNotALock(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Add(-90 * 24 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	pace := func() { st.db.Exec(`UPDATE sends SET ts=ts-900`) } // a quarter of an hour apart: past the pace and the burst
	for i := 1; i <= proactivePerDayDefault; i++ {
		if w := asend(h, grp2, fmt.Sprintf("update %d of the day", i)); w.Code != 200 {
			t.Fatalf("update %d to a chat nobody types in: %d %s", i, w.Code, w.Body)
		}
		pace()
	}
	w := asend(h, grp2, "a fifth update the same day")
	var out struct {
		Code, Rule, Error string
		RetryAfterMs      int64
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 429 || out.Rule != "day" || out.Code != "breaker" || !strings.Contains(out.Error, "daily limit: 4 updates") {
		t.Fatalf("the fifth update in a day: %d %s, want 429 with the day's rule", w.Code, w.Body)
	}
	if hours := float64(out.RetryAfterMs) / 3.6e6; hours < 22 || hours > 24 {
		t.Errorf("retryAfterMs is %.1f h, want the moment the oldest leaves the 24 h window", hours)
	}
	if strings.Contains(out.Error, "burst") {
		t.Error("the day's limit must not read as the burst rule: a caller waits minutes for that one, hours for this")
	}
	// the person writes: their message gets its reply, and the day's count does not start again (attention is attention)
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "can you check the booking page"}, true)
	if w := areply(h, grp2, "checking now", "c1"); w.Code != 200 {
		t.Fatalf("a reply on a day that is full: %d %s", w.Code, w.Body)
	}
	pace()
	if w := asend(h, grp2, "a sixth thing, unprompted"); w.Code != 429 {
		t.Fatalf("an unprompted post after the client wrote, same day: %d %s, want 429", w.Code, w.Body)
	}
	// a day on, the chat gets its updates again
	st.db.Exec(`UPDATE sends SET ts=ts-86400`)
	st.db.Exec(`UPDATE messages SET ts=ts-86400 WHERE id='c1'`)
	if w := asend(h, grp2, "the next day's update"); w.Code != 200 {
		t.Fatalf("the next day: %d %s", w.Code, w.Body)
	}
	if len(fl.sent) != proactivePerDayDefault+2 {
		t.Errorf("sent %d, want %d", len(fl.sent), proactivePerDayDefault+2)
	}
}

// Nobody is there: a chat that has taken the default 15 agent messages with no word from a person stops, however slowly
// they came, and says what opens it.
func TestALongSilentRunStillStopsTheChat(t *testing.T) {
	st, _, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Add(-90 * 24 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	for i := 1; i <= agentUnansweredDefault; i++ {
		st.db.Exec(`UPDATE sends SET ts=ts-86400`) // one a day
		if w := asend(h, grp2, fmt.Sprintf("daily update %d", i)); w.Code != 200 {
			t.Fatalf("update %d: %d %s", i, w.Code, w.Body)
		}
	}
	st.db.Exec(`UPDATE sends SET ts=ts-86400`)
	w := asend(h, grp2, "one more into the silence")
	if w.Code != 429 || !strings.Contains(w.Body.String(), `"rule":"unanswered"`) || !strings.Contains(w.Body.String(), "reopens it") {
		t.Fatalf("the 16th message in a row with nobody there: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "retryAfterMs") {
		t.Error("waiting does not open it: no retryAfterMs")
	}
}

// The owner's reopen (0.7): the main token, a reason, once a day. It starts the unanswered run and the day's count again;
// it is not the agent's to call, not a way round the burst rule, and it does not lift a client's "stop".
func TestTheOwnerReopensAHeldChat(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Add(-90 * 24 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	for i := 0; i < 32; i++ { // 32 posts in a row since the person last wrote, all in the past day
		st.LogSendKind(grp2, fmt.Sprintf("old%d", i), true, true, fmt.Sprintf("k%d", i), string(KindProactive), "")
	}
	st.db.Exec(`UPDATE sends SET ts=ts-36000`)
	if w := asend(h, grp2, "the card that says sorry"); w.Code != 429 || !strings.Contains(w.Body.String(), "32 agent sends in a row") {
		t.Fatalf("setup: %d %s, want the unanswered rule", w.Code, w.Body)
	}
	reopen := func(token, chat, body string) *httptest.ResponseRecorder {
		return do(h, "POST", "/chats/"+chat+"/reopen", token, body)
	}
	why := `{"why":"the owner asked for one apology card and the new rules"}`
	if w := reopen(atok, grp2, why); w.Code != 403 {
		t.Fatalf("the agent token reopening its own chat: %d %s, want 403", w.Code, w.Body)
	}
	if w := reopen(tok, grp, why); w.Code != 404 {
		t.Fatalf("a chat that is not an agent chat: %d %s, want 404", w.Code, w.Body)
	}
	for _, body := range []string{``, `{}`, `{"why":"go"}`, `{"why":"` + strings.Repeat("x", reopenWhyMax+1) + `"}`} {
		if w := reopen(tok, grp2, body); w.Code != 400 {
			t.Fatalf("reopen with body %.20q: %d %s, want 400 (a reason is required)", body, w.Code, w.Body)
		}
	}
	w := reopen(tok, grp2, why)
	var out struct {
		Reopened bool
		At       int64
		Was      struct {
			Held, HeldBy    string
			Unanswered, Day int
		}
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || !out.Reopened || out.At == 0 || out.Was.Held != "all" || out.Was.HeldBy != "unanswered" || out.Was.Unanswered != 32 {
		t.Fatalf("reopen: %d %s", w.Code, w.Body)
	}
	// both counts start again: the cards go, up to the day's limit and no further
	st.db.Exec(`UPDATE sends SET ts=ts-900`)
	st.db.Exec(`UPDATE agent_reopen SET ts=ts-900`)
	for i := 1; i <= proactivePerDayDefault; i++ {
		if w := asend(h, grp2, fmt.Sprintf("card %d after the reopen", i)); w.Code != 200 {
			t.Fatalf("card %d after the reopen: %d %s", i, w.Code, w.Body)
		}
		st.db.Exec(`UPDATE sends SET ts=ts-900 WHERE ts>=(SELECT MAX(ts) FROM agent_reopen)`)
		st.db.Exec(`UPDATE agent_reopen SET ts=ts-900`)
	}
	if w := asend(h, grp2, "one too many"); w.Code != 429 || !strings.Contains(w.Body.String(), `"rule":"day"`) {
		t.Fatalf("past the day's limit after a reopen: %d %s", w.Code, w.Body)
	}
	// once a day: a second reopen is refused, so a loop cannot use it as a way round
	if w := reopen(tok, grp2, why); w.Code != 429 || !strings.Contains(w.Body.String(), "reopen_limit") || !strings.Contains(w.Body.String(), "retryAfterMs") {
		t.Fatalf("a second reopen the same day: %d %s, want 429 reopen_limit", w.Code, w.Body)
	}
	if len(fl.sent) != proactivePerDayDefault {
		t.Errorf("sent %d, want %d", len(fl.sent), proactivePerDayDefault)
	}
	// health shows when it was reopened; the reason is kept in the store and never served
	var hl struct{ AgentChatState map[string]chatState }
	body := do(h, "GET", "/health", atok, "").Body.String()
	json.Unmarshal([]byte(body), &hl)
	if s := hl.AgentChatState[grp2]; s.ReopenedAt == 0 || s.HeldBy != "day" || s.Held != "proactive" || s.OpensAt == 0 || s.Unanswered != proactivePerDayDefault {
		t.Errorf("health after the reopen: %+v", s)
	}
	if strings.Contains(body, "apology") {
		t.Error("health serves the reopen's reason")
	}
	var kept string
	st.db.QueryRow(`SELECT why FROM agent_reopen WHERE chat=?`, grp2).Scan(&kept)
	if !strings.Contains(kept, "apology card") {
		t.Errorf("the ledger row keeps the reason: %q", kept)
	}
}

func TestAReopenDoesNotLiftAClientsStop(t *testing.T) {
	st, _, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.Pause(grp2, "stop intent")
	w := do(h, "POST", "/chats/"+grp2+"/reopen", tok, `{"why":"the owner wants the weekly card to go"}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"paused":true`) {
		t.Fatalf("reopen of a paused chat: %d %s, want 200 that says it is still paused", w.Code, w.Body)
	}
	if !st.Paused(grp2) {
		t.Fatal("a reopen lifted the client's stop")
	}
	if w := asend(h, grp2, "hello again"); w.Code != 423 {
		t.Fatalf("a post to a chat that said stop, after a reopen: %d %s, want 423", w.Code, w.Body)
	}
}

// A post deleted for everyone stops counting as standing (0.7): the unanswered run and the day's count skip it, the
// store reads it as deleted, and the burst rule still counts what went over the wire.
func TestARevokedPostStopsCounting(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true, AgentBurst: 6})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Add(-90 * 24 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	for i := 1; i <= proactivePerDayDefault; i++ {
		id := fmt.Sprintf("wall%d", i)
		st.LogSendKind(grp2, id, true, true, "k"+id, string(KindProactive), "")
		st.PutMessage(Message{ChatJID: grp2, ID: id, FromMe: true, TS: time.Now().Add(-time.Hour).Unix(), Kind: "text", Text: "a long wall of text nobody asked for"}, true)
	}
	st.db.Exec(`UPDATE sends SET ts=ts-3600`)
	if w := asend(h, grp2, "the short card"); w.Code != 429 {
		t.Fatalf("setup: %d %s, want the day's limit", w.Code, w.Body)
	}
	revoke := func(id string) {
		t.Helper()
		if w := do(h, "POST", "/group/revoke", tok, `{"chat":"`+grp2+`","message_id":"`+id+`"}`); w.Code != 200 {
			t.Fatalf("revoke %s: %d %s", id, w.Code, w.Body)
		}
	}
	revoke("wall1")
	revoke("wall2")
	if len(fl.admin) != 2 {
		t.Fatalf("link revokes: %q", fl.admin)
	}
	var deleted, revoked int
	st.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat=? AND deleted=1 AND text_enc IS NULL`, grp2).Scan(&deleted)
	st.db.QueryRow(`SELECT COUNT(*) FROM sends WHERE chat=? AND revoked=1`, grp2).Scan(&revoked)
	if deleted != 2 || revoked != 2 {
		t.Fatalf("the store after two revokes: %d deleted messages, %d revoked ledger rows, want 2 and 2", deleted, revoked)
	}
	var hl struct{ AgentChatState map[string]chatState }
	json.Unmarshal(do(h, "GET", "/health", atok, "").Body.Bytes(), &hl)
	if s := hl.AgentChatState[grp2]; s.Day != 2 || s.Unanswered != 2 || s.Held != "" {
		t.Fatalf("health after the revokes: %+v, want 2 standing and nothing held", s)
	}
	if w := asend(h, grp2, "the short card"); w.Code != 200 {
		t.Fatalf("a post once the walls are down: %d %s", w.Code, w.Body)
	}
	// a link that could not revoke marks nothing
	fl.adminErr = errors.New("not an admin")
	if w := do(h, "POST", "/group/revoke", tok, `{"chat":"`+grp2+`","message_id":"wall3"}`); w.Code == 200 {
		t.Fatalf("a failed revoke answered 200")
	}
	st.db.QueryRow(`SELECT COUNT(*) FROM sends WHERE chat=? AND revoked=1`, grp2).Scan(&revoked)
	if revoked != 2 {
		t.Errorf("a failed revoke marked the ledger: %d rows", revoked)
	}
	// the burst rule counts what went over the wire, revoked or not: 4 walls + 1 card in the hour is under 6, a 6th send is the limit
	st.db.Exec(`UPDATE sends SET ts=?`, time.Now().Add(-time.Minute).Unix())
	st.db.Exec(`DELETE FROM sends WHERE id NOT LIKE 'wall%' AND agent=0`)
	if n, _ := st.AgentSentToChat(grp2, time.Now().Add(-10*time.Minute)); n != 5 {
		t.Errorf("the burst rule's count: %d, want 5 (revoked ones too)", n)
	}
}
