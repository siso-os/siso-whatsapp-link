package main

// 0.8, WA_AGENT_READ_ALL: agents may read every chat on the link, personal 1:1 chats included,
// and must never post, reply, react, edit or mark-as-read in a personal chat. Fixtures only: no real chat, no real words.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const lidChat = "100000000003@lid" // a personal chat under its LID id

func setupReadAll(t *testing.T, readAll bool, agentChats ...string) (*Store, *fakeLink, *API, http.Handler) {
	t.Helper()
	st, _, _, _ := setupCfg(t, Config{Token: tok})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.UpsertChat(Chat{JID: lidChat, Name: "Fixture Lid"})
	now := time.Now().Unix()
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: now, Kind: "text", Text: "fixture ask"}, true)
	st.PutMessage(Message{ChatJID: alice, ID: "va", Sender: alice, TS: 300, Kind: "audio", HasMedia: true, Raw: voiceRaw(t, 5)}, true)
	st.PutMessage(Message{ChatJID: lidChat, ID: "l1", Sender: lidChat, TS: now, Kind: "text", Text: "fixture lid words"}, true)
	fl := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true}, media: []byte("OggS fixture audio")}
	api := NewAPI(Config{Token: tok, AgentToken: atok, SendEnabled: true, AgentReact: true, AgentReadAll: readAll,
		AgentChats: agentChats, ProactiveUnanswered: 100}, st, fl, NewHub())
	api.tr = &fakeTranscriber{text: "fixture words from a voice note"}
	return st, fl, api, api.Handler()
}

// readRoutes is every read route a personal chat has, with the answer each gives on the fixtures when it is open.
var readRoutes = []struct {
	path string
	want int
}{
	{"/chats", 200},
	{"/chats?archived=1", 200},
	{"/search?q=fixture", 200},
	{"/search?q=x&chat=" + alice, 200},
	{"/chats/" + alice + "/messages", 200},
	{"/chats/" + alice + "/messages?before=300&limit=1", 200},
	{"/chats/" + lidChat + "/messages", 200},
	{"/chats/" + alice + "/messages/va/transcript", 200},
	{"/media/" + alice + "/va", 200},
	{"/media/" + alice + "/va/thumb", 404}, // reached the handler: the fixture voice note has no thumbnail
	{"/chats/" + alice + "/polls", 200},
}

func TestReadAllOpensEveryReadRouteOnAPersonalChat(t *testing.T) {
	_, fl, _, h := setupReadAll(t, true, grp2)
	for _, r := range readRoutes {
		if w := do(h, "GET", r.path, atok, ""); w.Code != r.want {
			t.Errorf("agent GET %s with READ_ALL on: %d %s, want %d", pathShape(r.path), w.Code, w.Body, r.want)
		}
	}
	// The chat list holds the personal chats, and paging with before= walks back through one.
	var list struct{ Chats []Chat }
	json.Unmarshal(do(h, "GET", "/chats", atok, "").Body.Bytes(), &list)
	seen := map[string]bool{}
	for _, c := range list.Chats {
		seen[c.JID] = true
	}
	if !seen[alice] || !seen[lidChat] || !seen[grp] {
		t.Errorf("chat list with READ_ALL on is missing a chat: %v", seen)
	}
	var page struct{ Messages []Message }
	json.Unmarshal(do(h, "GET", "/chats/"+alice+"/messages?before=300&limit=1", atok, "").Body.Bytes(), &page)
	if len(page.Messages) != 1 || page.Messages[0].ID != "a2" {
		t.Errorf("before=300&limit=1: got %d messages, want a2", len(page.Messages))
	}
	// Reading never reaches the contact: no read receipt, no send, no reaction.
	if fl.reads != 0 || len(fl.sent) != 0 || len(fl.reacts) != 0 || len(fl.edits) != 0 {
		t.Errorf("a read reached WhatsApp: reads %d sent %d reacts %d edits %d", fl.reads, len(fl.sent), len(fl.reacts), len(fl.edits))
	}
}

func TestReadAllOffKeepsEveryReadRouteShut(t *testing.T) {
	_, fl, _, h := setupReadAll(t, false, grp2)
	for _, r := range readRoutes {
		w := do(h, "GET", r.path, atok, "")
		if w.Code != 403 {
			t.Errorf("agent GET %s with READ_ALL off: %d, want 403", pathShape(r.path), w.Code)
		} else if strings.Contains(w.Body.String(), "fixture") {
			t.Errorf("agent GET %s: 403 body leaked data", pathShape(r.path))
		}
	}
	if fl.downloads != 0 {
		t.Errorf("a refused read downloaded media: %d", fl.downloads)
	}
	// Its own group still reads as before.
	if w := do(h, "GET", "/chats/"+grp2+"/messages", atok, ""); w.Code != 200 {
		t.Errorf("agent read of its own group: %d", w.Code)
	}
}

// Every write the agent token has, aimed at a personal chat that is (wrongly) listed in WA_AGENT_CHATS: all 403, with
// READ_ALL on and off, and nothing leaves the gateway. The owner's API token is unchanged.
func TestAgentNeverWritesInAPersonalChat(t *testing.T) {
	for _, readAll := range []bool{false, true} {
		st, fl, _, h := setupReadAll(t, readAll, alice, lidChat, grp2)
		for _, chat := range []string{alice, lidChat} {
			for _, c := range []struct{ method, path, body string }{
				{"POST", "/chats/" + chat + "/send", `{"text":"hello","kind":"proactive","key":"k1"}`},
				{"POST", "/chats/" + chat + "/send", `{"text":"hello","kind":"reply","replyTo":"a1"}`},
				{"POST", "/chats/" + chat + "/send", aimg(fixturePNG(t, 8, 8), "caption")},
				{"POST", "/chats/" + chat + "/edit", `{"id":"a2","text":"changed"}`},
				{"POST", "/chats/" + chat + "/react", `{"id":"a1","emoji":"👍"}`},
				{"POST", "/chats/" + chat + "/read", ""},
				{"POST", "/group/poll", `{"chat":"` + chat + `","question":"q?","options":["a","b"]}`},
			} {
				if w := do(h, c.method, c.path, atok, c.body); w.Code != 403 {
					t.Errorf("readAll=%v agent %s %s: %d %s, want 403", readAll, c.method, pathShape(c.path), w.Code, w.Body)
				}
			}
		}
		if len(fl.sent) != 0 || len(fl.images) != 0 || len(fl.reacts) != 0 || len(fl.edits) != 0 || len(fl.polls) != 0 || fl.reads != 0 {
			t.Errorf("readAll=%v: a write reached WhatsApp: sent %d reacts %d edits %d polls %d reads %d",
				readAll, len(fl.sent), len(fl.reacts), len(fl.edits), len(fl.polls), fl.reads)
		}
		if n, _ := st.SendsSince(time.Now().Add(-time.Hour)); n != 0 {
			t.Errorf("readAll=%v: ledger rows %d, want 0", readAll, n)
		}
		// The bound group still takes an agent post, and the owner's token still writes in the personal chat.
		if w := asend(h, grp2, "The fixture page is ready."); w.Code != 200 {
			t.Errorf("readAll=%v agent post in its group: %d %s", readAll, w.Code, w.Body)
		}
		st.db.Exec(`UPDATE sends SET ts=ts-10`)
		if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"hi"}`); w.Code != 200 {
			t.Errorf("readAll=%v API token send in a personal chat: %d %s", readAll, w.Code, w.Body)
		}
	}
}

// The outbox drains through dispatch, past the route gate: the wall is there too.
func TestOutboxDispatchRefusesAPersonalChat(t *testing.T) {
	_, fl, api, _ := setupReadAll(t, true, alice, grp2)
	for _, chat := range []string{alice, lidChat} {
		res := api.dispatch(context.Background(), dispatchIn{Chat: chat, Bare: "queued words", Key: "q1", Kind: KindProactive, Agent: true, Now: time.Now()})
		if res.Code != 403 {
			t.Errorf("agent dispatch to a personal chat: %d %v, want 403", res.Code, res.Body)
		}
	}
	if len(fl.sent) != 0 {
		t.Errorf("a queued agent send reached a personal chat")
	}
}

func TestIsGroupJID(t *testing.T) {
	for jid, want := range map[string]bool{
		grp: true, grp2: true,
		alice: false, lidChat: false, "": false, "@g.us": false, "g.us": false,
		"status@broadcast": false, "1@newsletter": false, alice + "@g.us": false, "120000000000000001@g.us.x": false,
	} {
		if got := isGroupJID(jid); got != want {
			t.Errorf("isGroupJID(%q) = %v, want %v", jid, got, want)
		}
	}
}
