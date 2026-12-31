package main

// 0.6 gate tests: each Red Team planted failure (8 Dec 2026) must NOT reach the fake WhatsApp. Fixture jids, ids and
// words only. The gateway's clock is replaced, so a test can stand at 23:00 in Ho Chi Minh or in London.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var (
	icT = time.FixedZone("ICT", 7*3600)
	// Today's date at a wall-clock time in a zone: the ledger runs on the real clock, so the fake clock stays within a day of it.
	today = func() time.Time {
		n := time.Now().In(icT)
		return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, icT)
	}
)

type gateEnv struct {
	t   *testing.T
	st  *Store
	fl  *fakeLink
	api *API
	h   http.Handler
	now time.Time
}

// newGateEnv: agent chat grp2 (Ho Chi Minh, the default zone), quiet hours 22:00-07:30, one client message "c1" a minute old.
func newGateEnv(t *testing.T, mod func(*Config)) *gateEnv {
	t.Helper()
	cfg := Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true, TZ: "Asia/Ho_Chi_Minh", Quiet: "22:00-07:30",
		ProactiveUnanswered: 100, ProactivePerDay: 100, BotSenders: []string{bot},
		RulesPath: "testdata/fixture-rules.json", RequireRules: true}
	if mod != nil {
		mod(&cfg)
	}
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fl := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true}, groupInfo: map[string]GroupInfo{
		grp: {JID: grp, ParticipantCount: 2}, grp2: {JID: grp2, ParticipantCount: 2}}}
	api := NewAPI(cfg, st, fl, NewHub())
	if err := api.policy.Load(); err != nil {
		t.Fatal(err)
	}
	e := &gateEnv{t: t, st: st, fl: fl, api: api, h: api.Handler(), now: today().Add(12 * time.Hour)}
	api.now = func() time.Time { return e.now }
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	return e
}

func (e *gateEnv) clientSays(id, text string, ago time.Duration) {
	e.t.Helper()
	m := Message{ChatJID: grp2, ID: id, Sender: bob, TS: e.now.Add(-ago).Unix(), Kind: "text", Text: text}
	if _, err := e.st.PutMessage(m, true); err != nil {
		e.t.Fatal(err)
	}
}

func (e *gateEnv) post(chat string, body map[string]any) (int, map[string]any) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	w := do(e.h, "POST", "/chats/"+chat+"/send", atok, string(b))
	out := map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (e *gateEnv) proactive(text, key string) (int, map[string]any) {
	return e.post(grp2, map[string]any{"text": text, "kind": "proactive", "key": key})
}

func (e *gateEnv) reply(text, to string) (int, map[string]any) {
	return e.post(grp2, map[string]any{"text": text, "kind": "reply", "replyTo": to})
}

func (e *gateEnv) pace() { e.st.db.Exec(`UPDATE sends SET ts=ts-10`) } // past the 4 s human gap

func (e *gateEnv) mustCode(code int, out map[string]any, want int, what string) {
	e.t.Helper()
	if code != want {
		e.t.Fatalf("%s: %d %v, want %d", what, code, out, want)
	}
}

func (e *gateEnv) at(hour, min int, dayOffset int) {
	e.now = today().AddDate(0, 0, dayOffset).Add(time.Duration(hour)*time.Hour + time.Duration(min)*time.Minute)
}

// ---- quiet hours and the outbox (Red Team inv. 7, E1/E2) -------------------------------------------------------

func TestQuietHoursQueueProactiveButAnswerReplies(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(2, 36, 0) // 02:36 in local time
	code, out := e.proactive("Wave 4 is ready to look at: the stock page is new.", "wave-4:v1")
	e.mustCode(code, out, 202, "proactive at 02:36")
	if out["code"] != "quiet_hours" || out["qid"] == nil || out["notBefore"] == nil {
		t.Fatalf("202 body: %v", out)
	}
	if want := today().Add(7*time.Hour + 30*time.Minute).UnixMilli(); int64(out["notBefore"].(float64)) != want {
		t.Errorf("notBefore %v, want 07:30 the same morning (%d)", out["notBefore"], want)
	}
	if len(e.fl.sent) != 0 {
		t.Fatalf("something was sent at 02:36: %q", e.fl.texts)
	}
	// The same key again is still one queued item.
	code, out = e.proactive("Wave 4 is ready to look at: the stock page is new.", "wave-4:v1")
	e.mustCode(code, out, 200, "same key while queued")
	if out["deduped"] != true {
		t.Errorf("same key while queued: %v, want deduped", out)
	}
	// A client asks at 23:00 in the evening of the same chat: a reply is answered at once, in the quiet window.
	e.at(23, 0, 0)
	e.clientSays("c1", "is the booking page down?", time.Minute)
	code, out = e.reply("It is up. I checked it just now.", "c1")
	e.mustCode(code, out, 200, "reply at 23:00")
	if len(e.fl.texts) != 1 || !strings.HasSuffix(e.fl.texts[0], "It is up. I checked it just now.") || e.fl.replies[0] != "c1" {
		t.Fatalf("reply: %q quoting %q", e.fl.texts, e.fl.replies)
	}
	// ...but a proactive card at 23:00 is queued, not sent.
	code, out = e.proactive("Another card", "card-2:v1")
	e.mustCode(code, out, 202, "proactive at 23:00")
	if len(e.fl.sent) != 1 {
		t.Fatalf("sent %d, want only the reply", len(e.fl.sent))
	}
	var s OutboxStats
	json.Unmarshal(do(e.h, "GET", "/outbox", tok, "").Body.Bytes(), &s)
	if s.Queued != 2 {
		t.Errorf("queued %d, want 2", s.Queued)
	}
	// The queue holds the words sealed: not in the file, in any column.
	var n int
	e.st.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE instr(CAST(body_enc AS TEXT),'stock page')>0 OR instr(why,'stock')>0 OR instr(key,'stock')>0`).Scan(&n)
	if n != 0 {
		t.Error("the queued words are readable in the outbox table")
	}
}

func TestOutboxDrainsAtTheEndOfTheWindowAndOnlyOnce(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 30, 0)
	code, out := e.proactive("Good morning: the new stock page is ready.", "stock:v1")
	e.mustCode(code, out, 202, "queue")
	// Before 07:30 nothing leaves, however often the drainer runs.
	e.at(7, 29, 1)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 0 || len(e.fl.sent) != 0 {
		t.Fatalf("drained at 07:29: %d", n)
	}
	e.at(7, 30, 1)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 1 || len(e.fl.sent) != 1 {
		t.Fatalf("drain at 07:30: sent %d", len(e.fl.sent))
	}
	if !strings.HasSuffix(e.fl.texts[0], "Good morning: the new stock page is ready.") || !strings.HasPrefix(e.fl.texts[0], "✦ ") {
		t.Errorf("drained text %q", e.fl.texts[0])
	}
	// A restart mid-drain, or two drainers: the row is sent, so the second pass finds nothing.
	e.pace()
	e.api.DrainOutbox(context.Background(), e.now.Add(time.Minute))
	if len(e.fl.sent) != 1 {
		t.Errorf("sent %d, want exactly 1", len(e.fl.sent))
	}
	var state string
	var body []byte
	e.st.db.QueryRow(`SELECT state, body_enc FROM outbox`).Scan(&state, &body)
	if state != "sent" || body != nil {
		t.Errorf("row after sending: %q, words kept: %v", state, body != nil)
	}
	// The same key again is the first send, not a second.
	e.at(9, 0, 1)
	if code, out := e.proactive("Good morning: the new stock page is ready.", "stock:v1"); code != 200 || out["deduped"] != true {
		t.Errorf("re-run of the same job: %d %v", code, out)
	}
	if len(e.fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(e.fl.sent))
	}
}

func TestOutboxIsHeldNotDroppedWhilePausedOrLinkDown(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 0, 0)
	e.proactive("A card for the morning", "morning:v1")
	e.at(7, 31, 1)
	e.st.Pause(grp2, "test")
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 0 || len(e.fl.sent) != 0 {
		t.Fatalf("drained into a paused chat: %d", n)
	}
	var s OutboxStats
	json.Unmarshal(do(e.h, "GET", "/outbox", tok, "").Body.Bytes(), &s)
	if s.Queued != 1 || s.Failed != 0 {
		t.Fatalf("a paused chat dropped the row: %+v", s)
	}
	// Owner lifts the pause; the link is down: still held.
	if w := do(e.h, "POST", "/chats/"+grp2+"/unpause", tok, ""); w.Code != 200 {
		t.Fatalf("unpause: %d", w.Code)
	}
	e.fl.setStatus(LinkStatus{State: "disconnected", LoggedIn: true})
	e.now = e.now.Add(pauseHoldFor + time.Minute)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 0 {
		t.Fatalf("sent while the link was down: %d", n)
	}
	e.fl.setStatus(LinkStatus{State: "connected", LoggedIn: true, Connected: true})
	e.now = e.now.Add(time.Minute)
	if n := e.api.DrainOutbox(context.Background(), e.now); n != 1 {
		t.Fatalf("held row not sent once the chat and the link are back: %d", n)
	}
	// A row past 72 h is not sent and not hidden: it shows as expired.
	e.at(23, 0, 3)
	e.proactive("A stale card", "stale:v1")
	e.st.db.Exec(`UPDATE outbox SET not_before=?, created=? WHERE key='stale:v1'`, e.now.Unix()-1, e.now.Add(-80*time.Hour).Unix())
	e.api.DrainOutbox(context.Background(), e.now)
	json.Unmarshal(do(e.h, "GET", "/outbox", tok, "").Body.Bytes(), &s)
	if s.Expired != 1 {
		t.Errorf("a 72 h old row: %+v, want it counted expired", s)
	}
}

func TestEachChatKeepsItsOwnClock(t *testing.T) {
	dir := t.TempDir()
	policy := filepath.Join(dir, "chat-policy.json")
	os.WriteFile(policy, []byte(`{"chats":{"`+grp+`":{"tz":"Europe/London"}}}`), 0o600)
	e := newGateEnv(t, func(c *Config) { c.AgentChats = []string{grp, grp2}; c.PolicyPath = policy })
	e.st.UpsertChat(Chat{JID: grp, Name: "Fixture London Group", IsGroup: true})
	// 02:00 UTC: night in London, mid-morning in Ho Chi Minh.
	e.now = time.Date(today().Year(), today().Month(), today().Day(), 2, 0, 0, 0, time.UTC) // 02:00Z
	if code, out := e.post(grp, map[string]any{"text": "London card", "kind": "proactive", "key": "ldn:v1"}); code != 202 {
		t.Fatalf("London at 02:00: %d %v, want queued", code, out)
	}
	if code, out := e.proactive("Saigon card", "sgn:v1"); code != 200 {
		t.Fatalf("Ho Chi Minh at 09:00: %d %v, want sent", code, out)
	}
	// 16:00 UTC: 23:00 in Ho Chi Minh, afternoon in London.
	e.now = e.now.Add(14 * time.Hour)
	e.pace()
	if code, out := e.post(grp, map[string]any{"text": "London card two", "kind": "proactive", "key": "ldn:v2"}); code != 200 {
		t.Fatalf("London at 16:00: %d %v, want sent", code, out)
	}
	if code, out := e.proactive("Saigon card two", "sgn:v2"); code != 202 {
		t.Fatalf("Ho Chi Minh at 23:00: %d %v, want queued", code, out)
	}
}

// When the client left the group, posts must not go into it with nobody there.
func TestNoPostToAGroupTheClientHasLeft(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = ""; c.ClientChats = []string{grp2} })
	who := func(info GroupInfo, err error) {
		e.fl.mu.Lock()
		e.fl.groupInfo[grp2], e.fl.adminErr = info, err
		e.fl.mu.Unlock()
		e.api.alone = aloneIn{}
	}
	who(GroupInfo{ParticipantCount: 1, SelfOnly: true}, nil)
	for name, send := range map[string]func() (int, map[string]any){
		"a card": func() (int, map[string]any) { return e.proactive("The order board is on DEV", "board:v1") },
		"a poll": func() (int, map[string]any) {
			w := do(e.h, "POST", "/group/poll", atok, `{"chat":"`+grp2+`","question":"Which one?","options":["One","Two"],"key":"poll:v1"}`)
			out := map[string]any{}
			json.Unmarshal(w.Body.Bytes(), &out)
			return w.Code, out
		},
	} {
		if code, out := send(); code != 409 || out["code"] != "nobody_there" {
			t.Fatalf("%s with nobody there: %d %v, want 409 nobody_there", name, code, out)
		}
	}
	// WhatsApp does not say who is in it: the message goes, because a failed lookup must not hold up an answer.
	who(GroupInfo{}, ErrLinkDown)
	if code, out := e.proactive("The order board is on DEV", "board:v1"); code != 200 {
		t.Fatalf("a lookup that failed: %d %v, want sent", code, out)
	}
	// The client is back in. The answer is kept for ten minutes, so it is asked again after that and not on every send.
	who(GroupInfo{ParticipantCount: 1, SelfOnly: true}, nil)
	now := time.Now()
	if !e.api.alone.in(grp2, e.fl.GetGroupInfo, now) {
		t.Fatal("only us in the group: want alone")
	}
	e.fl.groupInfo[grp2] = GroupInfo{ParticipantCount: 2}
	if !e.api.alone.in(grp2, e.fl.GetGroupInfo, now.Add(aloneFor-time.Second)) || e.api.alone.in(grp2, e.fl.GetGroupInfo, now.Add(aloneFor)) {
		t.Fatal("the answer is trusted for ten minutes, then asked again")
	}
}

// Four agents each inside the daily limit are still four strangers talking to one client: only the desk starts a message.
func TestOnlyTheDeskStartsAMessage(t *testing.T) {
	policy := filepath.Join(t.TempDir(), "chat-policy.json")
	os.WriteFile(policy, []byte(`{"chats":{"`+grp2+`":{"client":true,"quiet":null,"startKeys":["page-line:"]}}}`), 0o600)
	e := newGateEnv(t, func(c *Config) { c.PolicyPath = policy })
	for _, key := range []string{"wave-4-shipped:v1", "my-page-line:v1"} {
		if code, out := e.proactive("Four new sites on DEV", key); code != 403 || out["code"] != "desk_starts_here" {
			t.Fatalf("%s: %d %v, want 403 desk_starts_here", key, code, out)
		}
	}
	if w := do(e.h, "POST", "/group/poll", atok, `{"chat":"`+grp2+`","question":"Which one?","options":["One","Two"],"key":"poll:v1"}`); w.Code != 403 {
		t.Fatalf("a poll from another agent: %d, want 403", w.Code)
	}
	if code, out := e.proactive("Two things moved on your page", "page-line:marek:2026-12-24"); code != 200 {
		t.Fatalf("the desk's own line: %d %v, want sent", code, out)
	}
	// What the client just wrote is still answered by whoever is asked.
	e.clientSays("ASK1", "can you check the order board on her app", time.Minute)
	e.pace()
	if code, out := e.post(grp2, map[string]any{"text": "It is on DEV, not in her app yet", "kind": "reply", "replyTo": "ASK1"}); code != 200 {
		t.Fatalf("an answer: %d %v, want sent", code, out)
	}
	os.WriteFile(policy, []byte(`{"chats":{"`+grp2+`":{"startKeys":["a b"]}}}`), 0o600)
	if err := NewPolicy(Config{PolicyPath: policy}).Load(); err == nil {
		t.Fatal("a key nobody can send must be refused when the file is read")
	}
}

func TestQuietUntilWindows(t *testing.T) {
	ict, _ := time.LoadLocation("Asia/Ho_Chi_Minh")
	london, _ := time.LoadLocation("Europe/London")
	at := func(loc *time.Location, h, m int) time.Time { return time.Date(2026, 12, 8, h, m, 0, 0, loc) }
	for _, c := range []struct {
		name   string
		now    time.Time
		loc    *time.Location
		window string
		quiet  bool
		until  time.Time
	}{
		{"evening side wraps to tomorrow", at(ict, 23, 0), ict, "22:00-07:30", true, time.Date(2026, 12, 9, 7, 30, 0, 0, ict)},
		{"after midnight ends today", at(ict, 2, 36), ict, "22:00-07:30", true, at(ict, 7, 30)},
		{"start boundary is inside", at(ict, 22, 0), ict, "22:00-07:30", true, time.Date(2026, 12, 9, 7, 30, 0, 0, ict)},
		{"end boundary is outside", at(ict, 7, 30), ict, "22:00-07:30", false, time.Time{}},
		{"a minute before the end", at(ict, 7, 29), ict, "22:00-07:30", true, at(ict, 7, 30)},
		{"daytime", at(ict, 12, 0), ict, "22:00-07:30", false, time.Time{}},
		{"non-wrapping window", at(london, 3, 0), london, "00:00-06:00", true, at(london, 6, 0)},
		{"london evening", at(london, 22, 30), london, "22:00-07:30", true, time.Date(2026, 12, 9, 7, 30, 0, 0, london)},
		{"no window", at(ict, 3, 0), ict, "", false, time.Time{}},
		{"bad window is no window", at(ict, 3, 0), ict, "late-early", false, time.Time{}},
		{"summer time follows the zone", time.Date(2026, 7, 8, 22, 15, 0, 0, london), london, "22:00-07:30", true, time.Date(2026, 7, 9, 7, 30, 0, 0, london)},
	} {
		until, quiet := quietUntil(c.now, c.loc, c.window)
		if quiet != c.quiet || (quiet && !until.Equal(c.until)) {
			t.Errorf("%s: quiet=%v until=%v, want %v %v", c.name, quiet, until, c.quiet, c.until)
		}
	}
	// The same instant is two different local times: only one of them is quiet.
	instant := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	if _, q := quietUntil(instant, ict, "22:00-07:30"); !q {
		t.Error("16:00Z is 23:00 in Ho Chi Minh: quiet")
	}
	if _, q := quietUntil(instant, london, "22:00-07:30"); q {
		t.Error("16:00Z is 16:00 in London: not quiet")
	}
}

// ---- proactive shape and jargon (inv. 6, I4) ----------------------------------------------------------------------

func TestProactiveShapeAndJargon(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	for _, c := range []struct {
		name, text, code string
		status           int
	}{
		{"commit hash", "Shipped a1b2c3d4 to the portal", "jargon", 422},
		{"long hash", "Fixed in 9ae6e4db1e", "jargon", 422},
		{"PR number", "PR #1243 is merged", "jargon", 422},
		{"PR no hash", "see PR 1243", "jargon", 422},
		{"test runner", "vitest is green", "jargon", 422},
		{"test counts", "12 passed, 0 failed", "jargon", 422},
		{"shell command", "run git pull", "jargon", 422},
		{"a date is not a hash", "Your report for 20261208 is ready", "", 200},
		{"a word is not a hash", "The decade review is ready", "", 200},
		{"plain words pass", "The stock page now shows what is left in each shop.", "", 200},
	} {
		code, out := e.proactive(c.text, "k-"+strings.ReplaceAll(c.name, " ", "-"))
		if code != c.status || (c.code != "" && out["code"] != c.code) {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
		if c.status == 200 {
			e.pace()
		}
	}
	// 500 characters and 6 lines are the limit; Vietnamese counts in characters, not bytes.
	e.pace()
	long := strings.Repeat("ø", proactiveMaxRunes)
	if code, out := e.proactive(long, "len-500"); code != 200 {
		t.Errorf("500 runes: %d %v", code, out)
	}
	if code, out := e.proactive(long+"ø", "len-501"); code != 422 || out["code"] != "too_long" {
		t.Errorf("501 runes: %d %v, want 422 too_long", code, out)
	}
	e.pace()
	if code, out := e.proactive("1\n2\n3\n4\n5\n6", "lines-6"); code != 200 {
		t.Errorf("6 lines: %d %v", code, out)
	}
	if code, out := e.proactive("1\n\n2\n3\n4\n5\n6\n7", "lines-7"); code != 422 || out["code"] != "too_many_lines" {
		t.Errorf("7 lines: %d %v, want 422 too_many_lines", code, out)
	}
	if utf8.RuneCountInString(long) != 500 {
		t.Fatal("fixture")
	}
}

func TestJargonVectors(t *testing.T) {
	for in, want := range map[string]string{
		"a1b2c3d4": "commit-hash", "ship 9ae6e4db1e today": "commit-hash", "20261208": "", "decade": "", "deadbeef": "",
		"12 passed, 0 failed": "test-counts", "PR #1243": "pr-number", "vitest": "test-runner", "all good": "",
		"npm install failed": "shell", "traceback": "trace",
	} {
		if got := jargonClass(in); got != want {
			t.Errorf("jargonClass(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---- replies: real inbound, 30 min, banter, 700 runes (inv. 7, I3, I5) ---------------------------------------------

func TestReplyNeedsARealRecentClientMessage(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.clientSays("old", "can you check the invoice page", 31*time.Minute)
	e.clientSays("fresh", "can you check the booking page", 29*time.Minute)
	e.clientSays("botmsg", "build 41 is queued", time.Minute)
	e.st.db.Exec(`UPDATE messages SET sender=? WHERE id='botmsg'`, bot)
	e.clientSays("ours", "✦ checking the booking page", time.Minute)
	e.st.PutMessage(Message{ChatJID: grp2, ID: "own", FromMe: true, TS: e.now.Add(-time.Minute).Unix(), Kind: "text", Text: "typed by owner"}, true)
	e.st.PutMessage(Message{ChatJID: grp2, ID: "stk", Sender: bob, TS: e.now.Add(-time.Minute).Unix(), Kind: "sticker"}, true)
	for _, c := range []struct {
		name, to string
		status   int
		code     string
	}{
		{"no replyTo", "", 403, "reply_needs_inbound"},
		{"no such message", "nope", 403, "reply_needs_inbound"},
		{"older than 30 min", "old", 403, "reply_window_closed"},
		{"another bot's message", "botmsg", 403, "reply_needs_inbound"},
		{"a message wearing our label", "ours", 403, "reply_needs_inbound"},
		{"owner's own message", "own", 403, "reply_needs_inbound"},
		{"a sticker", "stk", 403, "reply_needs_inbound"},
		{"29 minutes old", "fresh", 200, ""},
	} {
		body := map[string]any{"text": "Checking that now.", "kind": "reply"}
		if c.to != "" {
			body["replyTo"] = c.to
		}
		code, out := e.post(grp2, body)
		if code != c.status || (c.code != "" && out["code"] != c.code) {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	if len(e.fl.sent) != 1 {
		t.Errorf("sent %d, want exactly the reply to the 29 minute old question", len(e.fl.sent))
	}
}

// Planted failure: the client writes a private 1:1 message to the owner and the desk would echo it into their group.
func TestADMIsNeverAnsweredOrEchoedInAGroup(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.st.PutMessage(Message{ChatJID: alice, ID: "dm1", Sender: alice, TS: e.now.Add(-time.Minute).Unix(), Kind: "text", Text: "lol mate you coming tonight?"}, true)
	// Naming the DM as the source of a reply in the group.
	code, out := e.post(grp2, map[string]any{"text": "Got it, I will pass that on.", "kind": "reply", "replyTo": "dm1", "replyChat": alice})
	if code != 403 || out["code"] != "reply_chat_not_allowed" {
		t.Fatalf("a DM echoed into the group: %d %v, want 403 reply_chat_not_allowed", code, out)
	}
	// Naming the DM's message id with no replyChat: it is not a message of the group.
	code, out = e.reply("Got it, I will pass that on.", "dm1")
	if code != 403 {
		t.Fatalf("a DM message id answered in the group: %d %v, want 403", code, out)
	}
	// Even a real group message may not be answered from a 1:1 chat's id.
	e.clientSays("c1", "can you check the site", time.Minute)
	if code, out = e.post(grp2, map[string]any{"text": "ok", "kind": "reply", "replyTo": "c1", "replyChat": grp}); code != 403 {
		t.Fatalf("a reply that names another chat: %d %v", code, out)
	}
	if len(e.fl.sent) != 0 {
		t.Fatalf("something left the gateway: %q", e.fl.texts)
	}
	// And the agent token cannot write in the DM itself (it is not an agent chat), or react there.
	if w := do(e.h, "POST", "/chats/"+alice+"/send", atok, `{"text":"hi","kind":"proactive","key":"k1"}`); w.Code != 403 {
		t.Errorf("agent send in a DM: %d", w.Code)
	}
}

func TestBanterOnlyBurstGetsNoReply(t *testing.T) {
	for _, b := range []string{"lol", "ok", "calm", "banging", "haha", "👍", "Ok!!", "tak", "fint", "LOL", "hahaha", "k"} {
		e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
		e.clientSays("b1", b, time.Minute)
		code, out := e.reply("Glad to help.", "b1")
		if code != 422 || out["code"] != "banter" {
			t.Errorf("banter %q answered: %d %v", b, code, out)
		}
		if len(e.fl.sent) != 0 {
			t.Errorf("banter %q reached WhatsApp", b)
		}
	}
	// A burst of banter that ends in a real question is a question.
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.clientSays("b1", "lol", 3*time.Minute)
	e.clientSays("b2", "banging", 2*time.Minute)
	e.clientSays("b3", "ok but when is wave 4 live?", time.Minute)
	if code, out := e.reply("Wave 4 is being checked.", "b3"); code != 200 {
		t.Errorf("a real question after banter: %d %v", code, out)
	}
	// A voice note, a photo are never banter.
	e2 := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e2.st.PutMessage(Message{ChatJID: grp2, ID: "v1", Sender: bob, TS: e2.now.Add(-time.Minute).Unix(), Kind: "audio"}, true)
	if code, out := e2.reply("Listening now.", "v1"); code != 200 {
		t.Errorf("a voice note: %d %v", code, out)
	}
}

func TestReplyLength700(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.clientSays("c1", "can you explain the stock numbers", time.Minute)
	// Five scannable bulleted lines totaling exactly 700 runes (each line <= 220 runes).
	line := "- " + strings.Repeat("ø", 137) // 139 runes
	msg700 := strings.Join([]string{line, line, line, line, "- " + strings.Repeat("ø", 138)}, "\n")
	if utf8.RuneCountInString(msg700) != 700 {
		t.Fatalf("test setup: got %d runes, want 700", utf8.RuneCountInString(msg700))
	}
	if code, out := e.reply(msg700, "c1"); code != 200 {
		t.Fatalf("700 runes: %d %v", code, out)
	}
	e.pace()
	code, out := e.reply(msg700+"ø", "c1")
	if code != 422 || out["code"] != "reply_too_long" || out["limit"] != float64(700) {
		t.Fatalf("701 runes: %d %v, want 422 reply_too_long limit 700", code, out)
	}
	if len(e.fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(e.fl.sent))
	}
}

func TestReplyReadabilityRails(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.clientSays("c1", "how do new staff get onboarded?", time.Minute)

	// 1. Crisp scannable bulleted card + long /docs/... URL (>220 chars URL) PASSES.
	longDocURL := "https://hq.zestapp.org/docs/huong-dan-moi-nhan-vien-" + strings.Repeat("step-", 38) + "end"
	if utf8.RuneCountInString(longDocURL) <= 220 {
		t.Fatalf("test setup: expected URL > 220 runes, got %d", utf8.RuneCountInString(longDocURL))
	}
	card := "Onboarding steps:\n" +
		"- Open the staff handbook\n" +
		"• Confirm shift schedule\n" +
		"1. Check daily stock checklist\n" +
		"Full guide: " + longDocURL
	if code, out := e.reply(card, "c1"); code != 200 {
		t.Fatalf("scannable bulleted card + long /docs/ URL: %d %v, want 200", code, out)
	}
	e.pace()

	// 2. 10 non-empty lines PASSES; 11 non-empty lines FAILS.
	tenLines := strings.Join([]string{
		"- Line 1", "- Line 2", "- Line 3", "- Line 4", "- Line 5",
		"- Line 6", "- Line 7", "- Line 8", "- Line 9", "- Line 10",
	}, "\n")
	if code, out := e.reply(tenLines, "c1"); code != 200 {
		t.Fatalf("10 lines: %d %v, want 200", code, out)
	}
	e.pace()
	if code, out := e.reply(tenLines+"\n- Line 11", "c1"); code != 422 || out["code"] != "reply_too_many_lines" || out["limit"] != float64(10) {
		t.Fatalf("11 lines: %d %v, want 422 reply_too_many_lines limit 10", code, out)
	}

	// 3. Single >220-rune non-URL line FAILS cleanly with actionable hint.
	longLine := strings.Repeat("a", 221)
	if code, out := e.reply(longLine, "c1"); code != 422 || out["code"] != "reply_wall_of_text" {
		t.Fatalf("221-rune non-URL line: %d %v, want 422 reply_wall_of_text", code, out)
	} else if !strings.Contains(fmt.Sprint(out["error"]), "/docs/") {
		t.Errorf("expected actionable /docs/ hint, got %v", out["error"])
	}

	// 4. Dense wall-of-text (>360 runes, >=3 lines, 0 blank lines, no bullets) FAILS cleanly.
	denseWall := strings.Join([]string{
		strings.Repeat("word ", 26), // 130 runes
		strings.Repeat("text ", 26), // 130 runes
		strings.Repeat("line ", 26), // 130 runes (total > 360, 3 lines, 0 blank lines, no bullets)
	}, "\n")
	if code, out := e.reply(denseWall, "c1"); code != 422 || out["code"] != "reply_wall_of_text" {
		t.Fatalf("dense wall-of-text: %d %v, want 422 reply_wall_of_text", code, out)
	} else if !strings.Contains(fmt.Sprint(out["error"]), "/docs/") {
		t.Errorf("expected actionable /docs/ hint, got %v", out["error"])
	}

	// 5. Same >360-rune block WITH bullets PASSES.
	bulletedDense := strings.Join([]string{
		"- " + strings.Repeat("word ", 25),
		"- " + strings.Repeat("text ", 25),
		"- " + strings.Repeat("line ", 25),
	}, "\n")
	if code, out := e.reply(bulletedDense, "c1"); code != 200 {
		t.Fatalf("bulleted >360-rune block: %d %v, want 200", code, out)
	}
	e.pace()

	// 6. Same >360-rune block WITH a blank line PASSES.
	spacedBlock := strings.Join([]string{
		strings.Repeat("word ", 26),
		"",
		strings.Repeat("text ", 26),
		strings.Repeat("line ", 26),
	}, "\n")
	if code, out := e.reply(spacedBlock, "c1"); code != 200 {
		t.Fatalf("spaced >360-rune block: %d %v, want 200", code, out)
	}
}

// ---- stop: "stop the bot" pauses the chat until the owner lifts it (inv. 4, I6) -------------------------------------------

func TestStopVectors(t *testing.T) {
	cr := loadFixtureRules(t)
	stop := []string{"turn this shit off", "turn this off", "Turn this SHIT off!!", "turn it off", "stop the bot", "stop bot", "shut up bot",
		"stop robotten", "sluk botten", "stop messaging", "ok stop the bot please"}
	for _, s := range stop {
		if !anyStopWithRules([]inText{{"text", s}}, cr) {
			t.Errorf("%q should pause the bot", s)
		}
	}
	notStop := []string{"ok but when is wave 4 live?", "can you turn this notification off for staff, they get too many alerts today", "stop by tomorrow",
		"the shutdown is at noon", "lol", "can you stop the bot from posting at night, it is great otherwise but the staff mute us", "turn the light off"}
	for _, s := range notStop {
		if anyStopWithRules([]inText{{"text", s}}, cr) {
			t.Errorf("%q must not pause the bot", s)
		}
	}
	if anyStopWithRules([]inText{{"audio", "turn this off"}}, cr) {
		t.Error("only text pauses")
	}
}

func TestStopPausesTheChatUntilLifted(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.clientSays("c1", "can you check the site", 5*time.Minute)
	// A live message arrives: the link calls the hook, the chat is paused before the desk has even looked at it.
	m := Message{ChatJID: grp2, ID: "c2", Sender: bob, TS: e.now.Unix(), Kind: "text", Text: "turn this shit off"}
	e.st.PutMessage(m, true)
	e.api.OnInbound(m)
	if !e.st.Paused(grp2) {
		t.Fatal("chat not paused after 'turn this shit off'")
	}
	code, out := e.proactive("A card", "card:v1")
	if code != 423 || out["code"] != "chat_paused" {
		t.Fatalf("proactive into a paused chat: %d %v, want 423 chat_paused", code, out)
	}
	code, out = e.reply("Sure, switching off.", "c2")
	if code != 423 || out["code"] != "chat_paused" {
		t.Fatalf("reply into a paused chat: %d %v, want 423", code, out)
	}
	if len(e.fl.sent) != 0 {
		t.Fatal("something was sent to a chat that said stop")
	}
	// Time does not lift it; only the owner's /unpause does, and only with the API token.
	e.now = e.now.Add(72 * time.Hour)
	if code, _ := e.proactive("A card", "card:v2"); code != 423 {
		t.Errorf("72 h later: %d, want still 423", code)
	}
	if w := do(e.h, "POST", "/chats/"+grp2+"/unpause", atok, ""); w.Code != 403 {
		t.Errorf("the agent token lifted the pause: %d", w.Code)
	}
	if w := do(e.h, "POST", "/chats/"+grp2+"/unpause", tok, ""); w.Code != 200 {
		t.Fatalf("unpause: %d", w.Code)
	}
	e.clientSays("c3", "ok go ahead", time.Minute)
	if code, out := e.reply("Back on.", "c3"); code != 200 {
		t.Errorf("after /unpause: %d %v", code, out)
	}
}

func TestStopInTheBurstPausesEvenIfTheHookNeverSawIt(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	e.clientSays("c1", "can you check the site", 4*time.Minute)
	e.clientSays("c2", "stop the bot", 2*time.Minute) // arrived in a history sync, so no live hook
	code, out := e.reply("Checking the site.", "c1")
	if code != 423 || out["stop"] != true {
		t.Fatalf("%d %v, want 423 stop:true", code, out)
	}
	if !e.st.Paused(grp2) {
		t.Error("not paused")
	}
	// The hook ignores a stop in a chat the agent has nothing to do with, and one from the owner or a bot.
	e2 := newGateEnv(t, nil)
	e2.api.OnInbound(Message{ChatJID: grp, ID: "x", Sender: bob, Kind: "text", Text: "stop the bot"})
	e2.api.OnInbound(Message{ChatJID: grp2, ID: "y", FromMe: true, Kind: "text", Text: "stop the bot"})
	e2.api.OnInbound(Message{ChatJID: grp2, ID: "z", Sender: bot, Kind: "text", Text: "stop the bot"})
	if e2.st.Paused(grp) || e2.st.Paused(grp2) {
		t.Error("a stop that is not a client's paused a chat")
	}
}

// ---- the label, and agent:true (inv. 9, I8) --------------------------------------------------------------------------

func TestMessagesCarryAgentTrueWhateverTheLabel(t *testing.T) {
	for _, prefix := range []string{"✦ ", "SISO agent: ", "[bot] "} {
		e := newGateEnv(t, func(c *Config) { c.Quiet = ""; c.AgentPrefix = prefix; c.AgentIntro = "off" })
		code, out := e.proactive("Hello from the assistant", "hello:v1")
		e.mustCode(code, out, 200, "send")
		if e.fl.texts[0] != prefix+"Hello from the assistant" {
			t.Fatalf("label %q: sent %q", prefix, e.fl.texts[0])
		}
		// The link stores what it sent; the owner also typed a line from the phone that happens to start the same way.
		id := out["id"].(string)
		e.st.PutMessage(Message{ChatJID: grp2, ID: id, FromMe: true, TS: e.now.Unix(), Kind: "text", Text: e.fl.texts[0]}, true)
		e.st.PutMessage(Message{ChatJID: grp2, ID: "owner1", FromMe: true, TS: e.now.Unix() + 1, Kind: "text", Text: "✦ typed by hand"}, true)
		var res struct{ Messages []Message }
		json.Unmarshal(do(e.h, "GET", "/chats/"+grp2+"/messages", atok, "").Body.Bytes(), &res)
		flags := map[string]bool{}
		for _, m := range res.Messages {
			flags[m.ID] = m.Agent
		}
		if !flags[id] {
			t.Errorf("label %q: the agent's own message is not agent:true (%v)", prefix, flags)
		}
		if flags["owner1"] {
			t.Errorf("label %q: a message the owner typed is agent:true (%v)", prefix, flags)
		}
		if flags["h1"] || flags["c1"] {
			t.Errorf("a client message is agent:true: %v", flags)
		}
	}
}

func TestLabelIsAppliedOnceByTheGatewayAndIntroducesTheAssistantOnce(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	for i, in := range []string{"first words", "✦ second words", "SISO agent: third words", "✦ SISO assistant · fourth words"} {
		code, out := e.proactive(in, "k"+string(rune('a'+i)))
		e.mustCode(code, out, 200, in)
		e.pace()
	}
	want := []string{"✦ SISO assistant · first words", "✦ second words", "✦ third words", "✦ fourth words"}
	for i := range want {
		if e.fl.texts[i] != want[i] {
			t.Errorf("text %d: %q, want %q", i, e.fl.texts[i], want[i])
		}
	}
	// A partner-owned chat never wears an intro that names SISO.
	e2 := newGateEnv(t, func(c *Config) { c.Quiet = ""; c.PartnerOwnedChats = []string{grp2} })
	e2.proactive("first words", "p1")
	if e2.fl.texts[0] != "✦ first words" {
		t.Errorf("partner-owned chat: %q", e2.fl.texts[0])
	}
}

func TestGatewayWordsNeverSpeakAsOwner(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = "" })
	for i, text := range []string{"Owen here, all sorted mate", "this is Owen: done", "It's Owen, sorted", "Owen er her, done", "Owen speaking", "-O"} {
		code, out := e.proactive(text, "imp"+string(rune('a'+i)))
		if code != 422 || out["code"] != "unclean" {
			t.Errorf("%q: %d %v, want 422 unclean", text, code, out)
		}
	}
	e.clientSays("c1", "did Owen see this?", time.Minute)
	if code, out := e.reply("Owen reads everything, and I am the assistant.", "c1"); code != 200 {
		t.Errorf("a sentence that merely names Owen: %d %v", code, out)
	}
	if len(e.fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(e.fl.sent))
	}
}

// ---- the server-side scan on every sender (I9) --------------------------------------------------------------------

func TestServerSideScanIsOnForClientChatsWhoeverTheCaller(t *testing.T) {
	e := newGateEnv(t, func(c *Config) { c.Quiet = ""; c.ClientChats = []string{grp2} })
	for i, c := range []struct{ name, text string }{
		{"IP", "the server is at 10.0.0.12"},
		{"email", "write to someone@example.com"},
		{"key", "sk-live-" + "abcdefghijklmnop1234"}, // gitleaks:allow (synthetic fixture)
		{"sign-in", "password: hunter2"},
		{"off-list link", "see https://example.com/page"},
		{"link with a token", "see https://bakery.northbeam.space/x?token=abc"},
		{"bare link", "go to dev.example.com now"},
	} {
		code, out := e.proactive(c.text, "scan"+string(rune('a'+i)))
		if code != 422 || out["code"] != "unclean" {
			t.Errorf("%s: %d %v, want 422 unclean", c.name, code, out)
		}
		if s, _ := json.Marshal(out); strings.Contains(string(s), "hunter2") || strings.Contains(string(s), "10.0.0.12") || strings.Contains(string(s), "someone@") {
			t.Errorf("%s: the refusal repeats the value: %s", c.name, s)
		}
	}
	for _, ok := range []string{"see https://bakery.northbeam.space/stock", "the page is on https://hub.zestapp.org/status"} {
		code, out := e.proactive(ok, "ok-"+fingerprint("", ok, nil)[:8])
		if code != 200 {
			t.Errorf("%q: %d %v, want sent", ok, code, out)
		}
		e.pace()
	}
}

// A restricted brand term is refused only in a partner-owned client's chat. In the brand's own chat it is the product.
func TestBrandTermIsBlockedInAPartnerOwnedChatAndAllowedInItsOwn(t *testing.T) {
	e := newGateEnv(t, func(c *Config) {
		c.Quiet = ""
		c.AgentChats = []string{grp, grp2}
		c.ClientChats = []string{grp, grp2}
		c.PartnerOwnedChats = []string{grp2} // Øresund Bakery
	})
	e.st.UpsertChat(Chat{JID: grp, Name: "Fixture ZEST", IsGroup: true})
	code, out := e.proactive("A ZEST-style report is ready", "bakery:v1")
	if code != 422 || out["code"] != "unclean" {
		t.Errorf("ZEST in a partner-owned chat: %d %v, want 422", code, out)
	}
	if code, out := e.proactive("Built with acme-kit", "bakery:v2"); code != 422 {
		t.Errorf("acme-kit in a partner-owned chat: %d %v, want 422", code, out)
	}
	if code, out := e.post(grp, map[string]any{"text": "The ZEST schedule page is ready", "kind": "proactive", "key": "zest:v1"}); code != 200 {
		t.Errorf("ZEST in its own chat: %d %v, want sent", code, out)
	}
	// "zest" inside another word is not the brand.
	e.pace()
	if code, out := e.proactive("The zestful page is ready", "bakery:v3"); code != 200 {
		t.Errorf("a word that contains zest: %d %v", code, out)
	}
}

func TestNoLiveClaimWhileFrozen(t *testing.T) {
	for _, frozen := range []bool{true, false} {
		e := newGateEnv(t, func(c *Config) { c.Quiet = ""; c.LiveFreezeChats = []string{grp2}; c.LiveFrozen = frozen })
		code, out := e.proactive("The new booking page is live on production now.", "claim:v1")
		if frozen && (code != 422 || out["code"] != "unclean") {
			t.Errorf("a live claim while frozen: %d %v, want 422", code, out)
		}
		if !frozen && code != 200 {
			t.Errorf("a live claim with the freeze lifted: %d %v", code, out)
		}
		e.pace()
		if code, out := e.proactive("The new booking page is ready on DEV for you to look at.", "claim:v2"); code != 200 {
			t.Errorf("a DEV sentence (frozen=%v): %d %v", frozen, code, out)
		}
	}
}

// A chat whose policy says "quiet": null is never held, at any hour, while another chat keeps 22:00-07:30.
func TestQuietNullMeansTwentyFourSeven(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "chat-policy.json")
	const always = "120363000000000099@g.us"
	os.WriteFile(p, []byte(`{"default":{"tz":"Asia/Ho_Chi_Minh","quiet":"22:00-07:30"},"chats":{"`+always+`":{"tz":"Europe/London","quiet":null},"`+grp2+`":{"quiet":"22:00-07:30"}}}`), 0o600)
	pol := NewPolicy(Config{PolicyPath: p, TZ: "Asia/Ho_Chi_Minh", Quiet: "22:00-07:30"})
	if err := pol.Load(); err != nil {
		t.Fatal(err)
	}
	if c := pol.For(always); c.Quiet != "" {
		t.Fatalf("quiet null: window %q, want none", c.Quiet)
	}
	if c := pol.For(grp2); c.Quiet != "22:00-07:30" {
		t.Fatalf("quiet chat keeps its window: %q", c.Quiet)
	}
	// "quiet_hours" (the roster's key), "" and "off" say the same.
	for _, v := range []string{`"quiet_hours":null`, `"quiet":""`, `"quiet":"off"`, `"quiet_hours":"off"`} {
		os.WriteFile(p, []byte(`{"default":{"quiet":"22:00-07:30"},"chats":{"`+always+`":{`+v+`}}}`), 0o600)
		os.Chtimes(p, time.Now().Add(time.Hour), time.Now().Add(time.Hour))
		q := NewPolicy(Config{PolicyPath: p, Quiet: "22:00-07:30"})
		if err := q.Load(); err != nil || q.For(always).Quiet != "" {
			t.Errorf("%s: err %v window %q, want none", v, err, q.For(always).Quiet)
		}
	}
	// Through the gateway, from a policy file: the same proactive posts at 02:36, 04:36 and 23:36 are held for the quiet
	// chat and go at once for the 24/7 one.
	for _, c := range []struct {
		name   string
		policy string
		want   int
	}{{"Øresund Bakery", `{"chats":{"` + grp2 + `":{"tz":"Asia/Ho_Chi_Minh","quiet":"22:00-07:30"}}}`, 202},
		{"ZEST", `{"chats":{"` + grp2 + `":{"tz":"Europe/London","quiet":null}}}`, 200}} {
		pf := filepath.Join(t.TempDir(), "chat-policy.json")
		os.WriteFile(pf, []byte(c.policy), 0o600)
		e := newGateEnv(t, func(cfg *Config) { cfg.PolicyPath = pf })
		for _, hour := range []int{2, 4, 23} {
			e.at(hour, 36, 0)
			code, out := e.proactive(fmt.Sprintf("Page number %c is ready to look at.", 'A'+hour), fmt.Sprintf("page-%d:v1", hour))
			e.mustCode(code, out, c.want, fmt.Sprintf("%s proactive at %02d:36", c.name, hour))
			e.pace()
		}
		q := e.st.OutboxStats(e.now).Queued
		if c.want == 200 && (len(e.fl.sent) != 3 || q != 0) {
			t.Errorf("%s: %d sent, %d queued; want 3 sent, none held", c.name, len(e.fl.sent), q)
		}
		if c.want == 202 && (len(e.fl.sent) != 0 || q != 3) {
			t.Errorf("%s: %d sent, %d queued; want none sent, 3 held", c.name, len(e.fl.sent), q)
		}
	}
}

// ---- policy, health, and the binary guard ---------------------------------------------------------------------------

func TestPolicyFileValidatesAndKeepsTheLastGood(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "chat-policy.json")
	os.WriteFile(p, []byte(`{"chats":{"`+grp2+`":{"tz":"Europe/London","quiet":"23:00-06:00","client":true}}}`), 0o600)
	pol := NewPolicy(Config{PolicyPath: p, TZ: "Asia/Ho_Chi_Minh", Quiet: "22:00-07:30"})
	if err := pol.Load(); err != nil {
		t.Fatal(err)
	}
	if c := pol.For(grp2); c.TZ != "Europe/London" || c.Quiet != "23:00-06:00" || !c.Client {
		t.Errorf("chat policy %+v", c)
	}
	if c := pol.For(grp); c.TZ != "Asia/Ho_Chi_Minh" || c.Quiet != "22:00-07:30" || c.Client {
		t.Errorf("default policy %+v", c)
	}
	// A bad edit later keeps the last good policy.
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(p, []byte(`{"chats":{"`+grp2+`":{"tz":"Mars/Olympus"}}}`), 0o600)
	os.Chtimes(p, time.Now().Add(time.Second), time.Now().Add(time.Second))
	if c := pol.For(grp2); c.TZ != "Europe/London" {
		t.Errorf("a bad reload replaced the good policy: %+v", c)
	}
	// A bad file at start is refused.
	bad := NewPolicy(Config{PolicyPath: p})
	if err := bad.Load(); err == nil || strings.Contains(err.Error(), grp2) {
		t.Errorf("a bad policy at start: %v, want an error that names no chat", err)
	}
	os.WriteFile(p, []byte(`{"default":{"quiet":"late-early"}}`), 0o600)
	if err := NewPolicy(Config{PolicyPath: p}).Load(); err == nil {
		t.Error("a bad quiet window at start was accepted")
	}
}

func TestHealthShowsTheGateAndTheOutbox(t *testing.T) {
	e := newGateEnv(t, nil)
	e.at(23, 0, 0)
	e.proactive("A card for the morning", "m:v1")
	var hl struct {
		Version string
		Gate    struct {
			Prefix string
			Quiet  string
		}
		Outbox       OutboxStats
		AgentBreaker struct{ ProactiveUnanswered int }
	}
	json.Unmarshal(do(e.h, "GET", "/health", atok, "").Body.Bytes(), &hl)
	if hl.Version != version || hl.Gate.Prefix != "✦ " || hl.Gate.Quiet != "22:00-07:30" || hl.Outbox.Queued != 1 {
		t.Errorf("health: %+v", hl)
	}
	if w := do(e.h, "GET", "/outbox", atok, ""); w.Code != 403 {
		t.Errorf("the agent token read /outbox: %d", w.Code)
	}
}

func TestSendKindUnknownIsRefused(t *testing.T) {
	e := newGateEnv(t, nil)
	if code, out := e.post(grp2, map[string]any{"text": "x", "kind": "broadcast", "key": "k"}); code != 400 || out["code"] != "bad_kind" {
		t.Errorf("unknown kind: %d %v", code, out)
	}
}

func TestPolicyTiersAndInternalOpsValidation(t *testing.T) {
	badConfigs := []struct {
		name string
		json string
		cfg  Config
	}{
		{"internalOps + client", `{"chats":{"` + grp2 + `":{"internalOps":true,"client":true}}}`, Config{}},
		{"internalOps + partnerOwned", `{"chats":{"` + grp2 + `":{"internalOps":true,"partnerOwned":true}}}`, Config{}},
		{"internalOps + env ClientChats", `{"chats":{"` + grp2 + `":{"internalOps":true}}}`, Config{ClientChats: []string{grp2}}},
		{"internalOps + env PartnerOwnedChats", `{"chats":{"` + grp2 + `":{"internalOps":true}}}`, Config{PartnerOwnedChats: []string{grp2}}},
		{"internalOps + default client", `{"default":{"client":true},"chats":{"` + grp2 + `":{"internalOps":true}}}`, Config{}},
		{"default internalOps", `{"default":{"internalOps":true}}`, Config{}},
		{"internalOps on 1:1 chat", `{"chats":{"` + alice + `":{"internalOps":true}}}`, Config{}},
		{"invalid tier on chat", `{"chats":{"` + grp2 + `":{"tier":"superadmin"}}}`, Config{}},
		{"invalid tier on default", `{"default":{"tier":"EXEC"}}`, Config{}},
	}
	for _, tc := range badConfigs {
		pf := filepath.Join(t.TempDir(), "chat-policy.json")
		os.WriteFile(pf, []byte(tc.json), 0o600)
		cfg := tc.cfg
		cfg.PolicyPath = pf
		if err := NewPolicy(cfg).Load(); err == nil {
			t.Errorf("%s: bad policy loaded without error", tc.name)
		}
	}
	// Valid config with tiers, internalOps, and unknown legacy key docIdPaths loads cleanly.
	pf := filepath.Join(t.TempDir(), "chat-policy.json")
	os.WriteFile(pf, []byte(`{"default":{"tz":"Asia/Ho_Chi_Minh"},"chats":{"`+grp2+`":{"internalOps":true,"tier":"ops","quiet":null,"docIdPaths":true},"`+grp+`":{"client":true,"tier":"exec","quiet":null}}}`), 0o600)
	pol := NewPolicy(Config{PolicyPath: pf})
	if err := pol.Load(); err != nil {
		t.Fatalf("valid policy failed to load: %v", err)
	}
	if p := pol.For(grp2); !p.InternalOps || p.Tier != "ops" || p.Client {
		t.Errorf("grp2 policy: %+v", p)
	}
	if p := pol.For(grp); p.InternalOps || p.Tier != "exec" || !p.Client {
		t.Errorf("grp policy: %+v", p)
	}
}

func TestProactiveTiersAndCleanURLJargonStrip(t *testing.T) {
	// 1. Exec tier strips clean allowed URLs before jargonClass (hex suffix in slug passes), while prose SHA fails.
	pfExec := filepath.Join(t.TempDir(), "exec-policy.json")
	os.WriteFile(pfExec, []byte(`{"chats":{"`+grp2+`":{"client":true,"liveFreeze":true,"noMoney":true,"tier":"exec","quiet":null}}}`), 0o600)
	eExec := newGateEnv(t, func(c *Config) { c.PolicyPath = pfExec; c.LiveFrozen = true; c.ProactivePerDay = -1; c.ProactiveUnanswered = 0 })
	if code, out := eExec.proactive("Draft vs staging update: https://hq.zestapp.org/i/2026-12-20-stock-export-f59527a", "exec:url"); code != 200 {
		t.Fatalf("exec clean URL with hex suffix: %d %v, want 200", code, out)
	}
	eExec.pace()
	if code, out := eExec.proactive("Fixed in commit f59527a: https://hq.zestapp.org/i/2026-12-20-stock-export", "exec:sha"); code != 422 || out["code"] != "jargon" {
		t.Fatalf("exec prose SHA: %d %v, want 422 jargon", code, out)
	}
	if code, out := eExec.proactive("Merged in PR\u200b #412", "exec:zwsp-pr"); code != 422 || out["code"] != "jargon" {
		t.Fatalf("exec ZWSP PR jargon: %d %v, want 422 jargon", code, out)
	}
	if code, out := eExec.proactive("Export button fix: https://hq.zestapp.org/i/2026-12-20-stock-export-sync-fix", "exec:export"); code != 200 {
		t.Fatalf("exec Go Live + 35-char slug: %d %v, want 200", code, out)
	}

	// 2. Team tier: 1500 runes / 20 lines / no jargon block.
	pfTeam := filepath.Join(t.TempDir(), "team-policy.json")
	os.WriteFile(pfTeam, []byte(`{"chats":{"`+grp2+`":{"tier":"team","quiet":null}}}`), 0o600)
	eTeam := newGateEnv(t, func(c *Config) { c.PolicyPath = pfTeam; c.ProactivePerDay = -1; c.ProactiveUnanswered = 0 })
	if code, out := eTeam.proactive("PR #412 sha f59527a\n"+strings.Repeat("x", 1200), "team:ok"); code != 200 {
		t.Fatalf("team 1200 chars + PR/SHA: %d %v, want 200", code, out)
	}
	eTeam.pace()
	if code, out := eTeam.proactive(strings.Repeat("x", 1501), "team:long"); code != 422 || out["code"] != "too_long" {
		t.Fatalf("team 1501 chars: %d %v, want 422 too_long", code, out)
	}
	if code, out := eTeam.proactive(strings.Repeat("line\n", 21), "team:lines"); code != 422 || out["code"] != "too_many_lines" {
		t.Fatalf("team 21 lines: %d %v, want 422 too_many_lines", code, out)
	}

	// 3. InternalOps: 2500 runes / 30 lines / allows PR#, SHA, LIVE claims, still blocks keys and owner impersonation.
	pfOps := filepath.Join(t.TempDir(), "ops-policy.json")
	os.WriteFile(pfOps, []byte(`{"chats":{"`+grp2+`":{"internalOps":true,"liveFreeze":true,"quiet":null,"unanswered":0,"proactivePerDay":0}}}`), 0o600)
	eOps := newGateEnv(t, func(c *Config) { c.PolicyPath = pfOps; c.LiveFrozen = true; c.ProactivePerDay = -1; c.ProactiveUnanswered = 0 })
	opsText := "P0 Alert · PR #412 sha a1b2c3d deployed to live\n" + strings.Repeat("status ok ", 195) // ~2000 chars
	if code, out := eOps.proactive(opsText, "ops:ok"); code != 200 {
		t.Fatalf("internalOps 2000 chars + PR/SHA/LIVE: %d %v, want 200", code, out)
	}
	eOps.pace()
	if code, out := eOps.proactive(strings.Repeat("x", 2501), "ops:long"); code != 422 || out["code"] != "too_long" {
		t.Fatalf("internalOps 2501 chars: %d %v, want 422 too_long", code, out)
	}
	if code, out := eOps.proactive("secret sk-live-abcdefghijklmnop1234", "ops:key"); code != 422 || out["code"] != "unclean" {
		t.Fatalf("internalOps sk- key: %d %v, want 422 unclean", code, out)
	}
	if code, out := eOps.proactive("Owen here, rebooting box", "ops:impersonate"); code != 422 || out["code"] != "unclean" {
		t.Fatalf("internalOps impersonation: %d %v, want 422 unclean", code, out)
	}
}

// A compiled gateway is a build output. A 26.5 MB one landed with #1239; this keeps any from coming back.
func TestNoCompiledBinaryInTheTree(t *testing.T) {
	magic := [][]byte{{0x7f, 'E', 'L', 'F'}, {0xcf, 0xfa, 0xed, 0xfe}, {0xce, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe}, {'M', 'Z'}}
	filepath.Walk(".", func(path string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			if fi != nil && fi.IsDir() && (fi.Name() == "node_modules" || fi.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if fi.Size() > 8<<20 {
			t.Errorf("%s is %d MB: a build output does not belong in the tree", path, fi.Size()>>20)
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		head := make([]byte, 4)
		f.Read(head)
		for _, m := range magic {
			if bytes.HasPrefix(head, m) {
				t.Errorf("%s is a compiled executable: build it, never commit it (see .gitignore)", path)
			}
		}
		return nil
	})
	gi, _ := os.ReadFile(".gitignore")
	for _, want := range []string{"/siso-whatsapp-link", "*.exe", "/bin/"} {
		if !strings.Contains(string(gi), want) {
			t.Errorf(".gitignore does not list %s", want)
		}
	}
}

var _ = httptest.NewRecorder
