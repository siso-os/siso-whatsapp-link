package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func tinyPNG(t *testing.T) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// 1. All-kind contextInfoOf + mentionedJIDs + media metadata + LID canonicalization + /messages & /search exposure.

func TestContextInfoAndMentionedJIDsAcrossAllMessageKinds(t *testing.T) {
	ci := func(stanza string, mentions ...string) *waE2E.ContextInfo {
		return &waE2E.ContextInfo{
			StanzaID:     proto.String(stanza),
			MentionedJID: mentions,
		}
	}
	makePoll := func(name string, c *waE2E.ContextInfo) *waE2E.PollCreationMessage {
		return &waE2E.PollCreationMessage{
			Name:        proto.String(name),
			ContextInfo: c,
		}
	}

	cases := []struct {
		name string
		msg  *waE2E.Message
	}{
		{"ExtendedTextMessage", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("hi"), ContextInfo: ci("Q_EXT", alice, alice, bob)}}},
		{"ImageMessage", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("img"), ContextInfo: ci("Q_IMG", alice)}}},
		{"VideoMessage", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: proto.String("vid"), ContextInfo: ci("Q_VID", alice)}}},
		{"AudioMessage", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{ContextInfo: ci("Q_AUD", alice)}}},
		{"DocumentMessage", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("doc"), ContextInfo: ci("Q_DOC", alice)}}},
		{"DocumentWithCaptionMessage", &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{
			Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("capdoc"), ContextInfo: ci("Q_DWC", alice)}},
		}}},
		{"StickerMessage", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{ContextInfo: ci("Q_STK", alice)}}},
		{"ContactMessage", &waE2E.Message{ContactMessage: &waE2E.ContactMessage{DisplayName: proto.String("A"), ContextInfo: ci("Q_CNT", alice)}}},
		{"ContactsArrayMessage", &waE2E.Message{ContactsArrayMessage: &waE2E.ContactsArrayMessage{DisplayName: proto.String("AB"), ContextInfo: ci("Q_CAR", alice)}}},
		{"LocationMessage", &waE2E.Message{LocationMessage: &waE2E.LocationMessage{Name: proto.String("HQ"), ContextInfo: ci("Q_LOC", alice)}}},
		{"LiveLocationMessage", &waE2E.Message{LiveLocationMessage: &waE2E.LiveLocationMessage{ContextInfo: ci("Q_LLOC", alice)}}},
		{"PollCreationMessage", &waE2E.Message{PollCreationMessage: makePoll("P1", ci("Q_P1", alice))}},
		{"PollCreationMessageV2", &waE2E.Message{PollCreationMessageV2: makePoll("P2", ci("Q_P2", alice))}},
		{"PollCreationMessageV3", &waE2E.Message{PollCreationMessageV3: makePoll("P3", ci("Q_P3", alice))}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotedID(tc.msg); got == "" || !strings.HasPrefix(got, "Q_") {
				t.Fatalf("quotedID(%s) = %q, want Q_*", tc.name, got)
			}
			mids := mentionedJIDs(tc.msg)
			if len(mids) == 0 || mids[0] != alice {
				t.Fatalf("mentionedJIDs(%s) = %v, want [%s ...]", tc.name, mids, alice)
			}
		})
	}

	// Deduplication preserves order and strips empty values.
	dupMsg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("ping"),
		ContextInfo: ci("Q_DUP", "", alice, " ", bob, alice),
	}}
	got := mentionedJIDs(dupMsg)
	if len(got) != 2 || got[0] != alice || got[1] != bob {
		t.Fatalf("dedupe mentionedJIDs = %v, want [%s %s]", got, alice, bob)
	}
}

func TestLinkPutCanonicalizesLIDMentionsStoresMediaMetaAndHandlesNilSoak(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	container, err := sqlstore.New(ctx, "sqlite", "file:"+filepath.Join(dir, "session.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if dev.LIDs == nil {
		dev.LIDs = container.LIDMap
	}
	lid := types.NewJID("999000111222", types.HiddenUserServer)
	pn := types.NewJID("100000000001", types.DefaultUserServer)
	if err := dev.LIDs.PutLIDMapping(ctx, lid, pn); err != nil {
		t.Fatal(err)
	}

	cli := whatsmeow.NewClient(dev, waLog.Noop)
	hub := NewHub()
	link := &Link{cli: cli, st: st, hub: hub, soak: nil} // intentionally nil soak

	chatJID, _ := types.ParseJID(grp2)
	senderJID, _ := types.ParseJID(bob)
	ev := &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chatJID, Sender: senderJID, IsGroup: true},
			ID:            "VID_META_1",
			Timestamp:     time.Unix(1796800100, 0),
			PushName:      "Bob",
		},
		Message: &waE2E.Message{
			VideoMessage: &waE2E.VideoMessage{
				Caption:    proto.String("demo clip needle"),
				Mimetype:   proto.String("video/mp4"),
				FileLength: proto.Uint64(4_194_304),
				Seconds:    proto.Uint32(47),
				ContextInfo: &waE2E.ContextInfo{
					StanzaID:     proto.String("ORIG_99"),
					MentionedJID: []string{lid.String(), pn.String(), bob},
				},
			},
		},
	}

	// Must not panic when l.soak is nil.
	link.handle(ev)

	api := NewAPI(Config{Token: tok}, st, &fakeLink{status: LinkStatus{Connected: true}}, hub)
	h := api.Handler()

	// Verify GET /chats/{jid}/messages exposes quotedId, canonicalized deduplicated mentionedJids, mediaBytes, mediaSeconds.
	w := do(h, "GET", "/chats/"+grp2+"/messages", tok, "")
	if w.Code != 200 {
		t.Fatalf("GET /messages got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}
	m := resp.Messages[0]
	if m.QuotedID != "ORIG_99" {
		t.Fatalf("QuotedID = %q, want ORIG_99", m.QuotedID)
	}
	if m.MediaBytes != 4_194_304 || m.MediaSeconds != 47 {
		t.Fatalf("media meta = (%d, %d), want (4194304, 47)", m.MediaBytes, m.MediaSeconds)
	}
	if len(m.MentionedJIDs) != 2 || m.MentionedJIDs[0] != pn.String() || m.MentionedJIDs[1] != bob {
		t.Fatalf("MentionedJIDs = %v, want [%s %s]", m.MentionedJIDs, pn.String(), bob)
	}

	// Verify GET /search returns the same fields cleanly.
	ws := do(h, "GET", "/search?q=needle&chat="+grp2, tok, "")
	if ws.Code != 200 {
		t.Fatalf("GET /search got %d: %s", ws.Code, ws.Body.String())
	}
	var sresp struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(ws.Body.Bytes(), &sresp); err != nil {
		t.Fatal(err)
	}
	if len(sresp.Messages) != 1 || sresp.Messages[0].MediaBytes != 4_194_304 || len(sresp.Messages[0].MentionedJIDs) != 2 {
		t.Fatalf("GET /search missing fields: %+v", sresp.Messages)
	}
}

func TestOpenStoreAdditiveMigrationAndErrorClosesDB(t *testing.T) {
	// Planted-defect: invalid key length fails cleanly; unwritable directory fails cleanly without leaking.
	if _, err := OpenStore(filepath.Join(t.TempDir(), "x.db"), []byte("short")); err == nil {
		t.Fatal("expected error for short key")
	}
	badPath := filepath.Join(t.TempDir(), "no-such-dir", "sub", "messages.db")
	if _, err := OpenStore(badPath, bytes.Repeat([]byte{3}, 32)); err == nil {
		t.Fatal("expected error for unwritable db path")
	}

	// Existing store re-opened idempotently retains mentionedJids + media metadata.
	dbPath := filepath.Join(t.TempDir(), "reopen.db")
	key := bytes.Repeat([]byte{5}, 32)
	st, err := OpenStore(dbPath, key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.PutMessage(Message{
		ChatJID: grp, ID: "m1", Sender: alice, TS: 100, Kind: "video",
		MentionedJIDs: []string{bob}, MediaBytes: 12345, MediaSeconds: 9,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := OpenStore(dbPath, key)
	if err != nil {
		t.Fatalf("re-open failed: %v", err)
	}
	defer st2.Close()
	ms, err := st2.Messages(grp, 0, 10)
	if err != nil || len(ms) != 1 || ms[0].MediaBytes != 12345 || ms[0].MediaSeconds != 9 || len(ms[0].MentionedJIDs) != 1 || ms[0].MentionedJIDs[0] != bob {
		t.Fatalf("after reopen got %+v err=%v", ms, err)
	}
}

// 2. Outgoing mentions on POST /chats/{jid}/send + outbox.go + attachContext / quoteContext hardening.

func TestOutgoingMentionsValidationSendImageAndOutboxPreservation(t *testing.T) {
	st, fl, h, _ := setup(t, true)
	st.UpsertChat(Chat{JID: grp, Name: "Group", IsGroup: true})
	st.UpsertChat(Chat{JID: alice, Name: "Alice", IsGroup: false})
	st.PutMessage(Message{ChatJID: grp, ID: "q1", Sender: bob, TS: 100, Kind: "text", Text: "hi"}, true)

	// Valid group text send with PN + LID + AD-suffixed duplicate -> normalized & deduplicated.
	lidStr := "777888999@lid"
	adAlice := "100000000001:4@s.whatsapp.net"
	body := fmt.Sprintf(`{"text":"@100000000001 ping","replyTo":"q1","mentions":[%q,%q,%q]}`, adAlice, lidStr, alice)
	w := do(h, "POST", "/chats/"+grp+"/send", tok, body)
	if w.Code != 200 {
		t.Fatalf("group send with mentions got %d: %s", w.Code, w.Body.String())
	}
	if len(fl.mentions) != 1 || len(fl.mentions[0]) != 2 || fl.mentions[0][0] != alice || fl.mentions[0][1] != lidStr {
		t.Fatalf("passed mentions = %v, want [%s %s]", fl.mentions, alice, lidStr)
	}

	// Valid group image send with mentions.
	st.db.Exec(`DELETE FROM sends`) // clear human-pace gap for test
	imgBody := fmt.Sprintf(`{"image":%q,"caption":"check this","mentions":[%q]}`, tinyPNG(t), bob)
	wi := do(h, "POST", "/chats/"+grp+"/send", tok, imgBody)
	if wi.Code != 200 {
		t.Fatalf("image send with mentions got %d: %s", wi.Code, wi.Body.String())
	}
	if len(fl.mentions) != 2 || len(fl.mentions[1]) != 1 || fl.mentions[1][0] != bob {
		t.Fatalf("image mentions = %v, want [%s]", fl.mentions, bob)
	}

	// Negative control: DM chat rejects mentions (400).
	wdm := do(h, "POST", "/chats/"+alice+"/send", tok, fmt.Sprintf(`{"text":"hi","mentions":[%q]}`, bob))
	if wdm.Code != 400 {
		t.Fatalf("DM mentions got %d, want 400", wdm.Code)
	}

	// Negative control: >20 mentions rejected (400).
	tooMany := make([]string, 21)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("100000000%03d@s.whatsapp.net", i)
	}
	tmJSON, _ := json.Marshal(map[string]any{"text": "hi", "mentions": tooMany})
	wtm := do(h, "POST", "/chats/"+grp+"/send", tok, string(tmJSON))
	if wtm.Code != 400 {
		t.Fatalf("21 mentions got %d, want 400", wtm.Code)
	}

	// Negative control: invalid JIDs (group JID, malformed, empty user) rejected (400).
	for _, bad := range []string{grp, "not-a-jid", "@s.whatsapp.net", "123@broadcast"} {
		wb := do(h, "POST", "/chats/"+grp+"/send", tok, fmt.Sprintf(`{"text":"hi","mentions":[%q]}`, bad))
		if wb.Code != 400 {
			t.Fatalf("bad mention %q got %d, want 400", bad, wb.Code)
		}
	}

	// Outbox preservation across quiet hours -> DrainOutbox passes mentions through.
	dir := t.TempDir()
	stQ, err := OpenStore(filepath.Join(dir, "q.db"), bytes.Repeat([]byte{6}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer stQ.Close()
	stQ.UpsertChat(Chat{JID: grp2, Name: "Ops", IsGroup: true})
	flQ := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true}}
	now := time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC)
	apiQ := NewAPI(Config{
		Token: tok, AgentToken: atok, AgentChats: []string{grp2},
		SendEnabled: true, TZ: "UTC", Quiet: "22:00-07:00",
	}, stQ, flQ, NewHub())
	apiQ.now = func() time.Time { return now }
	hQ := apiQ.Handler()

	wq := do(hQ, "POST", "/chats/"+grp2+"/send", atok,
		fmt.Sprintf(`{"text":"Morning update ready","kind":"proactive","key":"k-quiet-m","mentions":[%q]}`, alice))
	if wq.Code != 202 {
		t.Fatalf("quiet-hours queue got %d: %s", wq.Code, wq.Body.String())
	}
	morning := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)
	apiQ.now = func() time.Time { return morning }
	if sent := apiQ.DrainOutbox(context.Background(), morning); sent != 1 {
		t.Fatalf("DrainOutbox sent = %d, want 1", sent)
	}
	if len(flQ.mentions) != 1 || len(flQ.mentions[0]) != 1 || flQ.mentions[0][0] != alice {
		t.Fatalf("outbox drained mentions = %v, want [%s]", flQ.mentions, alice)
	}
}

func TestAttachContextAndQuoteContextRejectsMissingMalformedOrCrossChat(t *testing.T) {
	link := &Link{}
	chatJID, _ := types.ParseJID(grp2)
	validRaw, _ := proto.Marshal(&waE2E.Message{Conversation: proto.String("original question")})

	// Valid reply + mentions combined.
	ci, err := link.attachContext(chatJID, &Quote{Chat: grp2, ID: "M1", Sender: bob, Raw: validRaw}, []string{alice})
	if err != nil {
		t.Fatalf("attachContext valid failed: %v", err)
	}
	if ci.GetStanzaID() != "M1" || ci.GetParticipant() != bob || ci.GetRemoteJID() != grp2 ||
		ci.GetQuotedMessage().GetConversation() != "original question" || len(ci.GetMentionedJID()) != 1 || ci.GetMentionedJID()[0] != alice {
		t.Fatalf("unexpected ContextInfo: %+v", ci)
	}

	// Mentions only (no reply).
	ciM, err := link.attachContext(chatJID, nil, []string{alice})
	if err != nil || ciM == nil || ciM.GetStanzaID() != "" || len(ciM.GetMentionedJID()) != 1 {
		t.Fatalf("mentions-only ContextInfo = (%+v, %v)", ciM, err)
	}

	// Neither reply nor mentions -> nil.
	if ciN, err := link.attachContext(chatJID, nil, nil); err != nil || ciN != nil {
		t.Fatalf("empty attachContext = (%+v, %v), want (nil, nil)", ciN, err)
	}

	// Planted-defect negative controls: missing raw, corrupt proto, cross-chat quote -> ErrBadQuote.
	badQuotes := []struct {
		name string
		q    Quote
	}{
		{"missing raw", Quote{Chat: grp2, ID: "M1", Sender: bob, Raw: nil}},
		{"empty id", Quote{Chat: grp2, ID: "", Sender: bob, Raw: validRaw}},
		{"corrupt raw", Quote{Chat: grp2, ID: "M1", Sender: bob, Raw: []byte{0xff, 0xff, 0xff, 0xff}}},
		{"cross-chat", Quote{Chat: grp, ID: "M1", Sender: bob, Raw: validRaw}},
	}
	for _, tc := range badQuotes {
		if _, err := link.quoteContext(chatJID, tc.q); !errors.Is(err, ErrBadQuote) {
			t.Fatalf("quoteContext(%s) err = %v, want ErrBadQuote", tc.name, err)
		}
	}
}

// 3. internalOps human self-reply quoting (gate.go, store.go).

func TestInternalOpsHumanSelfReplyAllowedAndAgentOrClientRejected(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "ops.db"), bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	polPath := filepath.Join(dir, "chat-policy.json")
	polJSON := fmt.Sprintf(`{
		"chats": {
			%q: {"internalOps": true, "botPrefix": "🤖 ", "quiet": null},
			%q: {"client": true, "quiet": null}
		}
	}`, grp2, grp)
	if err := os.WriteFile(polPath, []byte(polJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	fl := &fakeLink{status: LinkStatus{State: "connected", LoggedIn: true, Connected: true}, groupInfo: map[string]GroupInfo{grp: {JID: grp, ParticipantCount: 2}}}
	api := NewAPI(Config{
		Token: tok, AgentToken: atok,
		AgentChats:  []string{grp2, grp, alice},
		SendEnabled: true, PolicyPath: polPath,
	}, st, fl, NewHub())
	if err := api.policy.Load(); err != nil {
		t.Fatal(err)
	}
	api.now = func() time.Time { return now }
	h := api.Handler()

	st.UpsertChat(Chat{JID: grp2, Name: "ZEST Ops & alerts", IsGroup: true})
	st.UpsertChat(Chat{JID: grp, Name: "Client Shared Group", IsGroup: true})
	st.UpsertChat(Chat{JID: alice, Name: "Personal DM", IsGroup: false})

	// Owner types !brief from phone in internalOps group (fromMe=1, agent=0).
	st.PutMessage(Message{ChatJID: grp2, ID: "owner_cmd", Sender: alice, FromMe: true, TS: now.Add(-time.Minute).Unix(), Kind: "text", Text: "!brief"}, true)
	w := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"All DEV checks green.","kind":"reply","voice":"bot","replyTo":"owner_cmd"}`)
	if w.Code != 200 {
		t.Fatalf("internalOps self-reply got %d: %s", w.Code, w.Body.String())
	}
	if len(fl.replies) != 1 || fl.replies[0] != "owner_cmd" || !strings.HasPrefix(fl.texts[0], "🤖 ") {
		t.Fatalf("unexpected reply: replies=%v texts=%v", fl.replies, fl.texts)
	}

	// Negative control 1: replying to an agent-sent message (agent=1) in internalOps MUST be rejected (403).
	st.PutMessage(Message{ChatJID: grp2, ID: "agent_msg", Sender: alice, FromMe: true, TS: now.Add(-30 * time.Second).Unix(), Kind: "text", Text: "status line"}, true)
	st.LogSendKind(grp2, "agent_msg", true, true, "k-ag", "reply", "fp1")
	st.db.Exec(`DELETE FROM sends WHERE id != 'agent_msg'`)
	wAg := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"Echoing agent","kind":"reply","voice":"bot","replyTo":"agent_msg"}`)
	if wAg.Code != 403 {
		t.Fatalf("reply to agent message in internalOps got %d, want 403: %s", wAg.Code, wAg.Body.String())
	}

	// Negative control 2: replying to a bot-prefixed owner-token post (agent=0, starts with 🤖) MUST be rejected (403).
	st.PutMessage(Message{ChatJID: grp2, ID: "bot_prefixed", Sender: alice, FromMe: true, TS: now.Add(-20 * time.Second).Unix(), Kind: "text", Text: "🤖 automated notice"}, true)
	wBP := do(h, "POST", "/chats/"+grp2+"/send", atok, `{"text":"Echoing bot prefix","kind":"reply","voice":"bot","replyTo":"bot_prefixed"}`)
	if wBP.Code != 403 {
		t.Fatalf("reply to bot-prefixed message got %d, want 403: %s", wBP.Code, wBP.Body.String())
	}

	// Negative control 3: client-shared group (internalOps=false) MUST STILL reject fromMe=1 self-reply (403).
	st.PutMessage(Message{ChatJID: grp, ID: "owner_in_client", Sender: alice, FromMe: true, TS: now.Add(-time.Minute).Unix(), Kind: "text", Text: "!brief"}, true)
	wCli := do(h, "POST", "/chats/"+grp+"/send", atok, `{"text":"Trying reply","kind":"reply","voice":"bot","replyTo":"owner_in_client"}`)
	if wCli.Code != 403 {
		t.Fatalf("self-reply in client-shared group got %d, want 403: %s", wCli.Code, wCli.Body.String())
	}

	// Negative control 4: personal 1:1 DM MUST STILL reject reply (403).
	st.PutMessage(Message{ChatJID: alice, ID: "dm_msg", Sender: alice, FromMe: false, TS: now.Add(-time.Minute).Unix(), Kind: "text", Text: "hello there"}, true)
	wDM := do(h, "POST", "/chats/"+alice+"/send", atok, `{"text":"Trying DM reply","kind":"reply","voice":"bot","replyTo":"dm_msg"}`)
	if wDM.Code != 403 {
		t.Fatalf("reply in personal DM got %d, want 403: %s", wDM.Code, wDM.Body.String())
	}
}

// 4. Hardened pollvotes.go (unknown poll, expiry, option hash & cardinality validation, unvote, created_at immutability).

func TestHardenedPollVotesRejectionExpiryCardinalityUnvoteAndImmutability(t *testing.T) {
	st, _, h, _ := setup(t, true)
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	st.now = func() time.Time { return now }
	hub := NewHub()
	sub := hub.Subscribe()
	defer hub.Unsubscribe(sub)
	link := &Link{st: st, hub: hub, now: func() time.Time { return now }}

	pollID := "POLL_HARDENED_1"
	opts := []string{"Approve", "Snooze 2h", "Reject"}
	hA := sha256.Sum256([]byte(opts[0]))
	hB := sha256.Sum256([]byte(opts[1]))
	hBad := sha256.Sum256([]byte("Phantom Option"))

	// Negative control: vote for unknown poll -> ErrPollNotFound, zero rows, zero SSE events, API returns 404.
	if err := link.applyPollVote(grp, "UNKNOWN_POLL", alice, "Alice", false, [][]byte{hA[:]}, base.Unix(), true); !errors.Is(err, ErrPollNotFound) {
		t.Fatalf("unknown poll vote err = %v, want ErrPollNotFound", err)
	}
	if w := do(h, "GET", "/chats/"+grp+"/polls/UNKNOWN_POLL/votes", tok, ""); w.Code != 404 {
		t.Fatalf("unknown poll GET got %d, want 404", w.Code)
	}
	select {
	case ev := <-sub:
		t.Fatalf("unexpected SSE event for rejected unknown poll vote: %+v", ev)
	default:
	}

	// Create poll (selectable=1) at base.
	if err := st.SavePoll(grp, pollID, "Ship DEV?", opts, 1, base.Unix()); err != nil {
		t.Fatal(err)
	}

	// Immutability check: duplicate SavePoll with different created_at & options MUST NOT reset created_at or options.
	if err := st.SavePoll(grp, pollID, "Tampered?", []string{"X", "Y"}, 2, base.Add(10*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	gotPoll, ok := st.GetPoll(grp, pollID)
	if !ok || gotPoll.CreatedAt != base.Unix() || gotPoll.Question != "Ship DEV?" || gotPoll.Selectable != 1 || len(gotPoll.Options) != 3 {
		t.Fatalf("SavePoll mutated immutable poll: %+v", gotPoll)
	}

	// Negative control: unknown option hash rejected (zero synthetic sha256 strings stored!).
	if err := link.applyPollVote(grp, pollID, alice, "Alice", false, [][]byte{hBad[:]}, base.Add(time.Minute).Unix(), true); !errors.Is(err, ErrPollInvalidOption) {
		t.Fatalf("unknown hash err = %v, want ErrPollInvalidOption", err)
	}

	// Negative control: selecting 2 options when selectable=1 rejected with ErrPollTooManyOptions.
	if err := link.applyPollVote(grp, pollID, alice, "Alice", false, [][]byte{hA[:], hB[:]}, base.Add(2*time.Minute).Unix(), true); !errors.Is(err, ErrPollTooManyOptions) {
		t.Fatalf("too many options err = %v, want ErrPollTooManyOptions", err)
	}

	// Valid sequence: Vote A -> Vote B -> Unvote ([]).
	if err := link.applyPollVote(grp, pollID, alice, "Alice", false, [][]byte{hA[:]}, base.Add(3*time.Minute).Unix(), true); err != nil {
		t.Fatalf("vote A failed: %v", err)
	}
	_, tally := st.PollVotes(grp, pollID)
	if tally["Approve"] != 1 || len(tally) != 1 {
		t.Fatalf("tally after A = %+v", tally)
	}
	evA := <-sub
	if evA.Type != "poll_vote" || evA.PollID != pollID {
		t.Fatalf("unexpected SSE event for vote A: %+v", evA)
	}

	if err := link.applyPollVote(grp, pollID, alice, "Alice", false, [][]byte{hB[:]}, base.Add(4*time.Minute).Unix(), true); err != nil {
		t.Fatalf("vote B failed: %v", err)
	}
	_, tally = st.PollVotes(grp, pollID)
	if tally["Approve"] != 0 || tally["Snooze 2h"] != 1 {
		t.Fatalf("tally after B = %+v", tally)
	}
	<-sub

	if err := link.applyPollVote(grp, pollID, alice, "Alice", false, [][]byte{}, base.Add(5*time.Minute).Unix(), true); err != nil {
		t.Fatalf("unvote failed: %v", err)
	}
	votes, tally := st.PollVotes(grp, pollID)
	if len(votes) != 1 || len(votes[0].Selected) != 0 || len(tally) != 0 {
		t.Fatalf("after unvote votes=%+v tally=%+v", votes, tally)
	}
	<-sub

	// Negative control: expired poll (>24h from created_at) rejects vote cleanly!
	now = base.Add(24*time.Hour + time.Second)
	if err := link.applyPollVote(grp, pollID, bob, "Bob", false, [][]byte{hA[:]}, now.Unix(), true); !errors.Is(err, ErrPollExpired) {
		t.Fatalf("expired poll vote err = %v, want ErrPollExpired", err)
	}
	// Also test replayed old ts when wall clock is past expiry.
	if err := link.applyPollVote(grp, pollID, bob, "Bob", false, [][]byte{hA[:]}, base.Add(10*time.Minute).Unix(), true); !errors.Is(err, ErrPollExpired) {
		t.Fatalf("replayed vote after expiry err = %v, want ErrPollExpired", err)
	}
	_, tallyAfterExp := st.PollVotes(grp, pollID)
	if len(tallyAfterExp) != 0 {
		t.Fatalf("expired vote mutated tally: %+v", tallyAfterExp)
	}
	select {
	case ev := <-sub:
		t.Fatalf("unexpected SSE event for expired vote: %+v", ev)
	default:
	}

	// Planted-defect: orphan vote row in SQLite without a poll row MUST STILL return 404 (no phantom poll synthesis).
	_, _ = st.db.Exec(`INSERT INTO poll_votes (chat, poll_id, voter, voter_name, selected_enc, ts) VALUES (?,?,?,?,?,?)`,
		grp, "ORPHAN_POLL", alice, "Alice", st.seal([]byte(`["Approve"]`)), base.Unix())
	if w := do(h, "GET", "/chats/"+grp+"/polls/ORPHAN_POLL/votes", tok, ""); w.Code != 404 {
		t.Fatalf("orphan poll GET got %d, want 404", w.Code)
	}
}

// 5a. Strict (ts, id) pagination via before & beforeId.

func TestMessagesStrictTimestampIDPaginationAndBackwardsCompat(t *testing.T) {
	st, _, h, _ := setup(t, false)
	st.UpsertChat(Chat{JID: grp, Name: "Burst", IsGroup: true})

	// Insert 10 messages sharing the exact same timestamp, plus 1 older and 1 newer.
	expectedIDs := []string{"a_old", "m01", "m02", "m03", "m04", "m05", "m06", "m07", "m08", "m09", "m10", "z_new"}
	st.PutMessage(Message{ChatJID: grp, ID: "a_old", Sender: bob, TS: 4999, Kind: "text", Text: "old"}, true)
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("m%02d", i)
		st.PutMessage(Message{ChatJID: grp, ID: id, Sender: bob, TS: 5000, Kind: "text", Text: id}, true)
	}
	st.PutMessage(Message{ChatJID: grp, ID: "z_new", Sender: bob, TS: 5001, Kind: "text", Text: "new"}, true)

	// Walk backwards using (before, beforeId) with limit=3; every row must appear exactly once.
	var collected []string
	before := int64(0)
	beforeID := ""
	for pages := 0; pages < 10; pages++ {
		url := fmt.Sprintf("/chats/%s/messages?limit=3", grp)
		if before > 0 {
			url += fmt.Sprintf("&before=%d&beforeId=%s", before, beforeID)
		}
		w := do(h, "GET", url, tok, "")
		if w.Code != 200 {
			t.Fatalf("page %d got %d: %s", pages, w.Code, w.Body.String())
		}
		var resp struct {
			Messages []Message `json:"messages"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Messages) == 0 {
			break
		}
		// Prepend page (pages walk newest -> oldest; each page is oldest-first).
		pageIDs := make([]string, len(resp.Messages))
		for i, m := range resp.Messages {
			pageIDs[i] = m.ID
		}
		collected = append(pageIDs, collected...)
		before = resp.Messages[0].TS
		beforeID = resp.Messages[0].ID
	}

	if len(collected) != len(expectedIDs) {
		t.Fatalf("paginated count = %d (%v), want %d (%v)", len(collected), collected, len(expectedIDs), expectedIDs)
	}
	for i := range expectedIDs {
		if collected[i] != expectedIDs[i] {
			t.Fatalf("idx %d = %q, want %q (all=%v)", i, collected[i], expectedIDs[i], collected)
		}
	}

	// Backwards compatibility: before=5000 WITHOUT beforeId returns only ts < 5000 ("a_old").
	wb := do(h, "GET", fmt.Sprintf("/chats/%s/messages?before=5000&limit=10", grp), tok, "")
	var bresp struct {
		Messages []Message `json:"messages"`
	}
	_ = json.Unmarshal(wb.Body.Bytes(), &bresp)
	if len(bresp.Messages) != 1 || bresp.Messages[0].ID != "a_old" {
		t.Fatalf("backwards-compat before=5000 got %+v, want [a_old]", bresp.Messages)
	}
}

// 5b. Bounded ring buffer (256 events) + SSE id: <seq> & Last-Event-ID replay.

func TestHubRingBufferAndSSELastEventIDReplayAndOverflow(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "sse.db"), bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub := NewHub()
	api := NewAPI(Config{Token: tok}, st, &fakeLink{status: LinkStatus{Connected: true}}, hub)
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()

	// Publish 10 events before connecting.
	for i := 1; i <= 10; i++ {
		hub.Publish(Event{Type: "message", Chat: grp})
	}

	// Connect with Last-Event-ID: 4 -> must replay 5..10 and then stream live 11.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Last-Event-ID", "4")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Publish one live event right after stream opens.
	go func() {
		time.Sleep(50 * time.Millisecond)
		hub.Publish(Event{Type: "poll_vote", Chat: grp, PollID: "P11"})
	}()

	var seqs []uint64
	scanner := bufio.NewScanner(resp.Body)
	var curID uint64
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id: ") {
			curID, _ = strconv.ParseUint(strings.TrimPrefix(line, "id: "), 10, 64)
		}
		if strings.HasPrefix(line, "data: ") && curID > 0 {
			rawJSON := strings.TrimPrefix(line, "data: ")
			var kv map[string]any
			if err := json.Unmarshal([]byte(rawJSON), &kv); err != nil {
				t.Fatalf("bad SSE JSON: %v", err)
			}
			// Strictly content-free metadata keys only!
			for k := range kv {
				if k != "type" && k != "chat" && k != "pollId" && k != "seq" {
					t.Fatalf("SSE event leaked unexpected field %q", k)
				}
			}
			seqs = append(seqs, curID)
			curID = 0
			if len(seqs) == 7 { // 5..11
				cancel()
				break
			}
		}
	}
	if len(seqs) != 7 || seqs[0] != 5 || seqs[6] != 11 {
		t.Fatalf("SSE replay+live seqs = %v, want [5 6 7 8 9 10 11]", seqs)
	}

	// Planted-defect negative control: overflow slow 64-slot subscriber AND 256-event ring (publish 300 more -> total 311).
	slowSub := hub.Subscribe()
	defer hub.Unsubscribe(slowSub)
	for i := 0; i < 300; i++ {
		hub.Publish(Event{Type: "message", Chat: grp})
	}
	// Reconnecting from Last-Event-ID: 10 is behind the 256-event ring (oldest=56..311) -> gap=true + 256 events.
	ch2, backlog, gap := hub.SubscribeFrom(10)
	defer hub.Unsubscribe(ch2)
	if !gap || len(backlog) != hubRingSize || backlog[0].Seq != 56 || backlog[len(backlog)-1].Seq != 311 {
		t.Fatalf("overflow SubscribeFrom(10): gap=%v len=%d first=%d last=%d", gap, len(backlog), backlog[0].Seq, backlog[len(backlog)-1].Seq)
	}
}

// 5c. ?maxBytes=<n> pre-download guard (clamped <= 25 MiB) on GET /media/{jid}/{id}.

func TestMediaMaxBytesPreDownloadGuardAndClamp(t *testing.T) {
	st, fl, h, _ := setup(t, false)
	fl.media = bytes.Repeat([]byte("V"), 2048)

	bigRaw, _ := proto.Marshal(&waE2E.Message{
		VideoMessage: &waE2E.VideoMessage{
			Mimetype:   proto.String("video/mp4"),
			FileLength: proto.Uint64(26 << 20), // 26 MiB
			Seconds:    proto.Uint32(30),
		},
	})
	smallRaw, _ := proto.Marshal(&waE2E.Message{
		VideoMessage: &waE2E.VideoMessage{
			Mimetype:   proto.String("video/mp4"),
			FileLength: proto.Uint64(1024),
			Seconds:    proto.Uint32(3),
		},
	})
	unknownLenRaw, _ := proto.Marshal(&waE2E.Message{
		VideoMessage: &waE2E.VideoMessage{
			Mimetype: proto.String("video/mp4"),
		},
	})
	st.PutMessage(Message{ChatJID: grp, ID: "big", Sender: bob, TS: 100, Kind: "video", HasMedia: true, Raw: bigRaw}, true)
	st.PutMessage(Message{ChatJID: grp, ID: "small", Sender: bob, TS: 101, Kind: "video", HasMedia: true, Raw: smallRaw}, true)
	st.PutMessage(Message{ChatJID: grp, ID: "unk", Sender: bob, TS: 102, Kind: "video", HasMedia: true, Raw: unknownLenRaw}, true)

	// Pre-download guard refuses oversized video BEFORE Download is called.
	if w := do(h, "GET", "/media/"+grp+"/big?maxBytes=10485760", tok, ""); w.Code != 413 {
		t.Fatalf("big video under 10MiB cap got %d, want 413", w.Code)
	}
	if fl.downloads != 0 {
		t.Fatalf("Download was called %d times on oversized video, want 0", fl.downloads)
	}

	// Clamp test: requesting maxBytes > 25 MiB clamps to 25 MiB, so 26 MiB video STILL returns 413 pre-download!
	if w := do(h, "GET", "/media/"+grp+"/big?maxBytes=999999999", tok, ""); w.Code != 413 {
		t.Fatalf("big video above 25MiB clamp got %d, want 413", w.Code)
	}
	if fl.downloads != 0 {
		t.Fatalf("Download was called %d times on >25MiB clamped video, want 0", fl.downloads)
	}

	// Invalid maxBytes returns 400 pre-download.
	for _, bad := range []string{"0", "-5", "abc"} {
		if w := do(h, "GET", "/media/"+grp+"/small?maxBytes="+bad, tok, ""); w.Code != 400 {
			t.Fatalf("bad maxBytes=%s got %d, want 400", bad, w.Code)
		}
	}

	// Small video within maxBytes succeeds (200) and downloads once.
	if w := do(h, "GET", "/media/"+grp+"/small?maxBytes=4096", tok, ""); w.Code != 200 {
		t.Fatalf("small video within cap got %d, want 200: %s", w.Code, w.Body.String())
	}
	if fl.downloads != 1 {
		t.Fatalf("downloads = %d, want 1", fl.downloads)
	}

	// Unknown-size video with ?maxBytes= MUST be refused pre-download with 413 and zero Download calls.
	downloadsBeforeUnk := fl.downloads
	wUnk := do(h, "GET", "/media/"+grp+"/unk?maxBytes=1024", tok, "")
	if wUnk.Code != 413 {
		t.Fatalf("unknown-len video with maxBytes got %d, want 413: %s", wUnk.Code, wUnk.Body.String())
	}
	var unkBody map[string]any
	if err := json.Unmarshal(wUnk.Body.Bytes(), &unkBody); err != nil || unkBody["error"] != "media size unknown; bounded transfer refused" {
		t.Fatalf("unknown-len video 413 body = %s, want bounded transfer refused error", wUnk.Body.String())
	}
	if fl.downloads != downloadsBeforeUnk {
		t.Fatalf("Download was called on unknown-size video with maxBytes (%d -> %d), want 0 new calls", downloadsBeforeUnk, fl.downloads)
	}

	// Unbounded caller (no ?maxBytes=) on unknown-size video stays backwards-compatible (200).
	if wUnbounded := do(h, "GET", "/media/"+grp+"/unk", tok, ""); wUnbounded.Code != 200 {
		t.Fatalf("unbounded unknown-len video got %d, want 200", wUnbounded.Code)
	}
	if fl.downloads != downloadsBeforeUnk+1 {
		t.Fatalf("downloads after unbounded unknown-len video = %d, want %d", fl.downloads, downloadsBeforeUnk+1)
	}

	// Images and audio with unknown FileLength remain backwards-compatible when ?maxBytes= is set,
	// while post-download defense-in-depth STILL returns 413 when actual len(data) > maxBytes.
	unkImgRaw, _ := proto.Marshal(&waE2E.Message{
		ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")},
	})
	unkAudRaw, _ := proto.Marshal(&waE2E.Message{
		AudioMessage: &waE2E.AudioMessage{Mimetype: proto.String("audio/ogg")},
	})
	lyingVidRaw, _ := proto.Marshal(&waE2E.Message{
		VideoMessage: &waE2E.VideoMessage{
			Mimetype:   proto.String("video/mp4"),
			FileLength: proto.Uint64(512), // claims 512B, actual download returns 2048B
		},
	})
	st.PutMessage(Message{ChatJID: grp, ID: "unk_img", Sender: bob, TS: 103, Kind: "image", HasMedia: true, Raw: unkImgRaw}, true)
	st.PutMessage(Message{ChatJID: grp, ID: "unk_aud", Sender: bob, TS: 104, Kind: "audio", HasMedia: true, Raw: unkAudRaw}, true)
	st.PutMessage(Message{ChatJID: grp, ID: "lying_vid", Sender: bob, TS: 105, Kind: "video", HasMedia: true, Raw: lyingVidRaw}, true)

	if w := do(h, "GET", "/media/"+grp+"/unk_img?maxBytes=4096", tok, ""); w.Code != 200 {
		t.Fatalf("unknown-len image within cap got %d, want 200", w.Code)
	}
	if w := do(h, "GET", "/media/"+grp+"/unk_aud?maxBytes=4096", tok, ""); w.Code != 200 {
		t.Fatalf("unknown-len audio within cap got %d, want 200", w.Code)
	}
	if w := do(h, "GET", "/media/"+grp+"/unk_img?maxBytes=1024", tok, ""); w.Code != 413 {
		t.Fatalf("unknown-len image exceeding post-download cap got %d, want 413", w.Code)
	}
	if w := do(h, "GET", "/media/"+grp+"/lying_vid?maxBytes=1024", tok, ""); w.Code != 413 {
		t.Fatalf("lying-len video exceeding post-download cap got %d, want 413", w.Code)
	}
}

func TestPollVoteMonotonicOrderingTiesSubSecondAndMigration(t *testing.T) {
	// 1. Sub-second ordering, exact-tie conservatism, and zero SSE emission on stale replay.
	st, _, _, _ := setup(t, false)
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return base.Add(10 * time.Minute) }
	hub := NewHub()
	sub := hub.Subscribe()
	defer hub.Unsubscribe(sub)
	link := &Link{st: st, hub: hub, now: func() time.Time { return base.Add(10 * time.Minute) }}

	pollID := "POLL_ORDER_TIE"
	opts := []string{"Option A", "Option B"}
	hA := sha256.Sum256([]byte(opts[0]))
	if err := st.SavePoll(grp, pollID, "Ship?", opts, 1, base.Unix()); err != nil {
		t.Fatal(err)
	}

	// Vote A at ts=base+100 -> withdraw at ts=base+120 -> stale replay A at ts=base+110 (zero SSE).
	if err := link.applyPollVoteMeta(grp, pollID, alice, "Alice", false, [][]byte{hA[:]}, base.Unix()+100, (base.Unix()+100)*1000+100, "EV_1", true); err != nil {
		t.Fatal(err)
	}
	<-sub
	if err := link.applyPollVoteMeta(grp, pollID, alice, "Alice", false, [][]byte{}, base.Unix()+120, (base.Unix()+120)*1000+200, "EV_2", true); err != nil {
		t.Fatal(err)
	}
	<-sub
	if err := link.applyPollVoteMeta(grp, pollID, alice, "Alice", false, [][]byte{hA[:]}, base.Unix()+110, (base.Unix()+110)*1000+900, "EV_3", true); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-sub:
		t.Fatalf("stale replay unexpectedly published SSE event: %+v", ev)
	default:
	}
	votes, tally := st.PollVotes(grp, pollID)
	if len(tally) != 0 || len(votes) != 1 || len(votes[0].Selected) != 0 || votes[0].TS != base.Unix()+120 || votes[0].Rev != 2 {
		t.Fatalf("after stale replay got votes=%+v tally=%+v", votes, tally)
	}

	// Exact-tie conservative guard: same ts & tsMs CANNOT resurrect an empty withdrawal even with higher event_id.
	applied, err := st.SavePollVoteMeta(grp, pollID, alice, "Alice", []string{"Option A"}, base.Unix()+120, (base.Unix()+120)*1000+200, "EV_9")
	if err != nil || applied {
		t.Fatalf("exact-tie resurrection got applied=%v err=%v, want false/nil", applied, err)
	}

	// Sub-second newer tsMs in same second DOES apply, and earlier tsMs replay is ignored.
	applied, err = st.SavePollVoteMeta(grp, pollID, alice, "Alice", []string{"Option A"}, base.Unix()+120, (base.Unix()+120)*1000+500, "EV_4")
	if err != nil || !applied {
		t.Fatalf("newer tsMs re-vote got applied=%v err=%v, want true/nil", applied, err)
	}
	applied, err = st.SavePollVoteMeta(grp, pollID, alice, "Alice", []string{"Option B"}, base.Unix()+120, (base.Unix()+120)*1000+300, "EV_5")
	if err != nil || applied {
		t.Fatalf("older tsMs replay got applied=%v err=%v, want false/nil", applied, err)
	}

	// Exact timestamp tie between two non-empty votes: strictly newer event_id wins; older or empty event_id is ignored.
	applied, err = st.SavePollVoteMeta(grp, pollID, bob, "Bob", []string{"Option A"}, base.Unix()+200, 0, "EV_B1")
	if err != nil || !applied {
		t.Fatalf("bob vote A got applied=%v err=%v", applied, err)
	}
	applied, err = st.SavePollVoteMeta(grp, pollID, bob, "Bob", []string{"Option B"}, base.Unix()+200, 0, "EV_B2")
	if err != nil || !applied {
		t.Fatalf("bob vote B newer event_id got applied=%v err=%v", applied, err)
	}
	applied, err = st.SavePollVoteMeta(grp, pollID, bob, "Bob", []string{"Option A"}, base.Unix()+200, 0, "EV_B1")
	if err != nil || applied {
		t.Fatalf("bob older event_id tie got applied=%v err=%v, want false/nil", applied, err)
	}
	applied, err = st.SavePollVoteMeta(grp, pollID, bob, "Bob", []string{"Option A"}, base.Unix()+200, 0, "")
	if err != nil || applied {
		t.Fatalf("bob empty event_id tie got applied=%v err=%v, want false/nil", applied, err)
	}
	// Exact-tie withdrawal conservatively beats active non-empty vote.
	applied, err = st.SavePollVoteMeta(grp, pollID, bob, "Bob", []string{}, base.Unix()+200, 0, "")
	if err != nil || !applied {
		t.Fatalf("bob exact-tie withdrawal got applied=%v err=%v, want true/nil", applied, err)
	}

	// 2. Additive migration on an existing poll_votes table lacking ts_ms/event_id/rev.
	dbPath := filepath.Join(t.TempDir(), "legacy-polls.db")
	key := bytes.Repeat([]byte{7}, 32)
	stOld, err := OpenStore(dbPath, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stOld.db.Exec(`DROP TABLE poll_votes;
		CREATE TABLE poll_votes (
			chat TEXT NOT NULL,
			poll_id TEXT NOT NULL,
			voter TEXT NOT NULL,
			voter_name TEXT NOT NULL DEFAULT '',
			selected_enc BLOB,
			ts INTEGER NOT NULL,
			PRIMARY KEY (chat, poll_id, voter)
		);`); err != nil {
		t.Fatal(err)
	}
	if err := stOld.SavePoll(grp, "LEGACY_P1", "Legacy?", opts, 1, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := stOld.db.Exec(`INSERT INTO poll_votes (chat, poll_id, voter, voter_name, selected_enc, ts) VALUES (?,?,?,?,?,?)`,
		grp, "LEGACY_P1", alice, "Alice", stOld.seal([]byte(`[]`)), 120); err != nil {
		t.Fatal(err)
	}
	stOld.Close()

	stUp, err := OpenStore(dbPath, key)
	if err != nil {
		t.Fatalf("OpenStore migration on legacy poll_votes failed: %v", err)
	}
	defer stUp.Close()
	if err := stUp.SavePollVote(grp, "LEGACY_P1", alice, "Alice", []string{"Option A"}, 110); err != nil {
		t.Fatalf("stale vote after migration: %v", err)
	}
	upVotes, upTally := stUp.PollVotes(grp, "LEGACY_P1")
	if len(upTally) != 0 || len(upVotes) != 1 || len(upVotes[0].Selected) != 0 || upVotes[0].TS != 120 || upVotes[0].Rev != 1 {
		t.Fatalf("legacy migrated row mutated by stale replay: votes=%+v tally=%+v", upVotes, upTally)
	}
}

// 5d. Concurrent SQLite read/write stress test (zero SQLITE_BUSY).

func TestStoreConcurrentReadsAndWritesZeroBusy(t *testing.T) {
	st, _, _, _ := setup(t, false)
	st.UpsertChat(Chat{JID: grp, Name: "Concurrent", IsGroup: true})

	const writers = 4
	const readers = 4
	const perWorker = 80

	var wg sync.WaitGroup
	errCh := make(chan error, (writers+readers)*perWorker)

	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				id := fmt.Sprintf("w%d_m%03d", wid, i)
				if _, err := st.PutMessage(Message{
					ChatJID: grp, ID: id, Sender: bob, TS: int64(10000 + i), Kind: "text", Text: "concurrent msg " + id,
				}, true); err != nil {
					errCh <- fmt.Errorf("writer %d put %d: %w", wid, i, err)
					return
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(rid int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if _, err := st.MessagesBefore(grp, 0, "", 20); err != nil {
					errCh <- fmt.Errorf("reader %d messages %d: %w", rid, i, err)
					return
				}
				if _, err := st.Chats(50, 0, false); err != nil {
					errCh <- fmt.Errorf("reader %d chats %d: %w", rid, i, err)
					return
				}
				_ = st.Counts()
			}
		}(r)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SQLite failure: %v", err)
	}
	if got := st.Counts().Messages; got != writers*perWorker {
		t.Fatalf("stored messages = %d, want %d", got, writers*perWorker)
	}
}

func TestDisplayNameConcurrentSnapshotRaceFree(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	container, err := sqlstore.New(ctx, "sqlite", "file:"+filepath.Join(dir, "session.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	dev, err := container.GetFirstDevice(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cli := whatsmeow.NewClient(dev, waLog.Noop)
	link := &Link{cli: cli}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if got := link.DisplayName(alice, "Fallback"); got != "Fallback" {
					t.Errorf("DisplayName = %q, want Fallback", got)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestGroupInfoReadOnlyAndFenced(t *testing.T) {
	_, fl, h := setupAgent(t, false, grp) // read-only: works even with SendEnabled=false; agent token active on grp
	fl.groupInfo = map[string]GroupInfo{
		grp: {
			JID:              grp,
			Name:             "ZEST Sandbox",
			Topic:            "Sandbox group",
			TopicSetAt:       1797800000,
			ParticipantCount: 1,
			SelfOnly:         true,
			SelfIsAdmin:      true,
		},
	}
	doReq := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Main token succeeds on @g.us
	rec := doReq("/group/info?chat="+grp, tok)
	if rec.Code != 200 {
		t.Fatalf("main token GET /group/info = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	var got GroupInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.SelfOnly || got.ParticipantCount != 1 || got.Topic != "Sandbox group" {
		t.Fatalf("unexpected GroupInfo: %+v", got)
	}

	// Agent token refused (403)
	rec = doReq("/group/info?chat="+grp, atok)
	if rec.Code != 403 {
		t.Fatalf("agent token GET /group/info = %d, want 403", rec.Code)
	}

	// 1:1 chat refused (403)
	rec = doReq("/group/info?chat="+alice, tok)
	if rec.Code != 403 {
		t.Fatalf("1:1 chat GET /group/info = %d, want 403", rec.Code)
	}

	// Missing chat -> 400
	rec = doReq("/group/info", tok)
	if rec.Code != 400 {
		t.Fatalf("missing chat GET /group/info = %d, want 400", rec.Code)
	}
}

func TestGroupPollVoteSelfOnlyFencedAndSSE(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "messages.db"), bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Unix(1800000000, 0)
	st.now = func() time.Time { return now }
	hub := NewHub()
	fl := &fakeLink{
		status: LinkStatus{State: "connected", Connected: true, LoggedIn: true},
		groupInfo: map[string]GroupInfo{
			grp: {
				JID:              grp,
				Name:             "ZEST Sandbox",
				ParticipantCount: 1,
				SelfOnly:         true,
				SelfIsAdmin:      true,
			},
			grp2: {
				JID:              grp2,
				Name:             "Shared Group",
				ParticipantCount: 2,
				SelfOnly:         false,
				SelfIsAdmin:      true,
			},
		},
	}
	cfg := Config{Token: tok, AgentToken: atok, AgentChats: []string{grp}, SendEnabled: true}
	api := NewAPI(cfg, st, fl, hub)
	api.now = func() time.Time { return now }
	h := api.Handler()

	// Seed active poll & expired poll in grp, plus a poll in grp2 (shared)
	if err := st.SavePoll(grp, "POLL-OK", "Pick action", []string{"Open Promises", "Mute"}, 1, now.Unix()-60); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePoll(grp, "POLL-EXP", "Old poll", []string{"Yes", "No"}, 1, now.Unix()-int64((25*time.Hour).Seconds())); err != nil {
		t.Fatal(err)
	}
	if err := st.SavePoll(grp2, "POLL-SHARED", "Shared poll", []string{"Yes", "No"}, 1, now.Unix()-60); err != nil {
		t.Fatal(err)
	}

	postVote := func(token string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/group/poll/vote", bytes.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	sseCh := hub.Subscribe()
	defer hub.Unsubscribe(sseCh)

	// 1. Success on selfOnly=true, participantCount=1 group -> 200, persists vote, emits SSE poll_vote
	rec := postVote(tok, map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{"Open Promises"}})
	if rec.Code != 200 {
		t.Fatalf("selfOnly vote = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if len(fl.pollVotes) != 1 || fl.pollVotes[0] != grp+" POLL-OK | Open Promises" {
		t.Fatalf("unexpected VotePoll calls: %+v", fl.pollVotes)
	}
	select {
	case ev := <-sseCh:
		if ev.Type != "poll_vote" || ev.Chat != grp || ev.PollID != "POLL-OK" {
			t.Fatalf("unexpected SSE event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected SSE poll_vote event, got none")
	}
	// GET /chats/{jid}/polls/{id}/votes immediately reflects the cast vote
	vr := httptest.NewRequest("GET", "/chats/"+grp+"/polls/POLL-OK/votes", nil)
	vr.Header.Set("Authorization", "Bearer "+tok)
	vw := httptest.NewRecorder()
	h.ServeHTTP(vw, vr)
	if vw.Code != 200 {
		t.Fatalf("GET poll votes = %d (%s), want 200", vw.Code, vw.Body.String())
	}
	var gotVotes struct {
		Votes []PollVoteRecord `json:"votes"`
		Tally map[string]int   `json:"tally"`
	}
	if err := json.Unmarshal(vw.Body.Bytes(), &gotVotes); err != nil {
		t.Fatal(err)
	}
	if len(gotVotes.Votes) != 1 || gotVotes.Tally["Open Promises"] != 1 {
		t.Fatalf("expected persisted vote + tally=1, got %+v", gotVotes)
	}

	// 2. Refused on shared group (SelfOnly=false, ParticipantCount=2)
	rec = postVote(tok, map[string]any{"chat": grp2, "poll_id": "POLL-SHARED", "options": []string{"Yes"}})
	if rec.Code != 403 {
		t.Fatalf("shared group vote = %d (%s), want 403", rec.Code, rec.Body.String())
	}

	// 3. Refused when SelfOnly=true but ParticipantCount=2
	fl.mu.Lock()
	fl.groupInfo[grp2] = GroupInfo{JID: grp2, ParticipantCount: 2, SelfOnly: true}
	fl.mu.Unlock()
	rec = postVote(tok, map[string]any{"chat": grp2, "poll_id": "POLL-SHARED", "options": []string{"Yes"}})
	if rec.Code != 403 {
		t.Fatalf("participantCount=2 vote = %d (%s), want 403", rec.Code, rec.Body.String())
	}

	// 4. Refused when SelfOnly=false and ParticipantCount=1
	fl.mu.Lock()
	fl.groupInfo[grp2] = GroupInfo{JID: grp2, ParticipantCount: 1, SelfOnly: false}
	fl.mu.Unlock()
	rec = postVote(tok, map[string]any{"chat": grp2, "poll_id": "POLL-SHARED", "options": []string{"Yes"}})
	if rec.Code != 403 {
		t.Fatalf("selfOnly=false vote = %d (%s), want 403", rec.Code, rec.Body.String())
	}

	// 5. Fail-closed when GetGroupInfo errors
	fl.mu.Lock()
	fl.adminErr = errors.New("whatsapp down")
	fl.mu.Unlock()
	rec = postVote(tok, map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{"Mute"}})
	if rec.Code != 502 {
		t.Fatalf("GetGroupInfo error vote = %d (%s), want 502", rec.Code, rec.Body.String())
	}
	fl.mu.Lock()
	fl.adminErr = nil
	fl.mu.Unlock()

	// 6. Agent token refused (403)
	rec = postVote(atok, map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{"Mute"}})
	if rec.Code != 403 {
		t.Fatalf("agent token vote = %d, want 403", rec.Code)
	}

	// 7. 1:1 chat refused (403)
	rec = postVote(tok, map[string]any{"chat": alice, "poll_id": "POLL-OK", "options": []string{"Mute"}})
	if rec.Code != 403 {
		t.Fatalf("1:1 chat vote = %d, want 403", rec.Code)
	}

	// 8. Validation errors (400 / 404 / 409)
	for _, tc := range []struct {
		name string
		body map[string]any
		want int
	}{
		{"missing chat", map[string]any{"poll_id": "POLL-OK", "options": []string{"Mute"}}, 400},
		{"missing poll_id", map[string]any{"chat": grp, "options": []string{"Mute"}}, 400},
		{"empty options", map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{}}, 400},
		{"unknown option", map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{"Typo"}}, 400},
		{"too many options", map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{"Open Promises", "Mute"}}, 400},
	} {
		rec = postVote(tok, tc.body)
		if rec.Code != tc.want {
			t.Fatalf("%s = %d (%s), want %d", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	if rec = postVote(tok, map[string]any{"chat": grp, "poll_id": "NO-SUCH", "options": []string{"Mute"}}); rec.Code != 404 {
		t.Fatalf("unknown poll = %d (%s), want 404", rec.Code, rec.Body.String())
	}
	if rec = postVote(tok, map[string]any{"chat": grp, "poll_id": "POLL-EXP", "options": []string{"Yes"}}); rec.Code != 409 {
		t.Fatalf("expired poll = %d (%s), want 409", rec.Code, rec.Body.String())
	}

	// 9. SendEnabled=false refused (403)
	offAPI := NewAPI(Config{Token: tok, SendEnabled: false}, st, fl, hub)
	offRec := httptest.NewRecorder()
	b, _ := json.Marshal(map[string]any{"chat": grp, "poll_id": "POLL-OK", "options": []string{"Mute"}})
	offReq := httptest.NewRequest("POST", "/group/poll/vote", bytes.NewReader(b))
	offReq.Header.Set("Authorization", "Bearer "+tok)
	offAPI.Handler().ServeHTTP(offRec, offReq)
	if offRec.Code != 403 {
		t.Fatalf("SendEnabled=false vote = %d, want 403", offRec.Code)
	}

	// Confirm only the single permitted vote ever reached VotePoll.
	if len(fl.pollVotes) != 1 {
		t.Fatalf("expected exactly 1 VotePoll call, got %d: %+v", len(fl.pollVotes), fl.pollVotes)
	}
}
