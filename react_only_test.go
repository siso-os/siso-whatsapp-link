package main

// The reaction-only wall: in a personal 1:1 chat named in WA_REACT_ONLY_CHATS the agent token never sends, so nothing an
// agent writes can pass for the owner typing there; the agent group gets text, images, quotes and reactions. Since 0.8
// (never post, reply, react, edit or mark-as-read in a personal chat) it does not react there either:
// the personal-chat wall in gate() refuses every agent write to a chat that is not @g.us. The gate is on the gateway, so
// no client (the siso-wa CLI included) can go around it.

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func setupWall(t *testing.T) (*Store, *fakeLink, http.Handler) {
	t.Helper()
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, SendEnabled: true, AgentReact: true,
		AgentChats: []string{grp2}, ReactOnlyChats: []string{alice}})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	now := time.Now().Unix()
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: now, Kind: "text", Text: "fixture ask"}, true)
	return st, fl, h
}

func TestReactOnlyDMGetsNoReactionSince08(t *testing.T) {
	st, fl, h := setupWall(t)
	for _, e := range []string{"👀", "✅", "👍", "⏳", "🔥", ""} {
		st.db.Exec(`UPDATE sends SET ts=ts-10`)
		if w := do(h, "POST", "/chats/"+alice+"/react", atok, `{"id":"a1","emoji":"`+e+`"}`); w.Code != 403 || !strings.Contains(w.Body.String(), "personal_chat") {
			t.Errorf("react %q in a react-only DM: %d %s, want 403 personal_chat", e, w.Code, w.Body)
		}
	}
	if len(fl.reacts) != 0 {
		t.Errorf("a reaction left the gateway: %q", fl.reacts)
	}
}

// 0.6: WA_AGENT_REACT=0 is the one switch. The 0.5 exception that let the agent token put a 👀 in a react-only DM with
// reactions off is gone, because a reaction carries no label and reads as the owner's own.
func TestReactOnlyChatGetsNoReactionWithAgentReactOff(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, SendEnabled: true, ReactOnlyChats: []string{alice}, AgentChats: []string{grp2}})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Agent Group", IsGroup: true})
	st.PutMessage(Message{ChatJID: grp2, ID: "c1", Sender: bob, TS: time.Now().Unix(), Kind: "text", Text: "fixture ask"}, true)
	for _, e := range []string{"👀", "✅", "👍", ""} {
		for _, p := range []struct{ chat, id string }{{alice, "a1"}, {grp2, "c1"}} {
			if w := do(h, "POST", "/chats/"+p.chat+"/react", atok, `{"id":"`+p.id+`","emoji":"`+e+`"}`); w.Code != 403 {
				t.Errorf("agent react %q in %s with reactions off: %d %s, want 403", e, p.chat, w.Code, w.Body)
			}
		}
	}
	if len(fl.reacts) != 0 {
		t.Errorf("a reaction left the gateway: %q", fl.reacts)
	}
	// The owner's own token still reacts.
	if w := do(h, "POST", "/chats/"+alice+"/react", tok, `{"id":"a1","emoji":"👍"}`); w.Code != 200 {
		t.Errorf("API token react: %d", w.Code)
	}
}

func TestReactOnlyChatRefusesEveryKindOfSend(t *testing.T) {
	st, fl, h := setupWall(t)
	bodies := map[string]string{
		"text":        `{"text":"hello"}`,
		"quoted text": `{"text":"hello","replyTo":"a1"}`,
		"keyed text":  `{"text":"hello","key":"k1"}`,
		"image":       imageBody(fixturePNG(t, 8, 8), "caption"),
		"empty":       `{}`,
	}
	for name, body := range bodies {
		w := do(h, "POST", "/chats/"+alice+"/send", atok, body)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "react-only chat") {
			t.Errorf("%s send in a react-only chat: %d %s, want 403 naming the wall", name, w.Code, w.Body)
		}
	}
	if len(fl.texts) != 0 || len(fl.images) != 0 || len(fl.sent) != 0 {
		t.Errorf("something left the gateway: texts %q images %d", fl.texts, len(fl.images))
	}
	if n, _ := st.SendsSince(time.Now().Add(-time.Hour)); n != 0 {
		t.Errorf("ledger rows %d, want 0", n)
	}
	// The wall binds the agent token only: the API token (the owner's own app) is unchanged.
	if w := do(h, "POST", "/chats/"+alice+"/send", tok, `{"text":"hello"}`); w.Code != 200 {
		t.Errorf("API token send in the same chat: %d %s, want 200", w.Code, w.Body)
	}
}

func TestReactOnlyChatIsNotReadableByTheAgentToken(t *testing.T) {
	_, _, h := setupWall(t)
	if w := do(h, "GET", "/chats/"+alice+"/messages", atok, ""); w.Code != 403 {
		t.Errorf("agent read of a react-only chat: %d, want 403", w.Code)
	}
}

func TestReactOnlyWinsOverAgentChatsWhenBothNameAChat(t *testing.T) {
	st, fl, h, _ := setupCfg(t, Config{Token: tok, AgentToken: atok, SendEnabled: true, AgentReact: true,
		AgentChats: []string{alice}, ReactOnlyChats: []string{alice}})
	seed(t, st)
	if w := do(h, "POST", "/chats/"+alice+"/send", atok, `{"text":"hello"}`); w.Code != 403 {
		t.Errorf("send in a chat listed both ways: %d, want 403", w.Code)
	}
	if w := do(h, "POST", "/chats/"+alice+"/react", atok, `{"id":"a1","emoji":"✅"}`); w.Code != 403 {
		t.Errorf("react in a personal chat listed both ways: %d, want 403", w.Code)
	}
	if len(fl.texts) != 0 || len(fl.reacts) != 0 {
		t.Error("something left the gateway")
	}
}

func TestAgentReactRefusesTextInTheEmojiField(t *testing.T) {
	_, fl, h := setupWall(t)
	for _, e := range []string{"hello", "ok thanks", "😡", "👀👀👀👀👀👀👀👀👀", "👀 done"} {
		if w := do(h, "POST", "/chats/"+grp2+"/react", atok, `{"id":"c1","emoji":"`+e+`"}`); w.Code != 400 {
			t.Errorf("react with %q: %d, want 400", e, w.Code)
		}
	}
	if len(fl.reacts) != 0 {
		t.Errorf("a refused reaction left the gateway: %q", fl.reacts)
	}
}

func TestReactOnlyChatStaysInsideTheListedChats(t *testing.T) {
	_, _, h := setupWall(t)
	if w := do(h, "POST", "/chats/"+grp+"/react", atok, `{"id":"g1","emoji":"👀"}`); w.Code != 403 {
		t.Errorf("react in a chat listed nowhere: %d, want 403", w.Code)
	}
}

func TestAgentGroupGetsTextImageQuoteAndReactions(t *testing.T) {
	st, fl, h := setupWall(t)
	pace := func() { st.db.Exec(`UPDATE sends SET ts=ts-10`) } // past the 4 s human gap
	if w := do(h, "POST", "/chats/"+grp2+"/react", atok, `{"id":"c1","emoji":"👀"}`); w.Code != 200 {
		t.Fatalf("group react: %d %s", w.Code, w.Body)
	}
	pace()
	if w := areply(h, grp2, "on it https://bakery.northbeam.space/stock", "c1"); w.Code != 200 {
		t.Fatalf("group quoted text: %d %s", w.Code, w.Body)
	}
	pace()
	if w := do(h, "POST", "/chats/"+grp2+"/send", atok, aimg(fixturePNG(t, 8, 8), "screenshot")); w.Code != 200 {
		t.Fatalf("group image: %d %s", w.Code, w.Body)
	}
	pace()
	if w := do(h, "POST", "/chats/"+grp2+"/react", atok, `{"id":"c1","emoji":"✅"}`); w.Code != 200 {
		t.Fatalf("group react ✅: %d %s", w.Code, w.Body)
	}
	if len(fl.replies) < 1 || fl.replies[0] != "c1" {
		t.Errorf("quoted %q, want c1 first", fl.replies)
	}
	if len(fl.images) != 1 || len(fl.reacts) != 2 {
		t.Errorf("images %d reacts %q", len(fl.images), fl.reacts)
	}
}

func TestHealthListsTheReactOnlyChats(t *testing.T) {
	_, _, h := setupWall(t)
	w := do(h, "GET", "/health", atok, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"reactOnlyChats":["`+alice+`"]`) {
		t.Errorf("health: %d %s", w.Code, w.Body)
	}
}
