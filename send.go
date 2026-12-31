package main

// POST /chats/{jid}/send, in three steps: parse and check the body, gate it (agent token only: gate.go, scan.go), then
// dispatch it (the breaker, the human pace, the link, the ledger). dispatch is shared with the quiet-hours outbox
// (outbox.go), so a queued message leaves through exactly the same checks as a live one.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
)

const sendMaxMentions = 20

type dispatchIn struct {
	Chat     string
	Bare     string // the words, with no label (the gateway labels an agent's)
	Key      string
	Kind     Kind
	Agent    bool
	Voice    Voice // which of the chat's labels an agent send wears (policy.go); "" is the assistant's
	Img      *OutImage
	Reply    *Quote
	ReplyTo  string
	Mentions []string
	Now      time.Time
}

func validateMentions(chat string, raw []string) ([]string, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	if !isGroupJID(chat) {
		return nil, "mentions are only supported in group chats"
	}
	if len(raw) > sendMaxMentions {
		return nil, fmt.Sprintf("too many mentions (max %d)", sendMaxMentions)
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, mj := range raw {
		pj, err := types.ParseJID(strings.TrimSpace(mj))
		if err != nil || pj.User == "" || (pj.Server != types.DefaultUserServer && pj.Server != types.HiddenUserServer) {
			return nil, "mentions: invalid WhatsApp user id"
		}
		norm := pj.ToNonAD().String()
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out, ""
}

type dispatchOut struct {
	Code  int
	ID    string
	Body  map[string]any
	Retry time.Duration // with a 429 that waiting fixes
	Err   string
}

func fail(code int, msg string, kv ...any) dispatchOut {
	b := map[string]any{"error": msg}
	var retry time.Duration
	for i := 0; i+1 < len(kv); i += 2 {
		b[kv[i].(string)] = kv[i+1]
		if kv[i] == "retryAfterMs" {
			retry = time.Duration(kv[i+1].(int64)) * time.Millisecond
		}
	}
	return dispatchOut{Code: code, Body: b, Retry: retry, Err: msg}
}

// dispatch makes one send: wait for the link, take the send lock, answer a repeated key with the first send's id, hold
// an agent to the breaker, keep the human pace, send, and write the ledger row (never the words).
func (a *API) dispatch(ctx context.Context, in dispatchIn) dispatchOut {
	if in.Agent && !isGroupJID(in.Chat) && !(in.Kind == KindOnboarding && a.isOnboardingChat(in.Chat)) { // the outbox reaches here without the route gate: the same wall again
		return fail(403, errPersonalChat["error"], "code", "personal_chat")
	}
	if !a.waitConnected(ctx.Done()) {
		return fail(503, ErrLinkDown.Error(), "retryAfterMs", linkDownRetry.Milliseconds())
	}
	sendMu.Lock()
	defer sendMu.Unlock()
	now := time.Now()
	if id, ok := a.st.SentWithKey(in.Chat, in.Key, now.Add(-keyKeepFor)); ok {
		return dispatchOut{Code: 200, ID: id, Body: map[string]any{"id": id, "deduped": true}}
	}
	var fp, kind string
	text := in.Bare
	if in.Agent {
		var imgBytes []byte
		if in.Img != nil {
			imgBytes = in.Img.Data
		}
		fp = fingerprint(in.Chat, in.Bare, imgBytes)
		kind = string(in.Kind)
		if kind == "" {
			kind = string(KindProactive)
		}
		if trip := a.agentBreaker(in.Chat, fp, kind, now); trip != nil {
			out := map[string]any{"error": trip.reason, "code": "breaker", "rule": trip.rule}
			if trip.retry > 0 {
				out["retryAfterMs"] = trip.retry.Milliseconds()
			}
			if trip.dupOf != "" {
				out["duplicateOf"] = trip.dupOf
			}
			return dispatchOut{Code: trip.code, Body: out, Retry: trip.retry, Err: trip.reason}
		}
		first, _ := a.st.AgentSentToChat(in.Chat, time.Unix(0, 0))
		text = a.policy.For(in.Chat).labelFor(in.Bare, first == 0, in.Voice)
		if in.Img != nil {
			text = strings.TrimRight(text, " ") // an image with no caption still says who sent it
		}
	}
	hour, last := a.st.SendsSince(now.Add(-time.Hour))
	day, _ := a.st.SendsSince(now.Add(-24 * time.Hour))
	if wait := time.Until(time.Unix(last, 0).Add(sendMinGap)); wait > 0 {
		return fail(429, "too fast", "retryAfterMs", wait.Milliseconds())
	}
	if hour >= sendPerHour || day >= sendPerDay {
		return fail(429, "send ceiling reached")
	}
	var id string
	var err error
	if in.Img != nil {
		c, cancel := context.WithTimeout(ctx, 60*time.Second) // the upload comes first
		defer cancel()
		id, err = a.link.SendImage(c, in.Chat, *in.Img, text, in.Reply, in.Mentions)
	} else {
		c, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		id, err = a.link.Send(c, in.Chat, text, in.Reply, in.Mentions)
	}
	if errors.Is(err, ErrLinkDown) { // nothing left this machine: no ledger row, so the retry is not held back
		return fail(503, err.Error(), "retryAfterMs", linkDownRetry.Milliseconds())
	}
	if errors.Is(err, ErrBadQuote) {
		return fail(422, err.Error(), "code", "bad_quote")
	}
	a.st.LogSendKind(in.Chat, id, err == nil, in.Agent, in.Key, kind, fp)
	if err != nil {
		code := 502
		if errors.Is(err, ErrSendDisabled) {
			code = 403
		}
		return fail(code, err.Error())
	}
	if in.Agent {
		a.recent.remember(fp, id, now)
	}
	return dispatchOut{Code: 200, ID: id, Body: map[string]any{"id": id}}
}

func writeDispatch(w http.ResponseWriter, d dispatchOut) { writeJSON(w, d.Code, d.Body) }

// send posts one message: {"text"} or {"image": base64 PNG/JPEG, "caption"}, with "kind" ("proactive" or "reply"), "key"
// and "replyTo" for the agent token. The agent token's words are gated, scanned and labelled by the gateway; the API
// token's go out as the owner's, unlabelled and ungated, as before. "voice" ("card" or "bot", 0.7) picks which of the chat's
// two labels an agent send wears: a reply is the bot's unless it says otherwise, anything else the assistant's.
func (a *API) send(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SendEnabled {
		writeJSON(w, 403, map[string]string{"error": ErrSendDisabled.Error()})
		return
	}
	agent := roleOf(r) == roleAgent
	var body struct {
		Text      string   `json:"text"`
		Image     string   `json:"image"`
		Caption   string   `json:"caption"`
		ReplyTo   string   `json:"replyTo"`            // a message id in this chat: the send quotes it (a reply names the client's message)
		ReplyChat string   `json:"replyChat"`          // the chat that message is in; it can only be this chat
		Mentions  []string `json:"mentions,omitempty"` // group chats only: WhatsApp user JIDs to mention (max 20)
		Key       string   `json:"key"`                // idempotency key: a retry with the same key returns the first send's id
		Kind      string   `json:"kind"`               // agent token: "proactive" (default) or "reply"
		Voice     string   `json:"voice"`              // agent token: "card" or "bot": the label it wears (default: bot for a reply, card otherwise)
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, sendBodyMax)).Decode(&body); err != nil {
		code, msg := 400, "body must be JSON: {\"text\"} or {\"image\", \"caption\"}"
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			code, msg = 413, errImageLarge.Error()
		}
		writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	jid := jidParam(r)
	pol := a.policy.For(jid)
	voice, ok := voiceOf(body.Voice, Kind(body.Kind))
	if !ok {
		writeJSON(w, 400, map[string]string{"code": "bad_voice", "error": `voice is "card" or "bot"`})
		return
	}
	var img *OutImage
	bare := body.Text
	if body.Image != "" {
		if body.Text != "" {
			writeJSON(w, 400, map[string]string{"error": "send text or an image with a caption, not both"})
			return
		}
		raw, err := base64.StdEncoding.DecodeString(body.Image)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": "image must be base64 (standard alphabet)"})
			return
		}
		checked, err := checkImage(raw)
		if err != nil {
			code := 415
			if errors.Is(err, errImageLarge) || errors.Is(err, errImagePix) {
				code = 413
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		img, bare = &checked, body.Caption
		if agent {
			bare = pol.stripPrefixes(bare)
		}
		shown := bare
		if agent {
			shown = strings.TrimRight(pol.labelFor(bare, true, voice), " ")
		}
		if utf8.RuneCountInString(shown) > imageCaptionMax {
			writeJSON(w, 400, map[string]string{"error": fmt.Sprintf("caption too long (max %d characters)", imageCaptionMax)})
			return
		}
	} else {
		if agent {
			bare = pol.stripPrefixes(bare) // the label alone is not a message
		}
		shown := bare
		if agent {
			shown = pol.labelFor(bare, true, voice)
		}
		if strings.TrimSpace(bare) == "" || len(shown) > sendMaxChars {
			writeJSON(w, 400, map[string]string{"error": "text required (max 4000 chars)"})
			return
		}
	}
	if _, ok := a.st.Chat(jid); !ok {
		writeJSON(w, 404, map[string]string{"error": "unknown chat: sends go only to chats he already has"})
		return
	}
	if !sendKeyOK(body.Key) {
		writeJSON(w, 400, map[string]string{"error": "key: at most 80 letters, digits, - _ . or :"})
		return
	}
	mentions, mentionErr := validateMentions(jid, body.Mentions)
	if mentionErr != "" {
		writeJSON(w, 400, map[string]string{"error": mentionErr})
		return
	}
	var reply *Quote
	if body.ReplyTo != "" {
		q, ok := a.st.QuoteOf(jid, body.ReplyTo)
		if !ok && !(agent && body.Kind == string(KindReply)) { // a reply with a bad id is a gate refusal (403), not a 404
			writeJSON(w, 404, map[string]string{"error": "replyTo: no such message in this chat"})
			return
		}
		if ok {
			reply = &q
		}
	}
	if agent {
		kind := Kind(body.Kind)
		if !isGroupJID(jid) && kind != KindOnboarding {
			writeJSON(w, 403, errPersonalChat)
			return
		}
		if kind == KindOnboarding {
			if !a.isOnboardingChat(jid) {
				writeJSON(w, 403, map[string]string{"code": "onboarding_not_allowed", "error": "onboarding sends go only to chats in WA_AGENT_ONBOARDING_CHATS"})
				return
			}
			if body.Image != "" || body.ReplyTo != "" || len(body.Mentions) > 0 {
				writeJSON(w, 400, map[string]string{"code": "onboarding_text_only", "error": "onboarding sends are labelled text only (no image, reply or mentions)"})
				return
			}
		}
	}
	in := dispatchIn{Chat: jid, Bare: bare, Key: body.Key, Agent: agent, Voice: voice, Img: img, Reply: reply, ReplyTo: body.ReplyTo, Mentions: mentions, Now: a.clock()}
	if agent {
		in.Kind = Kind(body.Kind)
		var imgBytes []byte
		if img != nil {
			imgBytes = img.Data
		}
		gin := GateIn{Kind: in.Kind, Chat: jid, Bare: bare, Image: imgBytes, Key: body.Key, ReplyTo: body.ReplyTo, ReplyChat: body.ReplyChat, Now: in.Now}
		if out := a.gateAgent(gin, pol); out != nil {
			if out.HTTP == 202 {
				a.queue(w, gin, body.Image, voice, mentions, out)
				return
			}
			writeJSON(w, out.HTTP, out.body())
			return
		}
		if in.Kind == "" {
			in.Kind = KindProactive
		}
	}
	writeDispatch(w, a.dispatch(r.Context(), in))
}

// queue seals a proactive message into the outbox (202), or answers 200 deduped when its key is already queued.
func (a *API) queue(w http.ResponseWriter, g GateIn, imageB64 string, voice Voice, mentions []string, out *gateOut) {
	b := outBody{ReplyTo: g.ReplyTo, Mentions: mentions}
	if voice == VoiceBot {
		b.Voice = string(voice) // kept with the words, so the morning send wears the label it was written for
	}
	if imageB64 != "" {
		b.Caption, b.Image = g.Bare, imageB64
	} else {
		b.Text = g.Bare
	}
	qid, dup, err := a.st.OutboxPut(g.Chat, g.Key, string(KindProactive), fingerprint(g.Chat, g.Bare, g.Image), b, g.Now, out.NotBefore)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "outbox: " + err.Error()})
		return
	}
	if dup {
		writeJSON(w, 200, map[string]any{"qid": qid, "deduped": true, "code": "deduped"})
		return
	}
	writeJSON(w, 202, out.bodyWith(map[string]any{"qid": qid}))
}

func (o *gateOut) bodyWith(extra map[string]any) map[string]any {
	b := o.body()
	for k, v := range extra {
		b[k] = v
	}
	return b
}

// pause and unpause: the owner's switch for a chat's agent (API token only). A client's "stop the bot" sets it; only this lifts it.
func (a *API) pause(w http.ResponseWriter, r *http.Request) {
	jid := jidParam(r)
	if _, ok := a.st.Chat(jid); !ok {
		writeJSON(w, 404, map[string]string{"error": "unknown chat"})
		return
	}
	a.st.Pause(jid, "paused by owner")
	writeJSON(w, 200, map[string]any{"paused": true})
}

func (a *API) unpause(w http.ResponseWriter, r *http.Request) {
	jid := jidParam(r)
	was := a.st.Paused(jid)
	a.st.Unpause(jid)
	writeJSON(w, 200, map[string]any{"paused": false, "was": was})
}

// reopen is the owner's switch for an agent chat the breaker holds (API token only, never the agent's): the unanswered
// run and the day's count start again from now. It takes a reason and works once per chat in 24 hours, so an agent that
// loops cannot use it as a way round; the burst and duplicate rules are untouched. One ledger row per reopen (when and
// why), shown as reopenedAt in /health. A chat a client paused ("stop the bot") is not lifted by this: that is unpause.
func (a *API) reopen(w http.ResponseWriter, r *http.Request) {
	jid := jidParam(r)
	if !slices.Contains(a.cfg.AgentChats, jid) {
		writeJSON(w, 404, map[string]string{"error": "not an agent chat"})
		return
	}
	var body struct {
		Why string `json:"why"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	why := strings.Join(strings.Fields(body.Why), " ")
	if n := utf8.RuneCountInString(why); n < reopenWhyMin || n > reopenWhyMax {
		writeJSON(w, 400, map[string]string{"error": fmt.Sprintf(
			"\"why\" is required: one line saying why this chat should hear from the assistant again (%d to %d characters)", reopenWhyMin, reopenWhyMax)})
		return
	}
	now := a.clock()
	was := a.chatState(jid, now)
	if !a.st.Reopen(jid, why, now, reopenEvery) { // one statement checks and records, so two at once cannot both pass
		last, _ := a.st.LastReopen(jid, now.Add(-reopenEvery))
		wait := max(time.Unix(last, 0).Add(reopenEvery).Sub(now), time.Minute)
		writeJSON(w, 429, map[string]any{"code": "reopen_limit", "retryAfterMs": wait.Milliseconds(),
			"error": "this chat was already reopened in the last 24 hours; one reopen a day"})
		return
	}
	writeJSON(w, 200, map[string]any{"reopened": true, "at": now.Unix(), "paused": was.Paused,
		"was": map[string]any{"held": was.Held, "heldBy": was.HeldBy, "unanswered": was.Unanswered, "day": was.Day}})
}

func (a *API) outboxStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.st.OutboxStats(a.clock()))
}

// outboxCancel transitions a queued outbox item to terminal state 'cancelled' (API token only), preserving the audit row.
func (a *API) outboxCancel(w http.ResponseWriter, r *http.Request) {
	qid := strings.TrimSpace(r.PathValue("qid"))
	if qid == "" {
		writeJSON(w, 400, map[string]string{"error": "outbox id required"})
		return
	}
	state, cancelled, found, err := a.st.OutboxCancel(qid)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "outbox: " + err.Error()})
		return
	}
	if !found {
		writeJSON(w, 404, map[string]string{"code": "not_found", "error": "outbox item not found"})
		return
	}
	if !cancelled {
		writeJSON(w, 409, map[string]any{"code": "not_cancellable", "error": "outbox item cannot be cancelled in state " + state, "id": qid, "state": state})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "id": qid, "state": state})
}
