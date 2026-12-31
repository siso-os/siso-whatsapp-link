package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func setupOnboarding(t *testing.T, onboardingChats []string, reactOnly []string) (*Store, *fakeLink, *API, http.Handler) {
	t.Helper()
	st, _, _, _ := setupCfg(t, Config{Token: tok})
	seed(t, st)
	st.UpsertChat(Chat{JID: grp2, Name: "Fixture Client Group", IsGroup: true})
	st.UpsertChat(Chat{JID: lidChat, Name: "Fixture Owner LID"})
	fl := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true}}
	api := NewAPI(Config{
		Token:                tok,
		AgentToken:           atok,
		SendEnabled:          true,
		AgentReact:           true,
		AgentChats:           []string{grp2},
		AgentOnboardingChats: onboardingChats,
		ReactOnlyChats:       reactOnly,
		ClientChats:          []string{grp2},
		LinkHosts:            []string{"example.org"},
		ProactiveUnanswered:  100,
	}, st, fl, NewHub())
	return st, fl, api, api.Handler()
}

func TestOnboardingAllowsLabelledOneTimeLinkToAllowlistedPersonalChat(t *testing.T) {
	_, fl, _, h := setupOnboarding(t, []string{alice}, nil)
	link := "https://app.example.org/#/door/AbCd1234EfGh5678IjKl9012MnOp"
	body := `{"kind":"onboarding","key":"owner-link:v1","text":"Your one-time sign-in link: ` + link + `"}`
	w := do(h, "POST", "/chats/"+alice+"/send", atok, body)
	if w.Code != 200 {
		t.Fatalf("onboarding send to allowlisted personal chat: %d %s", w.Code, w.Body)
	}
	if len(fl.sent) != 1 {
		t.Fatalf("sent %d, want 1", len(fl.sent))
	}
	if !strings.HasPrefix(fl.texts[0], "✦ ") {
		t.Errorf("onboarding message must wear gateway label, got %q", fl.texts[0])
	}
	if !strings.Contains(fl.texts[0], link) {
		t.Errorf("onboarding message dropped link: %q", fl.texts[0])
	}
	w2 := do(h, "POST", "/chats/"+alice+"/send", atok, body)
	if w2.Code != 200 || !strings.Contains(w2.Body.String(), `"deduped":true`) || len(fl.sent) != 1 {
		t.Errorf("repeat onboarding key: code=%d body=%s sent=%d", w2.Code, w2.Body, len(fl.sent))
	}
	wh := do(h, "GET", "/health", atok, "")
	var hbody struct {
		AgentOnboardingChats []string `json:"agentOnboardingChats"`
	}
	json.Unmarshal(wh.Body.Bytes(), &hbody)
	if len(hbody.AgentOnboardingChats) != 1 || hbody.AgentOnboardingChats[0] != alice {
		t.Errorf("/health agentOnboardingChats = %v, want [%s]", hbody.AgentOnboardingChats, alice)
	}
}

func TestOnboardingPersonalChatRefusesNonOnboardingKindsAndMutations(t *testing.T) {
	_, fl, api, h := setupOnboarding(t, []string{alice}, nil)
	for _, tc := range []struct {
		name string
		path string
		body string
		want int
	}{
		{"default proactive", "/chats/" + alice + "/send", `{"key":"k1","text":"hi"}`, 403},
		{"explicit proactive", "/chats/" + alice + "/send", `{"kind":"proactive","key":"k2","text":"hi"}`, 403},
		{"reply", "/chats/" + alice + "/send", `{"kind":"reply","replyTo":"a1","text":"hi"}`, 403},
		{"edit", "/chats/" + alice + "/edit", `{"id":"a1","text":"edited"}`, 403},
		{"react", "/chats/" + alice + "/react", `{"id":"a1","emoji":"👍"}`, 403},
		{"onboarding missing key", "/chats/" + alice + "/send", `{"kind":"onboarding","text":"Link: https://app.example.org/#/door/AbCd1234EfGh5678"}`, 400},
		{"onboarding with replyTo", "/chats/" + alice + "/send", `{"kind":"onboarding","key":"k3","replyTo":"a1","text":"Link: https://app.example.org/#/door/AbCd1234EfGh5678"}`, 400},
		{"unlisted personal chat", "/chats/" + lidChat + "/send", `{"kind":"onboarding","key":"k4","text":"Link: https://app.example.org/#/door/AbCd1234EfGh5678"}`, 403},
		{"client group not allowlisted for onboarding", "/chats/" + grp2 + "/send", `{"kind":"onboarding","key":"k5","text":"Link: https://app.example.org/#/door/AbCd1234EfGh5678"}`, 403},
	} {
		w := do(h, "POST", tc.path, atok, tc.body)
		if w.Code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
	}
	out := api.dispatch(context.Background(), dispatchIn{Chat: alice, Bare: "bypass", Key: "k6", Kind: KindProactive, Agent: true, Now: time.Now()})
	if out.Code != 403 {
		t.Errorf("dispatch proactive to onboarding personal chat: %d, want 403", out.Code)
	}
	if len(fl.sent) != 0 {
		t.Errorf("unexpected sends: %d", len(fl.sent))
	}
}

func TestOnboardingRespectsReactOnlyAndStrictContentScans(t *testing.T) {
	_, fl1, _, h1 := setupOnboarding(t, []string{alice}, []string{alice})
	w := do(h1, "POST", "/chats/"+alice+"/send", atok, `{"kind":"onboarding","key":"k1","text":"Link: https://app.example.org/#/door/AbCd1234EfGh5678"}`)
	if w.Code != 403 {
		t.Fatalf("react-only personal chat allowed onboarding: %d %s", w.Code, w.Body)
	}
	if len(fl1.sent) != 0 {
		t.Fatalf("sent to react-only chat")
	}

	_, fl2, _, h2 := setupOnboarding(t, []string{alice}, nil)
	for _, bad := range []struct {
		name string
		text string
	}{
		{"off-allowlist host", "Sign in: https://evil.test/#/door/AbCd1234EfGh5678"},
		{"non-https", "Sign in: http://app.example.org/#/door/AbCd1234EfGh5678"},
		{"two links", "A: https://app.example.org/a B: https://app.example.org/b"},
		{"labelled password", "Sign in: https://app.example.org/#/door/AbCd1234 password: secret123"},
		{"api key", "Sign in: https://app.example.org/#/door/AbCd1234 " + "sk_" + "live_" + strings.Repeat("a", 24)},
		{"email", "Contact ops@example.org then open https://app.example.org/#/door/AbCd1234"},
		{"ip address", "Server 10.0.0.1 open https://app.example.org/#/door/AbCd1234"},
	} {
		resp := do(h2, "POST", "/chats/"+alice+"/send", atok, `{"kind":"onboarding","key":"bad:`+strings.ReplaceAll(bad.name, " ", "-")+`","text":`+mustJSON(bad.text)+`}`)
		if resp.Code != 422 {
			t.Errorf("bad onboarding (%s): got %d %s, want 422", bad.name, resp.Code, resp.Body)
		}
	}
	if len(fl2.sent) != 0 {
		t.Errorf("bad onboarding messages leaked %d sends", len(fl2.sent))
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
