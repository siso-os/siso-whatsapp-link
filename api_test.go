package main

// Tests run against a fake link and fixture chats only: no WhatsApp, no real names or numbers.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeLink struct {
	sent      []string
	texts     []string
	images    []fakeImage
	reads     int
	status    LinkStatus
	mu        sync.Mutex
	media     []byte // what Download returns; nil fails it
	downloads int
	replies   []string   // the message id each send quoted ("" for none)
	mentions  [][]string // the mentioned JIDs passed to each send
	reacts    []string   // "<id> <emoji>" per reaction
	sendErr   error    // when set, Send and SendImage fail with it
	admin     []string // group admin calls: "<verb> <chat> <args>"
	adminErr  error
	groupInfo map[string]GroupInfo
	polls     []string // "<chat> <question> | <options>" per poll
	pollVotes []string // "<chat> <pollID> | <options>" per vote
	edits     []string // "<id> <new words>" per edit
	editErr   error
	n         int
}

type fakeImage struct {
	chat, caption string
	img           OutImage
}

func (f *fakeLink) Status() LinkStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeLink) setStatus(s LinkStatus) {
	f.mu.Lock()
	f.status = s
	f.mu.Unlock()
}
func (f *fakeLink) QR() (string, bool)  { return "", false }
func (f *fakeLink) StartPairing() error { return nil }
func (f *fakeLink) Download(ctx context.Context, raw []byte) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloads++
	if f.media == nil {
		return nil, "", errors.New("no")
	}
	return f.media, "audio/ogg; codecs=opus", nil
}
func (f *fakeLink) Thumbnail(raw []byte) []byte { return nil }
func (f *fakeLink) MarkRead(ctx context.Context, chat string, msgs []Message) error {
	f.reads++
	return nil
}
func quoteID(q *Quote) string {
	if q == nil {
		return ""
	}
	return q.ID
}
func (f *fakeLink) Send(ctx context.Context, chat, text string, reply *Quote, mentions []string) (string, error) {
	if f.sendErr != nil {
		return "", f.sendErr
	}
	f.sent = append(f.sent, chat)
	f.texts = append(f.texts, text)
	f.replies = append(f.replies, quoteID(reply))
	f.mentions = append(f.mentions, append([]string(nil), mentions...))
	f.n++
	if f.n == 1 {
		return "SENT1", nil
	}
	return "SENT" + strings.Repeat("x", f.n), nil
}
func (f *fakeLink) SendImage(ctx context.Context, chat string, img OutImage, caption string, reply *Quote, mentions []string) (string, error) {
	if f.sendErr != nil {
		return "", f.sendErr
	}
	f.sent = append(f.sent, chat)
	f.images = append(f.images, fakeImage{chat, caption, img})
	f.replies = append(f.replies, quoteID(reply))
	f.mentions = append(f.mentions, append([]string(nil), mentions...))
	return "IMG1", nil
}
func (f *fakeLink) React(ctx context.Context, chat string, target Quote, emoji string) (string, error) {
	f.reacts = append(f.reacts, target.ID+" "+emoji)
	return "REACT1", nil
}
func (f *fakeLink) Edit(ctx context.Context, chat, id, text string) error {
	if f.editErr != nil {
		return f.editErr
	}
	f.edits = append(f.edits, id+" "+text)
	return nil
}
func (f *fakeLink) SetGroupName(ctx context.Context, chat, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admin = append(f.admin, "name "+chat+" "+name)
	return f.adminErr
}
func (f *fakeLink) SetGroupTopic(ctx context.Context, chat, topic string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admin = append(f.admin, "topic "+chat+" "+topic)
	return f.adminErr
}
func (f *fakeLink) GetGroupInfo(ctx context.Context, chat string) (GroupInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.adminErr != nil {
		return GroupInfo{}, f.adminErr
	}
	if f.groupInfo != nil {
		if info, ok := f.groupInfo[chat]; ok {
			return info, nil
		}
	}
	return GroupInfo{JID: chat, Name: "Test Group", ParticipantCount: 1, SelfOnly: true, SelfIsAdmin: true}, nil
}
func (f *fakeLink) Revoke(ctx context.Context, chat, id, sender string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.admin = append(f.admin, "revoke "+chat+" "+id+" "+sender)
	return f.adminErr
}
func (f *fakeLink) SendPoll(ctx context.Context, chat, question string, options []string, selectable int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return "", f.sendErr
	}
	f.n++
	f.polls = append(f.polls, fmt.Sprintf("%s %s | %s | %d", chat, question, strings.Join(options, ","), selectable))
	return fmt.Sprintf("POLL%d", f.n), nil
}
func (f *fakeLink) VotePoll(ctx context.Context, chat, pollID string, options []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErr != nil {
		return "", f.sendErr
	}
	f.n++
	f.pollVotes = append(f.pollVotes, fmt.Sprintf("%s %s | %s", chat, pollID, strings.Join(options, ",")))
	return fmt.Sprintf("VOTE%d", f.n), nil
}
func (f *fakeLink) RequestHistory(ctx context.Context, oldest Message) error { return nil }
func (f *fakeLink) DisplayName(jid, stored string) string                    { return stored }

const (
	alice = "100000000001@s.whatsapp.net"
	bob   = "100000000002@s.whatsapp.net"
	grp   = "120000000000000001@g.us"
	grp2  = "120000000000000002@g.us"
	tok   = "test-token"
	atok  = "test-agent-token"
)

func setup(t *testing.T, send bool) (*Store, *fakeLink, http.Handler, string) {
	t.Helper()
	return setupCfg(t, Config{Token: tok, SendEnabled: send})
}

func setupCfg(t *testing.T, cfg Config) (*Store, *fakeLink, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fl := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true}}
	return st, fl, NewAPI(cfg, st, fl, NewHub()).Handler(), dir
}

func seed(t *testing.T, st *Store) {
	t.Helper()
	st.UpsertChat(Chat{JID: alice, Name: "Fixture Alice"})
	st.UpsertChat(Chat{JID: grp, Name: "Fixture Group", IsGroup: true})
	put := func(m Message, live bool) {
		if _, err := st.PutMessage(m, live); err != nil {
			t.Fatal(err)
		}
	}
	put(Message{ChatJID: alice, ID: "a1", Sender: alice, TS: 100, Kind: "text", Text: "hello from the fixture"}, false)
	put(Message{ChatJID: alice, ID: "a2", FromMe: true, TS: 200, Kind: "text", Text: "a reply"}, false)
	put(Message{ChatJID: grp, ID: "g1", Sender: bob, SenderName: "Bob", TS: 300, Kind: "image", Text: "a caption", HasThumb: true}, true)
	put(Message{ChatJID: grp, ID: "g2", Sender: bob, TS: 400, Kind: "text", Text: "Banana bread recipe"}, true)
}

func do(h http.Handler, method, path, auth string, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHealthzPublicContract(t *testing.T) {
	link := &fakeLink{}
	api := NewAPI(Config{Token: tok}, nil, link, NewHub())
	api.now = func() time.Time { return api.started.Add(3750 * time.Millisecond) }
	h := api.Handler()
	for _, connected := range []bool{false, true} {
		link.setStatus(LinkStatus{Connected: connected, Detail: "private fixture"})
		w := do(h, "GET", "/healthz", "", "")
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("healthz: %d, %v", w.Code, w.Header())
		}
		want := fmt.Sprintf(`{"ok":true,"version":%q,"connected":%t,"uptime_s":3}`, version, connected)
		if strings.TrimSpace(w.Body.String()) != want {
			t.Errorf("unexpected public health response for connected=%t", connected)
		}
	}
}

func TestAuth(t *testing.T) {
	_, _, h, _ := setup(t, false)
	for _, p := range []string{"/health", "/chats", "/rolodex", "/search?q=x", "/chats/" + alice + "/messages"} {
		if w := do(h, "GET", p, "", ""); w.Code != 401 {
			t.Errorf("%s without token: %d", p, w.Code)
		}
		if w := do(h, "GET", p, "wrong", ""); w.Code != 401 {
			t.Errorf("%s wrong token: %d", p, w.Code)
		}
	}
	if w := do(h, "GET", "/healthz", "", ""); w.Code != 200 {
		t.Errorf("healthz: %d", w.Code)
	}
}

func TestChatsUnreadAndPreview(t *testing.T) {
	st, _, h, _ := setup(t, false)
	seed(t, st)
	w := do(h, "GET", "/chats", tok, "")
	var out struct {
		Chats  []Chat
		Counts Counts
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Chats) != 2 || out.Chats[0].JID != grp {
		t.Fatalf("want group first (newest): %+v", out.Chats)
	}
	if out.Chats[0].Unread != 2 || out.Chats[1].Unread != 0 {
		t.Errorf("unread: live incoming counts, history does not: %d %d", out.Chats[0].Unread, out.Chats[1].Unread)
	}
	if out.Chats[0].Preview != "Banana bread recipe" || out.Chats[1].Preview != "a reply" || !out.Chats[1].PreviewFrom {
		t.Errorf("preview: %+v", out.Chats)
	}
	if out.Counts.Chats != 2 || out.Counts.Groups != 1 || out.Counts.Messages != 4 || out.Counts.Unread != 1 {
		t.Errorf("counts: %+v", out.Counts)
	}
	// A message he sends from his phone clears the count, as WhatsApp does.
	st.PutMessage(Message{ChatJID: grp, ID: "g3", FromMe: true, TS: 500, Kind: "text", Text: "ok"}, true)
	c, _ := st.Chat(grp)
	if c.Unread != 0 {
		t.Errorf("own message should clear unread, got %d", c.Unread)
	}
	// Duplicate delivery does not double count.
	if ok, _ := st.PutMessage(Message{ChatJID: grp, ID: "g3", FromMe: true, TS: 500, Kind: "text"}, true); ok {
		t.Error("duplicate stored twice")
	}
}

func TestMessagesPaging(t *testing.T) {
	st, _, h, _ := setup(t, false)
	for i := 0; i < 10; i++ {
		st.PutMessage(Message{ChatJID: alice, ID: string(rune('a' + i)), TS: int64(100 + i), Kind: "text", Text: "m"}, false)
	}
	w := do(h, "GET", "/chats/"+alice+"/messages?limit=4", tok, "")
	var out struct{ Messages []Message }
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Messages) != 4 || out.Messages[0].TS != 106 || out.Messages[3].TS != 109 {
		t.Fatalf("newest page oldest-first: %+v", out.Messages)
	}
	w = do(h, "GET", "/chats/"+alice+"/messages?limit=4&before=106", tok, "")
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Messages) != 4 || out.Messages[3].TS != 105 {
		t.Fatalf("older page: %+v", out.Messages)
	}
}

func TestSearchFindsTextAndNames(t *testing.T) {
	st, _, h, _ := setup(t, false)
	seed(t, st)
	w := do(h, "GET", "/search?q=banana", tok, "")
	var out struct {
		Chats    []Chat
		Messages []Message
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Messages) != 1 || out.Messages[0].ID != "g2" {
		t.Errorf("text search: %+v", out.Messages)
	}
	w = do(h, "GET", "/search?q=alice", tok, "")
	json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Chats) != 1 || out.Chats[0].JID != alice {
		t.Errorf("name search: %+v", out.Chats)
	}
}

func TestRolodexHasNoBodies(t *testing.T) {
	st, _, h, _ := setup(t, false)
	seed(t, st)
	w := do(h, "GET", "/rolodex", tok, "")
	body := w.Body.String()
	for _, s := range []string{"hello from the fixture", "a reply", "Banana", "caption"} {
		if strings.Contains(body, s) {
			t.Errorf("rolodex leaked message text %q", s)
		}
	}
	var out struct{ People []RolodexRow }
	json.Unmarshal(w.Body.Bytes(), &out)
	var a RolodexRow
	for _, p := range out.People {
		if p.JID == alice {
			a = p
		}
	}
	if a.Messages != 2 || a.Sent != 1 || a.LastIn != 100 || a.LastOut != 200 || a.Phone != "+100000000001" {
		t.Errorf("rolodex row: %+v", a)
	}
}

func TestBodiesSealedAtRest(t *testing.T) {
	st, _, _, dir := setup(t, false)
	seed(t, st)
	st.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	for _, f := range []string{"messages.db", "messages.db-wal"} {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		if bytes.Contains(b, []byte("hello from the fixture")) || bytes.Contains(b, []byte("Banana bread")) {
			t.Errorf("%s holds plaintext message text", f)
		}
	}
	// And a wrong key reads nothing back.
	st2, _ := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{9}, 32))
	ms, _ := st2.Messages(alice, 0, 10)
	if len(ms) != 2 || ms[0].Text != "" {
		t.Errorf("wrong key should open rows but not text: %+v", ms)
	}
	st2.Close()
}

func TestSendDisabledByDefault(t *testing.T) {
	st, fl, h, _ := setup(t, false)
	seed(t, st)
	w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"hi"}`)
	if w.Code != 403 || len(fl.sent) != 0 {
		t.Fatalf("send must be off by default: %d sent=%d", w.Code, len(fl.sent))
	}
}

func TestSendGuards(t *testing.T) {
	st, fl, h, _ := setup(t, true)
	seed(t, st)
	if w := do(h, "POST", "/chats/"+bob+"/send", tok, `{"text":"hi"}`); w.Code != 404 {
		t.Errorf("unknown chat: %d", w.Code)
	}
	if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"  "}`); w.Code != 400 {
		t.Errorf("empty text: %d", w.Code)
	}
	if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"hi"}`); w.Code != 200 {
		t.Fatalf("first send: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"again"}`); w.Code != 429 {
		t.Errorf("second send inside the gap: %d", w.Code)
	}
	if len(fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(fl.sent))
	}
	// Hourly ceiling.
	for i := 0; i < sendPerHour; i++ {
		st.db.Exec(`INSERT INTO sends (ts,chat,id,ok) VALUES (?,?,?,1)`, time.Now().Add(-10*time.Minute).Unix(), alice, "x")
	}
	st.db.Exec(`UPDATE sends SET ts=ts-60`)
	if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"hi"}`); w.Code != 429 {
		t.Errorf("hour ceiling: %d", w.Code)
	}
}

func TestReadClearsLocally(t *testing.T) {
	st, fl, h, _ := setup(t, false)
	seed(t, st)
	if w := do(h, "POST", "/chats/"+grp+"/read", tok, ""); w.Code != 200 {
		t.Fatalf("read: %d", w.Code)
	}
	if fl.reads != 1 {
		t.Errorf("link MarkRead not called")
	}
}

func TestLogShapeHidesIDs(t *testing.T) {
	if got := pathShape("/chats/" + alice + "/messages"); strings.Contains(got, "1000") {
		t.Errorf("log path leaks the number: %s", got)
	}
	if got := pathShape("/media/" + grp + "/ABCDEF/thumb"); strings.Contains(got, "ABCDEF") || strings.Contains(got, "1200") {
		t.Errorf("media path leaks ids: %s", got)
	}
}

// The agent token: /health, and read + send in WA_AGENT_CHATS only. Everything else is 403, sends carry the label,
// and it has its own 20-a-day ceiling. The API token keeps every route.

func setupAgent(t *testing.T, send bool, chats ...string) (*Store, *fakeLink, http.Handler) {
	t.Helper()
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: chats, SendEnabled: send, ProactiveUnanswered: 100})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "h1", Sender: bob, TS: 600, Kind: "text", Text: "a reply from the fixture"}, true)
	return st, fl, h
}

// asend posts as the agent token: a proactive message whose key is made from its words (0.6: an agent send names its kind).
func asend(h http.Handler, chat, text string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"text": text, "kind": "proactive", "key": "k-" + fingerprint("", text, nil)[:16]})
	return do(h, "POST", "/chats/"+chat+"/send", atok, string(b))
}

// areply posts as the agent token: a reply to the client's message id.
func areply(h http.Handler, chat, text, to string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]string{"text": text, "kind": "reply", "replyTo": to})
	return do(h, "POST", "/chats/"+chat+"/send", atok, string(b))
}

func TestAgentTokenRefusedOutsideItsChat(t *testing.T) {
	_, fl, h := setupAgent(t, true, grp2)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/chats", ""},
		{"GET", "/chats?archived=1", ""},
		{"GET", "/search?q=banana", ""},
		{"GET", "/search?q=x&chat=" + grp2, ""},
		{"GET", "/rolodex", ""},
		{"GET", "/media/" + grp + "/g1", ""},
		{"GET", "/media/" + grp2 + "/h1", ""},
		{"GET", "/media/" + grp2 + "/h1/thumb", ""},
		{"GET", "/events", ""},
		{"GET", "/soak", ""},
		{"GET", "/qr", ""},
		{"POST", "/pair", ""},
		{"GET", "/chats/" + alice + "/messages", ""},
		{"GET", "/chats/" + grp + "/messages", ""},
		{"POST", "/chats/" + alice + "/send", `{"text":"hi"}`},
		{"POST", "/chats/" + grp + "/send", `{"text":"hi"}`},
		{"POST", "/chats/0@s.whatsapp.net/send", `{"text":"x"}`},
		{"POST", "/chats/120000000000000002%2540g.us.x/send", `{"text":"x"}`},
		{"POST", "/chats/" + grp2 + "/read", ""},
		{"GET", "/chats/" + grp2 + "/send", ""}, // wrong method
		{"POST", "/chats/" + grp2 + "/messages", ""},
		{"GET", "/chats/" + grp2 + "/messages/", ""}, // would redirect
		{"GET", "/chats//" + grp2 + "/messages", ""},
		{"GET", "/health/", ""},
		{"GET", "/nope", ""},
	} {
		if w := do(h, c.method, c.path, atok, c.body); w.Code != 403 {
			t.Errorf("agent %s %s: %d, want 403", c.method, c.path, w.Code)
		} else if strings.Contains(w.Body.String(), "fixture") || strings.Contains(w.Body.String(), "Banana") {
			t.Errorf("agent %s %s: 403 body leaked data: %s", c.method, c.path, w.Body)
		}
	}
	if len(fl.sent) != 0 {
		t.Errorf("agent token sent %d messages outside its chat", len(fl.sent))
	}
}

func TestAgentTokenNoChatsBound(t *testing.T) {
	_, fl, h := setupAgent(t, true) // WA_AGENT_CHATS empty: no chat is the agent's
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"x"}`); w.Code != 403 {
		t.Errorf("send with no agent chat bound: %d", w.Code)
	}
	if w := do(h, "GET", "/chats/"+grp2+"/messages", atok, ""); w.Code != 403 {
		t.Errorf("read with no agent chat bound: %d", w.Code)
	}
	if len(fl.sent) != 0 {
		t.Error("sent with no agent chat bound")
	}
	w := do(h, "GET", "/health", atok, "")
	var out struct{ AgentChats []string }
	json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 200 || out.AgentChats == nil || len(out.AgentChats) != 0 {
		t.Errorf("health shows no agent chat as []: %d %s", w.Code, w.Body)
	}
}

func TestAgentTokenInItsChat(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	st.PutMessage(Message{ChatJID: grp2, ID: "c0", Sender: bob, TS: time.Now().Unix() - 5, Kind: "text", Text: "fixture ask"}, true)
	w := do(h, "GET", "/health", atok, "")
	var hl struct {
		AgentChats      []string
		AgentSendsDay   int
		AgentSendPerDay int
		AgentBreaker    struct{ Burst, Unanswered int }
	}
	json.Unmarshal(w.Body.Bytes(), &hl)
	if w.Code != 200 || len(hl.AgentChats) != 1 || hl.AgentChats[0] != grp2 || hl.AgentSendPerDay != 0 ||
		hl.AgentBreaker.Burst != agentBurstDefault || hl.AgentBreaker.Unanswered != agentUnansweredDefault {
		t.Fatalf("agent health: %d %s", w.Code, w.Body)
	}
	w = do(h, "GET", "/chats/"+grp2+"/messages?limit=10", atok, "")
	var ms struct{ Messages []Message }
	json.Unmarshal(w.Body.Bytes(), &ms)
	if w.Code != 200 || len(ms.Messages) != 2 || ms.Messages[0].Text != "a reply from the fixture" {
		t.Fatalf("agent reads its chat: %d %+v", w.Code, ms.Messages)
	}
	// An escaped @ is the same chat to the gate and to the handler.
	if w := do(h, "GET", "/chats/120000000000000002%40g.us/messages", atok, ""); w.Code != 200 {
		t.Errorf("escaped jid of the agent chat: %d", w.Code)
	}
	w = asend(h, grp2, "build is green")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "SENT1") {
		t.Fatalf("agent send: %d %s", w.Code, w.Body)
	}
	// The first agent post in a chat introduces the assistant; the gateway, not the caller, puts the label on.
	if len(fl.texts) != 1 || fl.texts[0] != "✦ SISO assistant · build is green" || fl.sent[0] != grp2 {
		t.Fatalf("agent send must carry the label: %q to %v", fl.texts, fl.sent)
	}
	// Already labelled (the 0.5 label, the new one, or the intro): never labelled twice, whatever the caller typed.
	for i, in := range []string{"  SISO agent: done", "✦ all done", "✦ SISO assistant · again done"} {
		st.db.Exec(`UPDATE sends SET ts=ts-10`)
		if w := asend(h, grp2, in); w.Code != 200 {
			t.Fatalf("agent send %d: %d %s", i+2, w.Code, w.Body)
		}
	}
	for i, want := range []string{"✦ done", "✦ all done", "✦ again done"} {
		if fl.texts[i+1] != want {
			t.Errorf("label %d: %q, want %q", i+1, fl.texts[i+1], want)
		}
	}
	// The label alone is not a message.
	st.db.Exec(`UPDATE sends SET ts=ts-10`)
	if w := asend(h, grp2, "SISO agent:  "); w.Code != 400 {
		t.Errorf("label-only text: %d", w.Code)
	}
	// The ledger marks agent sends; the API token's do not count against the agent ceiling.
	if n := st.AgentSendsSince(time.Now().Add(-time.Hour)); n != 4 {
		t.Errorf("agent sends in ledger: %d, want 4", n)
	}
	st.db.Exec(`UPDATE sends SET ts=ts-10`)
	if w := do(h, "POST", "/chats/"+grp2+"/send", tok, `{"text":"from Owen"}`); w.Code != 200 {
		t.Fatalf("main send to the agent chat: %d", w.Code)
	}
	if fl.texts[4] != "from Owen" {
		t.Errorf("main token text must stay as written: %q", fl.texts[4])
	}
	if n := st.AgentSendsSince(time.Now().Add(-time.Hour)); n != 4 {
		t.Errorf("main send counted as agent: %d", n)
	}
}

func TestAgentSendNeedsSendOn(t *testing.T) {
	_, fl, h := setupAgent(t, false, grp2)
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"x"}`); w.Code != 403 || len(fl.sent) != 0 {
		t.Errorf("agent send with WA_SEND=0: %d sent=%d", w.Code, len(fl.sent))
	}
}

// agentSent puts n agent sends to chat in the ledger at ago before now (outside the 4 s gap).
func agentSent(st *Store, chat string, n int, ago time.Duration) {
	for i := 0; i < n; i++ {
		st.db.Exec(`INSERT INTO sends (ts,chat,id,ok,agent) VALUES (?,?,?,1,1)`, time.Now().Add(-ago).Unix(), chat, "x")
	}
}

func TestAgentNoDailyCapWhileTheChatTalks(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	// 40 agent answers earlier today, each after the client wrote: the old 20 a day would have silenced this chat.
	for i := 0; i < 40; i++ {
		at := time.Now().Add(-time.Duration(20-i/4) * time.Hour)
		st.db.Exec(`INSERT INTO sends (ts,chat,id,ok,agent) VALUES (?,?,?,1,1)`, at.Unix(), grp2, "x")
	}
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Add(-time.Minute).Unix(), Kind: "text", Text: "fixture ask"}, true)
	if w := asend(h, grp2, "forty-first"); w.Code != 200 {
		t.Fatalf("an answer to a talking client after 40 today: %d %s", w.Code, w.Body)
	}
	if len(fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(fl.sent))
	}
}

func TestAgentBurstBreaker(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	agentSent(st, grp2, agentBurstDefault, 5*time.Minute) // 8 in the last 10 minutes
	w := asend(h, grp2, "ninth")
	if w.Code != 429 || !strings.Contains(w.Body.String(), "burst breaker") || !strings.Contains(w.Body.String(), "retryAfterMs") {
		t.Fatalf("9th in 10 min: %d %s, want 429 burst with retryAfterMs", w.Code, w.Body)
	}
	if len(fl.sent) != 0 {
		t.Errorf("sent %d, want 0", len(fl.sent))
	}
	// Another chat is not held by this chat's burst.
	st.UpsertChat(Chat{JID: grp, Name: "Fixture Group", IsGroup: true})
	// Failed tries do not count: the burst is of sends that reached WhatsApp.
	st.db.Exec(`UPDATE sends SET ok=0`)
	if w := asend(h, grp2, "after failures"); w.Code != 200 {
		t.Errorf("failed tries held back a send: %d %s", w.Code, w.Body)
	}
	// The API token is never held by the agent breaker.
	st.db.Exec(`UPDATE sends SET ok=1, ts=ts-10`)
	agentSent(st, grp2, agentBurstDefault, time.Minute)
	if w := do(h, "POST", "/chats/"+grp2+"/send", tok, `{"text":"main"}`); w.Code != 200 {
		t.Errorf("main token held by the agent breaker: %d %s", w.Code, w.Body)
	}
}

func TestAgentRunawayBreaker(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Add(-5 * time.Hour).Unix(), Kind: "text", Text: "fixture ask"}, true)
	agentSent(st, grp2, agentUnansweredDefault, 2*time.Hour) // 15 posts since the client last wrote, none answered
	w := asend(h, grp2, "sixteenth")
	if w.Code != 429 || !strings.Contains(w.Body.String(), "runaway breaker") {
		t.Fatalf("16th unanswered: %d %s, want 429 runaway", w.Code, w.Body)
	}
	// The client writes: the breaker opens at once.
	st.PutMessage(Message{ChatJID: grp2, ID: "c2", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture reply"}, true)
	if w := asend(h, grp2, "answer"); w.Code != 200 {
		t.Errorf("after the client wrote: %d %s", w.Code, w.Body)
	}
	if len(fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(fl.sent))
	}
}

func TestAgentDuplicateAndIdempotencyKey(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	send := func(text, key string) *httptest.ResponseRecorder {
		return do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"`+text+`","kind":"proactive","key":"`+key+`"}`)
	}
	if w := send("same words", "draft-1"); w.Code != 200 {
		t.Fatalf("first: %d %s", w.Code, w.Body)
	}
	st.db.Exec(`UPDATE sends SET ts=ts-10`)
	// The same key again (a retry after a lost answer): the first id, nothing sent.
	w := send("same words", "draft-1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"deduped":true`) || !strings.Contains(w.Body.String(), "SENT1") {
		t.Errorf("same key: %d %s, want 200 deduped SENT1", w.Code, w.Body)
	}
	// The same key with other words (a draft edited and re-run): still the first send, nothing sent.
	if w := send("other words", "draft-1"); w.Code != 200 || !strings.Contains(w.Body.String(), `"deduped":true`) {
		t.Errorf("same key, other words: %d %s", w.Code, w.Body)
	}
	// The same words under a new key within 24 h: a repeat, 409 naming the first id.
	w = send("same words", "draft-2")
	if w.Code != 409 || !strings.Contains(w.Body.String(), "SENT1") {
		t.Errorf("duplicate words: %d %s, want 409 duplicateOf SENT1", w.Code, w.Body)
	}
	// ...and a label change never defeats it: the words are compared bare.
	w = send("SISO agent: same words", "draft-3")
	if w.Code != 409 {
		t.Errorf("duplicate with the old label: %d %s, want 409", w.Code, w.Body)
	}
	if len(fl.sent) != 1 {
		t.Errorf("sent %d, want 1", len(fl.sent))
	}
	if w := send("x", "has spaces"); w.Code != 400 {
		t.Errorf("a key with spaces: %d, want 400", w.Code)
	}
	// A proactive send with no key is refused: a random key per run is how a timer re-posts the same draft.
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"no key","kind":"proactive"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "key_required") {
		t.Errorf("proactive with no key: %d %s, want 400 key_required", w.Code, w.Body)
	}
	// ...and so is an agent send that names no kind (the strictest reading is proactive).
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"no kind"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "key_required") {
		t.Errorf("no kind, no key: %d %s", w.Code, w.Body)
	}
	// The ledger holds the key, never the words.
	var n int
	st.db.QueryRow(`SELECT COUNT(*) FROM sends WHERE key='draft-1'`).Scan(&n)
	if n != 1 {
		t.Errorf("key rows %d, want 1", n)
	}
}

func TestSendWaitsForTheLinkThen503(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true,
		ConnectWait: 300 * time.Millisecond})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	fl.setStatus(LinkStatus{State: "disconnected", LoggedIn: true})
	w := asend(h, grp2, "while down")
	if w.Code != 503 || !strings.Contains(w.Body.String(), "retryAfterMs") {
		t.Fatalf("link down: %d %s, want 503 with retryAfterMs", w.Code, w.Body)
	}
	if n, _ := st.SendsSince(time.Now().Add(-time.Hour)); n != 0 || len(fl.sent) != 0 {
		t.Errorf("a send while down left %d ledger rows and %d sends, want 0", n, len(fl.sent))
	}
	// The link comes back within the wait: the send goes.
	go func() {
		time.Sleep(100 * time.Millisecond)
		fl.setStatus(LinkStatus{State: "connected", LoggedIn: true, Connected: true})
	}()
	if w := asend(h, grp2, "after reconnect"); w.Code != 200 {
		t.Errorf("reconnect within the wait: %d %s", w.Code, w.Body)
	}
	// whatsmeow's "websocket not connected" mid-send is 503 too, and leaves no ledger row.
	st.db.Exec(`UPDATE sends SET ts=ts-10`)
	fl.sendErr = ErrLinkDown
	if w := asend(h, grp2, "dropped mid-send"); w.Code != 503 {
		t.Errorf("link dropped mid-send: %d %s, want 503", w.Code, w.Body)
	}
	if n, _ := st.SendsSince(time.Now().Add(-time.Hour)); n != 1 {
		t.Errorf("ledger rows %d, want 1 (only the send that went)", n)
	}
}

func TestReplyToQuotesAMessageInTheChat(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	if w := areply(h, grp2, "answer", "c1"); w.Code != 200 {
		t.Fatalf("reply: %d %s", w.Code, w.Body)
	}
	if len(fl.replies) != 1 || fl.replies[0] != "c1" {
		t.Errorf("quoted %q, want c1", fl.replies)
	}
	// A message in another chat (or none) cannot be quoted.
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"answer","replyTo":"a1","kind":"proactive","key":"q1"}`); w.Code != 404 {
		t.Errorf("quote from another chat: %d, want 404", w.Code)
	}
	// A reply to a message that is not there is a refusal of the gate, never a send.
	if w := areply(h, grp2, "answer", "a1"); w.Code != 403 {
		t.Errorf("reply to a message not in the chat: %d, want 403", w.Code)
	}
}

func TestReactIsOffForTheAgentUntilTurnedOn(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	if w := do(h, "POST", "/chats/"+grp2+"/react", atok, `{"id":"c1","emoji":"👀"}`); w.Code != 403 {
		t.Errorf("agent react with WA_AGENT_REACT unset: %d, want 403", w.Code)
	}
	st2, fl2, h2, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true, AgentReact: true})
	seed(t, st2)
	st2.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st2.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	if w := do(h2, "POST", "/chats/"+grp2+"/react", atok, `{"id":"c1","emoji":"😡"}`); w.Code != 400 {
		t.Errorf("agent react off the list: %d, want 400", w.Code)
	}
	if w := do(h2, "POST", "/chats/"+grp2+"/react", atok, `{"id":"c1","emoji":"👀"}`); w.Code != 200 {
		t.Fatalf("agent react 👀: %d %s", w.Code, w.Body)
	}
	if len(fl2.reacts) != 1 || fl2.reacts[0] != "c1 👀" {
		t.Errorf("reacts %q", fl2.reacts)
	}
	if w := do(h2, "POST", "/chats/"+alice+"/react", atok, `{"id":"a1","emoji":"👀"}`); w.Code != 403 {
		t.Errorf("agent react outside its chat: %d, want 403", w.Code)
	}
	if w := do(h2, "POST", "/chats/"+grp2+"/react", atok, `{"id":"nope","emoji":"👀"}`); w.Code != 404 {
		t.Errorf("react to an unknown message: %d, want 404", w.Code)
	}
	if len(fl.reacts) != 0 {
		t.Error("the first gateway reacted")
	}
}

func TestMainTokenUnchangedWithAgentToken(t *testing.T) {
	_, fl, h := setupAgent(t, true, grp2)
	for _, p := range []string{"/health", "/chats", "/rolodex", "/search?q=x", "/soak", "/qr", "/chats/" + alice + "/messages", "/chats/" + grp2 + "/messages"} {
		if w := do(h, "GET", p, tok, ""); w.Code != 200 {
			t.Errorf("main %s: %d", p, w.Code)
		}
	}
	if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"hi"}`); w.Code != 200 || fl.texts[0] != "hi" {
		t.Errorf("main send to any chat he has, unlabelled: %d %q", w.Code, fl.texts)
	}
	if w := do(h, "GET", "/nope", tok, ""); w.Code != 404 {
		t.Errorf("main unknown route stays 404: %d", w.Code)
	}
	// An empty agent token never matches an empty bearer.
	_, _, h2, _ := setupCfg(t, Config{Token: tok})
	r := httptest.NewRequest("GET", "/health", nil)
	r.Header.Set("Authorization", "Bearer ")
	w := httptest.NewRecorder()
	h2.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Errorf("empty bearer with no agent token: %d", w.Code)
	}
}

func TestAgentLedgerColumnMigrates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "messages.db")
	// A 0.2 store: the sends table without the agent column, holding one send.
	st, err := OpenStore(p, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st.db.Exec(`DROP TABLE sends`)
	st.db.Exec(`CREATE TABLE sends (ts INTEGER NOT NULL, chat TEXT NOT NULL, id TEXT NOT NULL, ok INTEGER NOT NULL)`)
	st.db.Exec(`INSERT INTO sends VALUES (?,?,?,1)`, time.Now().Unix(), alice, "old")
	st.Close()
	st, err = OpenStore(p, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("reopen migrates: %v", err)
	}
	defer st.Close()
	if n, _ := st.SendsSince(time.Now().Add(-time.Hour)); n != 1 {
		t.Errorf("old send kept: %d", n)
	}
	if st.AgentSendsSince(time.Now().Add(-time.Hour)) != 0 {
		t.Error("old send counted as agent")
	}
	st.LogSend(grp2, "new", true, true, "")
	if st.AgentSendsSince(time.Now().Add(-time.Hour)) != 1 {
		t.Error("agent send not marked")
	}
}

func TestAgentPerDaySetting(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
	}{{"", 0}, {"x", 0}, {"0", 0}, {"off", 0}, {"60", 60}, {"999", sendPerDay}} {
		if got := agentPerDay(c.in); got != c.want {
			t.Errorf("agentPerDay(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	// Set, it is a backstop on top of the breaker.
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, AgentChats: []string{grp2}, SendEnabled: true, AgentPerDay: 3})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	agentSent(st, grp, 3, 3*time.Hour)
	if w := asend(h, grp2, "fourth"); w.Code != 429 || !strings.Contains(w.Body.String(), "3 a day") {
		t.Errorf("4th agent send with a backstop of 3: %d %s, want 429 (3 a day)", w.Code, w.Body)
	}
	if len(fl.sent) != 0 {
		t.Errorf("sent %d, want 0", len(fl.sent))
	}
}

// ---- group admin (0.6): main token, @g.us only -----------------------------------------------------------------------

func TestGroupAdminNeedsTheMainTokenAndAGroup(t *testing.T) {
	bodies := map[string]string{
		"/group/name":   `{"chat":"` + grp + `","name":"ZEST x SISO"}`,
		"/group/topic":  `{"chat":"` + grp + `","topic":"Daily updates and questions"}`,
		"/group/revoke": `{"chat":"` + grp + `","message_id":"g2"}`,
	}
	for path, body := range bodies {
		// Valid main token and an @g.us chat: it goes through, once.
		_, fl, h := setupAgent(t, true, grp2)
		if w := do(h, "POST", path, tok, body); w.Code != 200 {
			t.Fatalf("%s main token + group: %d %s", path, w.Code, w.Body.String())
		}
		if len(fl.admin) != 1 || !strings.Contains(fl.admin[0], grp) {
			t.Fatalf("%s: link calls %q", path, fl.admin)
		}
		// The agent token never reaches it, not even in its own chat.
		agentBody := strings.ReplaceAll(body, grp, grp2)
		for _, b := range []string{body, agentBody} {
			_, fl2, h2 := setupAgent(t, true, grp2)
			if w := do(h2, "POST", path, atok, b); w.Code != 403 {
				t.Errorf("%s with the agent token: %d, want 403", path, w.Code)
			}
			if len(fl2.admin) != 0 {
				t.Errorf("%s: the agent token reached WhatsApp: %q", path, fl2.admin)
			}
		}
		// No token at all.
		if w := do(h, "POST", path, "", body); w.Code != 401 {
			t.Errorf("%s with no token: %d, want 401", path, w.Code)
		}
		// A 1:1 chat is never touched, whatever else the body says.
		_, fl3, h3 := setupAgent(t, true, grp2)
		for _, dm := range []string{alice, bob, "999@lid", "not-a-jid"} {
			b := strings.ReplaceAll(body, grp, dm)
			w := do(h3, "POST", path, tok, b)
			if w.Code != 403 {
				t.Errorf("%s on %q: %d, want 403", path, dm, w.Code)
			}
			if strings.Contains(w.Body.String(), dm) {
				t.Errorf("%s: the refusal names the chat: %s", path, w.Body.String())
			}
		}
		if len(fl3.admin) != 0 {
			t.Errorf("%s: a 1:1 chat reached WhatsApp: %q", path, fl3.admin)
		}
	}
}

func TestGroupAdminRefusesMissingOrEmptyFields(t *testing.T) {
	cases := []struct{ path, body string }{
		{"/group/name", `{"chat":"` + grp + `"}`},
		{"/group/name", `{"chat":"` + grp + `","name":"   "}`},
		{"/group/name", `{"chat":"` + grp + `","name":"` + strings.Repeat("x", 101) + `"}`},
		{"/group/name", `{"name":"ZEST"}`},
		{"/group/name", `{"chat":"","name":"ZEST"}`},
		{"/group/topic", `{"chat":"` + grp + `"}`},
		{"/group/topic", `{"chat":"` + grp + `","topic":""}`},
		{"/group/topic", `{"topic":"x"}`},
		{"/group/revoke", `{"chat":"` + grp + `"}`},
		{"/group/revoke", `{"chat":"` + grp + `","message_id":""}`},
		{"/group/revoke", `{"message_id":"g2"}`},
		{"/group/revoke", `{"chat":"` + grp + `","message_id":"g2","sender":"not a jid"}`},
		{"/group/name", `not json`},
		{"/group/name", ``},
	}
	for _, c := range cases {
		_, fl, h := setupAgent(t, true, grp2)
		if w := do(h, "POST", c.path, tok, c.body); w.Code != 400 {
			t.Errorf("%s %q: %d, want 400", c.path, c.body, w.Code)
		}
		if len(fl.admin) != 0 {
			t.Errorf("%s %q reached WhatsApp: %q", c.path, c.body, fl.admin)
		}
	}
}

func TestGroupAdminCallsTheLinkWithTheRightWords(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	do(h, "POST", "/group/name", tok, `{"chat":"`+grp+`","name":"  ZEST x SISO  "}`)
	do(h, "POST", "/group/topic", tok, `{"chat":"`+grp+`","topic":"Updates here"}`)
	// An admin deleting a member's message names its author; the gateway finds it from the ledger when none is given.
	do(h, "POST", "/group/revoke", tok, `{"chat":"`+grp+`","message_id":"g2"}`)
	do(h, "POST", "/group/revoke", tok, `{"chat":"`+grp+`","message_id":"g2","sender":"`+alice+`"}`)
	// Our own message: no sender.
	st.PutMessage(Message{ChatJID: grp, ID: "mine1", FromMe: true, TS: 500, Kind: "text", Text: "an old line"}, true)
	do(h, "POST", "/group/revoke", tok, `{"chat":"`+grp+`","message_id":"mine1"}`)
	want := []string{
		"name " + grp + " ZEST x SISO",
		"topic " + grp + " Updates here",
		"revoke " + grp + " g2 " + bob,
		"revoke " + grp + " g2 " + alice,
		"revoke " + grp + " mine1 ",
	}
	if strings.Join(fl.admin, "|") != strings.Join(want, "|") {
		t.Errorf("link calls\n got %q\nwant %q", fl.admin, want)
	}
}

func TestGroupAdminFailuresAreHonest(t *testing.T) {
	// A link that is down, sending off, or WhatsApp refusing: each says so; the chat id is never in the answer.
	_, fl, h := setupAgent(t, true, grp2)
	fl.adminErr = errors.New("not an admin " + grp)
	w := do(h, "POST", "/group/name", tok, `{"chat":"`+grp+`","name":"X"}`)
	if w.Code != 502 || strings.Contains(w.Body.String(), grp) {
		t.Errorf("WhatsApp refused: %d %s", w.Code, w.Body.String())
	}
	_, _, h2 := setupAgent(t, false, grp2)
	if w := do(h2, "POST", "/group/name", tok, `{"chat":"`+grp+`","name":"X"}`); w.Code != 403 {
		t.Errorf("sending off: %d, want 403", w.Code)
	}
}

// ---- group polls: main or agent token, groups only -------------------------------------------------------------------

func pollBody(chat string, extra string) string {
	return `{"chat":"` + chat + `","question":"Is Friday good for the demo?","options":["Yes","No"]` + extra + `}`
}

func TestGroupPollMainAndAgentTokenSendAValidPoll(t *testing.T) {
	st, fl, h := setupAgent(t, true, grp2)
	if w := do(h, "POST", "/group/poll", tok, pollBody(grp, "")); w.Code != 200 {
		t.Fatalf("main token poll: %d %s", w.Code, w.Body)
	}
	st.db.Exec(`UPDATE sends SET ts=ts-10`) // past the 4 s human gap
	if w := do(h, "POST", "/group/poll", atok, pollBody(grp2, "")); w.Code != 200 {
		t.Fatalf("agent token poll in its own group: %d %s", w.Code, w.Body)
	}
	if len(fl.polls) != 2 {
		t.Fatalf("polls sent: %q", fl.polls)
	}
	if want := grp + " Is Friday good for the demo? | Yes,No | 1"; fl.polls[0] != want {
		t.Errorf("the main token's poll is as the owner wrote it: %q, want %q", fl.polls[0], want)
	}
	if !strings.HasPrefix(fl.polls[1], grp2+" ✦ ") || !strings.Contains(fl.polls[1], "Is Friday good for the demo?") {
		t.Errorf("the agent's poll carries the gateway's label: %q", fl.polls[1])
	}
	st.db.Exec(`UPDATE sends SET ts=ts-10`)
	// multi-choice
	if w := do(h, "POST", "/group/poll", tok, `{"chat":"`+grp+`","question":"Which days?","options":["Mon","Tue","Wed"],"selectable_count":3}`); w.Code != 200 {
		t.Errorf("multi-select poll: %d %s", w.Code, w.Body)
	}
}

func TestGroupPollNeverGoesToAOneToOneChat(t *testing.T) {
	_, fl, h := setupAgent(t, true, grp2)
	for _, who := range []string{tok, atok} {
		for _, dm := range []string{alice, bob, "999@lid", "not-a-jid"} {
			w := do(h, "POST", "/group/poll", who, pollBody(dm, ""))
			if w.Code != 403 {
				t.Errorf("poll to %q: %d, want 403", dm, w.Code)
			}
			if strings.Contains(w.Body.String(), dm) {
				t.Errorf("the refusal names the chat: %s", w.Body)
			}
		}
	}
	if len(fl.polls) != 0 {
		t.Errorf("a poll reached WhatsApp: %q", fl.polls)
	}
}

func TestGroupPollAgentTokenStaysInItsOwnGroups(t *testing.T) {
	_, fl, h := setupAgent(t, true, grp2)
	if w := do(h, "POST", "/group/poll", atok, pollBody(grp, "")); w.Code != 403 { // a group the agent is not bound to
		t.Errorf("agent poll in an unbound group: %d, want 403", w.Code)
	}
	if w := do(h, "POST", "/group/poll", "", pollBody(grp2, "")); w.Code != 401 {
		t.Errorf("no token: %d, want 401", w.Code)
	}
	if len(fl.polls) != 0 {
		t.Errorf("polls: %q", fl.polls)
	}
}

func TestGroupPollRefusesBadFields(t *testing.T) {
	long := strings.Repeat("q", 256)
	many := `["a","b","c","d","e","f","g","h","i","j","k","l","m"]`
	cases := map[string]string{
		"empty question":        `{"chat":"` + grp + `","question":"  ","options":["Yes","No"]}`,
		"missing question":      `{"chat":"` + grp + `","options":["Yes","No"]}`,
		"question over 255":     `{"chat":"` + grp + `","question":"` + long + `","options":["Yes","No"]}`,
		"no options":            `{"chat":"` + grp + `","question":"Ok?"}`,
		"one option":            `{"chat":"` + grp + `","question":"Ok?","options":["Yes"]}`,
		"thirteen options":      `{"chat":"` + grp + `","question":"Ok?","options":` + many + `}`,
		"an empty option":       `{"chat":"` + grp + `","question":"Ok?","options":["Yes",""]}`,
		"a blank option":        `{"chat":"` + grp + `","question":"Ok?","options":["Yes","  "]}`,
		"a duplicate option":    `{"chat":"` + grp + `","question":"Ok?","options":["Yes","yes"]}`,
		"selectable zero":       `{"chat":"` + grp + `","question":"Ok?","options":["Yes","No"],"selectable_count":0}`,
		"selectable over count": `{"chat":"` + grp + `","question":"Ok?","options":["Yes","No"],"selectable_count":3}`,
		"selectable negative":   `{"chat":"` + grp + `","question":"Ok?","options":["Yes","No"],"selectable_count":-1}`,
		"no chat":               `{"question":"Ok?","options":["Yes","No"]}`,
		"not json":              `nope`,
	}
	for name, body := range cases {
		_, fl, h := setupAgent(t, true, grp2)
		if w := do(h, "POST", "/group/poll", tok, body); w.Code != 400 {
			t.Errorf("%s: %d %s, want 400", name, w.Code, w.Body)
		}
		if len(fl.polls) != 0 {
			t.Errorf("%s reached WhatsApp", name)
		}
	}
}

func TestGroupPollAgentTokenPassesTheOutboundWall(t *testing.T) {
	// A poll is words: the same scan, pause, quiet hours and breaker as an agent's text.
	e := newGateEnv(t, func(c *Config) {
		c.Quiet = "22:00-07:30"
		c.PartnerOwnedChats = []string{grp2}
		c.ClientChats = []string{grp2}
	})
	poll := func(q string, opts ...string) (int, map[string]any) {
		b, _ := json.Marshal(map[string]any{"chat": grp2, "question": q, "options": opts})
		w := do(e.h, "POST", "/group/poll", atok, string(b))
		out := map[string]any{}
		json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	// PII and a secret, in the question or in an option; the partner's own clients never see the agency brand.
	for name, c := range map[string][]string{
		"an email address":     {"Mail me at fixture.person@example.test?", "Yes", "No"},
		"a password":           {"Ok?", "password: hunter2hunter2", "No"},
		"a ZEST leak":          {"Should ZEST build it?", "Yes", "No"},
		"a brand in an option": {"Who builds it?", "acme-kit", "Us"},
		"speaking as Owen":     {"Owen here: is Friday ok?", "Yes", "No"},
	} {
		code, out := poll(c[0], c[1:]...)
		if code != 422 || out["code"] != "unclean" {
			t.Errorf("%s: %d %v, want 422 unclean", name, code, out)
		}
	}
	e.at(12, 0, 0)
	if code, out := poll("Is Friday ok for the demo?", "Yes", "No"); code != 200 {
		t.Fatalf("a clean poll at noon: %d %v", code, out)
	}
	e.pace()
	// Quiet hours: not queued, not sent, told when to come back.
	e.at(23, 30, 0)
	if code, out := poll("Is Saturday ok for the demo?", "Yes", "No"); code != 425 || out["code"] != "quiet_hours" || out["notBefore"] == nil {
		t.Errorf("a poll in quiet hours: %d %v, want 425 quiet_hours with notBefore", code, out)
	}
	// A client who said STOP pauses polls too.
	e.at(12, 5, 0)
	e.st.Pause(grp2, "test")
	if code, out := poll("Is Sunday ok for the demo?", "Yes", "No"); code != 423 {
		t.Errorf("a poll to a paused chat: %d %v, want 423", code, out)
	}
	if len(e.fl.polls) != 1 {
		t.Errorf("polls that reached WhatsApp: %q, want only the clean one", e.fl.polls)
	}
}
