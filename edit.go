package main

// POST /chats/{jid}/edit {"id": "<message id>", "text": "<the new words>"} (0.7): change the words of a message the
// agent token sent, the way a person edits one in WhatsApp. The chat shows "Edited" and nobody is notified a second
// time, so a "task set" line can become "task done" in place instead of a second message.
//
// The rules, whichever token calls:
//   - only a message the agent token sent to this chat (the send ledger says so, not the words): a message the owner typed
//     is never edited here, and neither is anyone else's;
//   - only text (not an image's caption, not a poll), and only inside WhatsApp's own edit window: editWindow from the
//     send. After it WhatsApp drops the edit on the reader's phone, so the gateway answers 409 edit_window_closed and the
//     caller posts a follow-up that quotes the message instead;
//   - the new words keep the label the message wears (the gateway puts it back on; a caller never types one);
//   - the agent token's new words pass what the message they replace passed: the pause, the server-side scan, and the
//     length rules of its kind (a reply: 700 characters; a proactive card: 500 characters, 6 lines, no jargon);
//   - it keeps the human pace and is one ledger row of kind "edit", which the breaker never counts as words.
//
// The same words again answer 200 {"unchanged": true}: a retry is safe. The chat id is never named in an error or a log line.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// editWindow is how long after a send its words may still be changed. WhatsApp's own apps offer "Edit" for 15 minutes
// (whatsmeow's EditWindow is 20, the outer bound a server accepts); the gateway keeps to what a reader's phone honours.
const editWindow = 15 * time.Minute

var errNotText = errors.New("only a text message can be edited")

func init() {
	if editWindow > whatsmeow.EditWindow {
		panic("editWindow is longer than WhatsApp accepts")
	}
}

func (a *API) edit(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SendEnabled {
		writeJSON(w, 403, map[string]string{"error": ErrSendDisabled.Error()})
		return
	}
	agent := roleOf(r) == roleAgent
	var body struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.ID == "" || len(body.ID) > 128 {
		writeJSON(w, 400, map[string]string{"error": "body must be JSON: {\"id\", \"text\"}"})
		return
	}
	jid := jidParam(r)
	refuse := func(code int, word, msg string, kv ...any) {
		out := map[string]any{"code": word, "error": msg}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		writeJSON(w, code, out)
	}
	kind, agentMsg := a.st.AgentSend(jid, body.ID)
	ownerMsg := !agent && !agentMsg && a.st.OwnerSend(jid, body.ID)
	m, found := a.st.Own(jid, body.ID)
	if (!agentMsg && !ownerMsg) || !found {
		refuse(404, "not_agent_message", "no message the assistant sent to this chat has that id")
		return
	}
	if m.Kind != "text" {
		refuse(409, "not_text", errNotText.Error())
		return
	}
	now := a.clock()
	if age := now.Sub(time.Unix(m.TS, 0)); age > editWindow {
		refuse(409, "edit_window_closed", "WhatsApp changes a message's words only for a short while after it is sent: post a follow-up instead",
			"windowMin", int(editWindow.Minutes()), "ageSec", int(age.Seconds()))
		return
	}
	pol := a.policy.For(jid)
	var shown string
	if ownerMsg {
		// Owner token editing an owner-API-sent message (e.g. a self-chat draft): keep it unlabelled, just like send.go.
		shown = body.Text
		if strings.TrimSpace(shown) == "" {
			writeJSON(w, 400, map[string]string{"error": "text required"})
			return
		}
	} else {
		bare := pol.stripPrefixes(body.Text)
		if strings.TrimSpace(bare) == "" {
			writeJSON(w, 400, map[string]string{"error": "text required"})
			return
		}
		if agent {
			if err := a.rules.Ready(); err != nil {
				refuse(503, "rules_unavailable", "safety rules file is missing or invalid; refusing to send")
				return
			}
			if a.st.Paused(jid) {
				refuse(423, "chat_paused", "the agent is paused in this chat until the owner lifts it")
				return
			}
			if f := agentFaultsWithRules(bare, pol, a.cfg, a.rules.Current()); len(f) > 0 {
				refuse(422, "unclean", "the server-side scan refused this ("+strings.Join(f, ", ")+")", "found", f)
				return
			}
			n := utf8.RuneCountInString(bare)
			maxRunes, maxLines := proactiveLimits(pol)
			switch {
			case kind == string(KindReply) && n > replyMaxRunes:
				refuse(422, "reply_too_long", "publish a Brief page; send a 2-line summary and the link", "limit", replyMaxRunes, "runes", n)
				return
			case kind == string(KindReply):
			case n > maxRunes:
				refuse(422, "too_long", fmt.Sprintf("proactive: one short card and a link (at most %d characters)", maxRunes),
					"limit", maxRunes, "runes", n)
				return
			case nonEmptyLines(bare) > maxLines:
				refuse(422, "too_many_lines", fmt.Sprintf("proactive: at most %d lines", maxLines), "limit", maxLines, "lines", nonEmptyLines(bare))
				return
			case !skipJargon(pol):
				if c := jargonClass(stripCleanURLs(bare, pol.Hosts)); c != "" {
					refuse(422, "jargon", "say it the way the client would", "class", c)
					return
				}
			}
		}
		shown = pol.wornLabel(m.Text) + bare
	}
	if len(shown) > sendMaxChars {
		writeJSON(w, 400, map[string]string{"error": "text required (max 4000 chars)"})
		return
	}
	if shown == m.Text {
		writeJSON(w, 200, map[string]any{"id": body.ID, "unchanged": true})
		return
	}
	if !a.waitConnected(r.Context().Done()) {
		writeJSON(w, 503, map[string]any{"error": ErrLinkDown.Error(), "retryAfterMs": linkDownRetry.Milliseconds()})
		return
	}
	sendMu.Lock()
	defer sendMu.Unlock()
	_, last := a.st.SendsSince(time.Now().Add(-time.Hour))
	if wait := time.Until(time.Unix(last, 0).Add(sendMinGap)); wait > 0 {
		writeJSON(w, 429, map[string]any{"error": "too fast", "retryAfterMs": wait.Milliseconds()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	err := a.link.Edit(ctx, jid, body.ID, shown)
	if errors.Is(err, ErrLinkDown) { // nothing left this machine: no ledger row, so the retry is not held back
		sendStatus(w, err)
		return
	}
	a.st.LogSendKind(jid, body.ID, err == nil, agent, "", "edit", "")
	switch {
	case errors.Is(err, errNotText):
		refuse(409, "not_text", errNotText.Error())
		return
	case err != nil:
		sendStatus(w, err)
		return
	}
	a.st.EditMessage(jid, body.ID, shown)
	a.hub.Publish(Event{Type: "chat", Chat: jid})
	writeJSON(w, 200, map[string]any{"id": body.ID, "edited": true})
}

// Edit replaces the words of one of this account's own text messages. A reply keeps the bubble it quotes: the message
// is rebuilt from the stored one with only its text changed.
func (l *Link) Edit(ctx context.Context, chat, id, text string) error {
	if !l.cfg.SendEnabled {
		return ErrSendDisabled
	}
	j, err := types.ParseJID(chat)
	if err != nil {
		return err
	}
	old := &waE2E.Message{}
	if raw := l.st.Raw(chat, id); len(raw) == 0 || proto.Unmarshal(raw, old) != nil {
		return errNotText
	}
	var next *waE2E.Message
	switch {
	case old.GetExtendedTextMessage() != nil:
		x := proto.Clone(old.GetExtendedTextMessage()).(*waE2E.ExtendedTextMessage)
		x.Text = proto.String(text)
		next = &waE2E.Message{ExtendedTextMessage: x}
	case old.GetConversation() != "":
		next = &waE2E.Message{Conversation: proto.String(text)}
	default:
		return errNotText
	}
	if _, err := l.cli.SendMessage(ctx, j, l.cli.BuildEdit(j, types.MessageID(id), next)); err != nil {
		return linkDown(err)
	}
	if raw, err := proto.Marshal(next); err == nil {
		l.st.SetRaw(chat, id, raw) // a later quote of this message shows the new words
	}
	return nil
}
