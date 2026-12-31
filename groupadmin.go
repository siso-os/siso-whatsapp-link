package main

// Group admin (0.6): three calls only the owner's main token may make, and only against a group (an @g.us id). The agent
// token never reaches them (the route's scope is agentNone, so the gate answers 403 before the handler runs) and a 1:1
// chat never does either: nothing here can rename, re-describe or delete anything in a person's private chat.
//
//	POST /group/name    {"chat": "<id>@g.us", "name": "…"}                               SetGroupName
//	POST /group/topic   {"chat": "<id>@g.us", "topic": "…"}                              SetGroupTopic ("" clears it)
//	POST /group/revoke  {"chat": "<id>@g.us", "message_id": "…", "sender": "<jid>"?}     BuildRevoke + SendMessage
//
// 400 on a missing or empty required field, 403 when the caller is not the main token or the chat is not a group,
// 503 while the link is down. The chat id is never named in an error body or a log line.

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
	"go.mau.fi/whatsmeow/types"
)

const (
	groupNameMax  = 100
	groupTopicMax = 2048
)

var (
	errGroupOnly     = map[string]string{"error": "forbidden: group admin works only on a group (an @g.us chat), never on a 1:1 chat"}
	errMainOnly      = map[string]string{"error": "forbidden: group admin needs the main token"}
	errSelfOnlyGroup = map[string]string{"error": "forbidden: poll vote is permitted only in a self-only group (participantCount == 1)"}
	errGroupAdmin    = map[string]string{"error": "group admin failed on WhatsApp (is this account an admin of the group?)"}
)

// groupAdminBody reads the JSON body and checks the chat. It writes the refusal itself and returns ok=false.
func (a *API) groupAdminBody(w http.ResponseWriter, r *http.Request, into any) (chat string, ok bool) {
	if roleOf(r) != roleMain { // defence in depth: the route scope already refuses the agent token
		writeJSON(w, 403, errMainOnly)
		return "", false
	}
	raw := map[string]json.RawMessage{}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&raw); err != nil {
		writeJSON(w, 400, map[string]string{"error": "body must be JSON"})
		return "", false
	}
	str := func(k string) string {
		var s string
		json.Unmarshal(raw[k], &s)
		return strings.TrimSpace(s)
	}
	chat = str("chat")
	if chat == "" {
		writeJSON(w, 400, map[string]string{"error": "\"chat\" is required"})
		return "", false
	}
	if !strings.HasSuffix(chat, "@g.us") {
		writeJSON(w, 403, errGroupOnly)
		return "", false
	}
	if jid, err := types.ParseJID(chat); err != nil || jid.Server != types.GroupServer || jid.User == "" {
		writeJSON(w, 403, errGroupOnly)
		return "", false
	}
	if !a.cfg.SendEnabled {
		writeJSON(w, 403, map[string]string{"error": ErrSendDisabled.Error()})
		return "", false
	}
	switch v := into.(type) {
	case *groupFields:
		v.name, v.topic, v.topicSet = str("name"), "", false
		if _, set := raw["topic"]; set {
			v.topicSet = true
			var t string
			json.Unmarshal(raw["topic"], &t)
			v.topic = strings.TrimSpace(t)
		}
		v.messageID, v.sender = str("message_id"), str("sender")
	}
	return chat, true
}

type groupFields struct {
	name, topic, messageID, sender string
	topicSet                       bool
}

func (a *API) groupDone(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		writeJSON(w, 200, map[string]any{"ok": true})
	case errors.Is(err, ErrLinkDown):
		sendStatus(w, err)
	case errors.Is(err, ErrSendDisabled):
		sendStatus(w, err)
	default:
		writeJSON(w, 502, errGroupAdmin)
	}
}

func (a *API) groupInfo(w http.ResponseWriter, r *http.Request) {
	if roleOf(r) != roleMain { // defence in depth: the route scope already refuses the agent token
		writeJSON(w, 403, errMainOnly)
		return
	}
	chat := strings.TrimSpace(r.URL.Query().Get("chat"))
	if chat == "" {
		writeJSON(w, 400, map[string]string{"error": "\"chat\" is required"})
		return
	}
	if !strings.HasSuffix(chat, "@g.us") {
		writeJSON(w, 403, errGroupOnly)
		return
	}
	if jid, err := types.ParseJID(chat); err != nil || jid.Server != types.GroupServer || jid.User == "" {
		writeJSON(w, 403, errGroupOnly)
		return
	}
	if !a.waitConnected(r.Context().Done()) {
		writeJSON(w, 503, map[string]any{"error": ErrLinkDown.Error(), "retryAfterMs": linkDownRetry.Milliseconds()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	info, err := a.link.GetGroupInfo(ctx, chat)
	switch {
	case err == nil:
		writeJSON(w, 200, info)
	case errors.Is(err, ErrLinkDown):
		sendStatus(w, err)
	default:
		writeJSON(w, 502, map[string]string{"error": "group info fetch failed on WhatsApp"})
	}
}

func (a *API) groupName(w http.ResponseWriter, r *http.Request) {
	var f groupFields
	chat, ok := a.groupAdminBody(w, r, &f)
	if !ok {
		return
	}
	if f.name == "" || utf8.RuneCountInString(f.name) > groupNameMax {
		writeJSON(w, 400, map[string]string{"error": "\"name\" is required, at most 100 characters"})
		return
	}
	a.groupCall(w, r, func(ctx context.Context) error { return a.link.SetGroupName(ctx, chat, f.name) })
}

func (a *API) groupTopic(w http.ResponseWriter, r *http.Request) {
	var f groupFields
	chat, ok := a.groupAdminBody(w, r, &f)
	if !ok {
		return
	}
	if !f.topicSet || f.topic == "" || utf8.RuneCountInString(f.topic) > groupTopicMax {
		writeJSON(w, 400, map[string]string{"error": "\"topic\" is required (not empty), at most 2048 characters"})
		return
	}
	a.groupCall(w, r, func(ctx context.Context) error { return a.link.SetGroupTopic(ctx, chat, f.topic) })
}

func (a *API) groupRevoke(w http.ResponseWriter, r *http.Request) {
	var f groupFields
	chat, ok := a.groupAdminBody(w, r, &f)
	if !ok {
		return
	}
	if f.messageID == "" || len(f.messageID) > 128 {
		writeJSON(w, 400, map[string]string{"error": "\"message_id\" is required"})
		return
	}
	sender := f.sender
	if sender != "" {
		if sj, err := types.ParseJID(sender); err != nil || sj.User == "" || (sj.Server != types.DefaultUserServer && sj.Server != types.HiddenUserServer) {
			writeJSON(w, 400, map[string]string{"error": "\"sender\" is not a WhatsApp id"})
			return
		}
	} else if q, found := a.st.QuoteOf(chat, f.messageID); found && !q.FromMe {
		sender = q.Sender // someone else's message: an admin deletes it for everyone by naming its author
	}
	a.groupCall(w, r, func(ctx context.Context) error {
		err := a.link.Revoke(ctx, chat, f.messageID, sender)
		if err == nil {
			// WhatsApp does not echo our own revoke back, so the store is told here: the message reads as deleted (its
			// words go) and its ledger row stops counting as standing for the unanswered and per-day rules.
			a.st.DeleteMessage(chat, f.messageID)
			a.st.MarkRevoked(chat, f.messageID)
		}
		return err
	})
}

// groupCall waits for the link, keeps to the human send pace (a revoke is a message on the wire) and runs one call.
func (a *API) groupCall(w http.ResponseWriter, r *http.Request, call func(context.Context) error) {
	if !a.waitConnected(r.Context().Done()) {
		writeJSON(w, 503, map[string]any{"error": ErrLinkDown.Error(), "retryAfterMs": linkDownRetry.Milliseconds()})
		return
	}
	sendMu.Lock()
	defer sendMu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	a.groupDone(w, call(ctx))
}

// ---- the link ------------------------------------------------------------------------------------------------------

func (l *Link) SetGroupName(ctx context.Context, chat, name string) error {
	if !l.cfg.SendEnabled {
		return ErrSendDisabled
	}
	j, err := types.ParseJID(chat)
	if err != nil {
		return err
	}
	return linkDown(l.cli.SetGroupName(ctx, j, name))
}

func (l *Link) SetGroupTopic(ctx context.Context, chat, topic string) error {
	if !l.cfg.SendEnabled {
		return ErrSendDisabled
	}
	j, err := types.ParseJID(chat)
	if err != nil {
		return err
	}
	return linkDown(l.cli.SetGroupTopic(ctx, j, "", "", topic))
}

func (l *Link) GetGroupInfo(ctx context.Context, chat string) (GroupInfo, error) {
	j, err := types.ParseJID(chat)
	if err != nil {
		return GroupInfo{}, err
	}
	info, err := l.cli.GetGroupInfo(ctx, j)
	if err != nil {
		return GroupInfo{}, linkDown(err)
	}
	var ownPN, ownLID types.JID
	if l.cli != nil && l.cli.Store != nil {
		if l.cli.Store.ID != nil {
			ownPN = l.cli.Store.ID.ToNonAD()
		}
		if !l.cli.Store.LID.IsEmpty() {
			ownLID = l.cli.Store.LID.ToNonAD()
		}
	}
	isSelf := func(p types.GroupParticipant) bool {
		if ownPN.IsEmpty() && ownLID.IsEmpty() {
			return false
		}
		match := func(c types.JID) bool {
			if c.IsEmpty() {
				return false
			}
			cn := c.ToNonAD()
			return (!ownPN.IsEmpty() && cn == ownPN) || (!ownLID.IsEmpty() && cn == ownLID)
		}
		if match(p.JID) || match(p.PhoneNumber) || match(p.LID) {
			return true
		}
		if p.JID.Server == types.HiddenUserServer && !ownPN.IsEmpty() && l.cli != nil && l.cli.Store != nil && l.cli.Store.LIDs != nil {
			if pn, err := l.cli.Store.LIDs.GetPNForLID(ctx, p.JID.ToNonAD()); err == nil && !pn.IsEmpty() && pn.ToNonAD() == ownPN {
				return true
			}
		}
		return false
	}
	selfMatches := 0
	selfAdmin := false
	for _, p := range info.Participants {
		if isSelf(p) {
			selfMatches++
			if p.IsAdmin || p.IsSuperAdmin {
				selfAdmin = true
			}
		}
	}
	out := GroupInfo{
		JID:              info.JID.String(),
		Name:             info.Name,
		Topic:            info.Topic,
		ParticipantCount: len(info.Participants),
		SelfOnly:         len(info.Participants) > 0 && selfMatches == len(info.Participants),
		SelfIsAdmin:      selfAdmin,
	}
	if !info.TopicSetAt.IsZero() {
		out.TopicSetAt = info.TopicSetAt.Unix()
	}
	return out, nil
}

// Revoke deletes a message for everyone. sender "" is our own message; an admin naming another member's id deletes theirs.
func (l *Link) Revoke(ctx context.Context, chat, id, sender string) error {
	if !l.cfg.SendEnabled {
		return ErrSendDisabled
	}
	j, err := types.ParseJID(chat)
	if err != nil {
		return err
	}
	var s types.JID
	if sender != "" {
		if s, err = types.ParseJID(sender); err != nil {
			return err
		}
	}
	_, err = l.cli.SendMessage(ctx, j, l.cli.BuildRevoke(j, s, types.MessageID(id)))
	return linkDown(err)
}

// ---- polls -------------------------------------------------------------------------------------------------------

// POST /group/poll {"chat": "<id>@g.us", "question": "…", "options": ["Yes","No"], "selectable_count": 1, "key": "…"?}
// A native WhatsApp poll for a one-tap decision. The main token sends it as the owner; the agent token may send it only in
// its own agent chats, and then it is held to the same wall as an agent's text: paused chats, the server-side scan of the
// question and every option, the quiet hours (425 with notBefore: a poll is not queued), the breaker and the human pace,
// with the gateway's label on the question and one ledger row. A group only: a 1:1 chat answers 403.
const (
	pollQuestionMax = 255
	pollOptionMax   = 100
	pollMinOptions  = 2
	pollMaxOptions  = 12
)

func (a *API) groupPoll(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SendEnabled {
		writeJSON(w, 403, map[string]string{"error": ErrSendDisabled.Error()})
		return
	}
	agent := roleOf(r) == roleAgent
	var body struct {
		Chat       string   `json:"chat"`
		Question   string   `json:"question"`
		Options    []string `json:"options"`
		Selectable *int     `json:"selectable_count"`
		Key        string   `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "body must be JSON: {\"chat\", \"question\", \"options\"}"})
		return
	}
	chat := strings.TrimSpace(body.Chat)
	if chat == "" {
		writeJSON(w, 400, map[string]string{"error": "\"chat\" is required"})
		return
	}
	if jid, err := types.ParseJID(chat); err != nil || !strings.HasSuffix(chat, "@g.us") || jid.Server != types.GroupServer || jid.User == "" {
		writeJSON(w, 403, errGroupOnly)
		return
	}
	if agent && !a.isAgentChat(chat) {
		writeJSON(w, 403, errAgentScope)
		return
	}
	if agent && !a.checkOwnerLane(w, r, chat) {
		return
	}
	q := strings.TrimSpace(body.Question)
	if q == "" || utf8.RuneCountInString(q) > pollQuestionMax {
		writeJSON(w, 400, map[string]string{"error": "\"question\" is required, at most 255 characters"})
		return
	}
	if n := len(body.Options); n < pollMinOptions || n > pollMaxOptions {
		writeJSON(w, 400, map[string]string{"error": "\"options\" needs 2 to 12 choices"})
		return
	}
	opts, seen := make([]string, 0, len(body.Options)), map[string]bool{}
	for _, o := range body.Options {
		o = strings.TrimSpace(o)
		k := strings.ToLower(o)
		if o == "" || utf8.RuneCountInString(o) > pollOptionMax || seen[k] {
			writeJSON(w, 400, map[string]string{"error": "every option must be filled in, different from the others, at most 100 characters"})
			return
		}
		seen[k] = true
		opts = append(opts, o)
	}
	sel := 1
	if body.Selectable != nil {
		sel = *body.Selectable
	}
	if sel < 1 || sel > len(opts) {
		writeJSON(w, 400, map[string]string{"error": "\"selectable_count\" must be from 1 to the number of options"})
		return
	}
	if !sendKeyOK(body.Key) {
		writeJSON(w, 400, map[string]string{"error": "key: at most 80 letters, digits, - _ . or :"})
		return
	}
	if _, ok := a.st.Chat(chat); !ok {
		writeJSON(w, 404, map[string]string{"error": "unknown chat: sends go only to chats he already has"})
		return
	}
	shown, kind, fp := q, "poll", ""
	now := a.clock()
	if agent {
		pol := a.policy.For(chat)
		shown, kind = pol.stripPrefixes(q), string(KindProactive) // accounted as a proactive post: the unanswered rule counts it
		all := shown + "\n" + strings.Join(opts, "\n")
		if err := a.rules.Ready(); err != nil {
			writeJSON(w, 503, map[string]any{"code": "rules_unavailable", "error": "safety rules file is missing or invalid; refusing to send"})
			return
		}
		f := agentFaultsWithRules(all, pol, a.cfg, a.rules.Current())
		switch {
		case a.st.Paused(chat):
			writeJSON(w, 423, map[string]any{"code": "chat_paused", "error": "the agent is paused in this chat until the owner lifts it"})
			return
		case mayStart(body.Key, pol) != nil:
			out := mayStart(body.Key, pol)
			writeJSON(w, out.HTTP, out.body())
			return
		case len(f) > 0:
			writeJSON(w, 422, map[string]any{"code": "unclean", "error": "the server-side scan refused this (" + strings.Join(f, ", ") + ")", "found": f})
			return
		}
		if out := a.nobodyThere(chat, pol); out != nil {
			writeJSON(w, out.HTTP, out.body())
			return
		}
		if body.Key != "" {
			if id, ok := a.st.KeySeen(chat, body.Key, now.Add(-keyKeepFor)); ok {
				writeJSON(w, 200, map[string]any{"id": id, "deduped": true})
				return
			}
		}
		if until, quiet := quietUntil(now, pol.Location(), pol.Quiet); quiet {
			writeJSON(w, 425, map[string]any{"code": "quiet_hours", "error": "a poll is not sent in the client's quiet hours; send it after notBefore",
				"notBefore": until.UnixMilli()})
			return
		}
		first, _ := a.st.AgentSentToChat(chat, time.Unix(0, 0))
		shown = pol.label(shown, first == 0)
		if utf8.RuneCountInString(shown) > pollQuestionMax {
			writeJSON(w, 400, map[string]string{"error": "\"question\" with the assistant's label is over 255 characters"})
			return
		}
		fp = fingerprint(chat, all, nil)
	}
	if !a.waitConnected(r.Context().Done()) {
		writeJSON(w, 503, map[string]any{"error": ErrLinkDown.Error(), "retryAfterMs": linkDownRetry.Milliseconds()})
		return
	}
	sendMu.Lock()
	defer sendMu.Unlock()
	t := time.Now()
	if id, ok := a.st.SentWithKey(chat, body.Key, t.Add(-keyKeepFor)); ok {
		writeJSON(w, 200, map[string]any{"id": id, "deduped": true})
		return
	}
	if agent {
		if trip := a.agentBreaker(chat, fp, kind, t); trip != nil {
			out := map[string]any{"error": trip.reason, "code": "breaker", "rule": trip.rule}
			if trip.retry > 0 {
				out["retryAfterMs"] = trip.retry.Milliseconds()
			}
			writeJSON(w, trip.code, out)
			return
		}
	}
	hour, last := a.st.SendsSince(t.Add(-time.Hour))
	day, _ := a.st.SendsSince(t.Add(-24 * time.Hour))
	if wait := time.Until(time.Unix(last, 0).Add(sendMinGap)); wait > 0 {
		writeJSON(w, 429, map[string]any{"error": "too fast", "retryAfterMs": wait.Milliseconds()})
		return
	}
	if hour >= sendPerHour || day >= sendPerDay {
		writeJSON(w, 429, map[string]string{"error": "send ceiling reached"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	id, err := a.link.SendPoll(ctx, chat, shown, opts, sel)
	if errors.Is(err, ErrLinkDown) {
		sendStatus(w, err)
		return
	}
	a.st.LogSendKind(chat, id, err == nil, agent, body.Key, kind, fp)
	if err != nil {
		code := 502
		if errors.Is(err, ErrSendDisabled) {
			code = 403
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	_ = a.st.SavePoll(chat, id, shown, opts, sel, t.Unix())
	if agent {
		a.recent.remember(fp, id, t)
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

func (l *Link) SendPoll(ctx context.Context, chat, question string, options []string, selectable int) (string, error) {
	if !l.cfg.SendEnabled {
		return "", ErrSendDisabled
	}
	j, err := types.ParseJID(chat)
	if err != nil {
		return "", err
	}
	id, err := l.sendKept(ctx, j, l.cli.BuildPollCreation(question, options, selectable))
	if err != nil {
		return "", err
	}
	_ = l.st.SavePoll(chat, id, question, options, selectable, time.Now().Unix())
	return id, nil
}

// POST /group/poll/vote {"chat": "<id>@g.us", "poll_id": "<msg_id>", "options": ["Option A"]}
// Casts a native WhatsApp poll vote ONLY with the main token AND ONLY inside a verified self-only group
// (info.SelfOnly == true && info.ParticipantCount == 1). Fail-closed on any lookup error.
func (a *API) groupPollVote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Chat    string   `json:"chat"`
		PollID  string   `json:"poll_id"`
		Options []string `json:"options"`
	}
	if roleOf(r) != roleMain { // defence in depth: the route scope already refuses the agent token
		writeJSON(w, 403, errMainOnly)
		return
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, 400, map[string]string{"error": "body must be JSON: {\"chat\", \"poll_id\", \"options\"}"})
		return
	}
	chat := strings.TrimSpace(body.Chat)
	if chat == "" {
		writeJSON(w, 400, map[string]string{"error": "\"chat\" is required"})
		return
	}
	if jid, err := types.ParseJID(chat); err != nil || !strings.HasSuffix(chat, "@g.us") || jid.Server != types.GroupServer || jid.User == "" {
		writeJSON(w, 403, errGroupOnly)
		return
	}
	if !a.cfg.SendEnabled {
		writeJSON(w, 403, map[string]string{"error": ErrSendDisabled.Error()})
		return
	}
	pollID := strings.TrimSpace(body.PollID)
	if pollID == "" || len(pollID) > 128 {
		writeJSON(w, 400, map[string]string{"error": "\"poll_id\" is required"})
		return
	}
	if n := len(body.Options); n < 1 || n > pollMaxOptions {
		writeJSON(w, 400, map[string]string{"error": "\"options\" needs 1 to 12 choices"})
		return
	}
	opts, seen := make([]string, 0, len(body.Options)), map[string]bool{}
	for _, o := range body.Options {
		o = strings.TrimSpace(o)
		if o == "" || utf8.RuneCountInString(o) > pollOptionMax || seen[o] {
			writeJSON(w, 400, map[string]string{"error": "every option must be filled in, distinct, and at most 100 characters"})
			return
		}
		seen[o] = true
		opts = append(opts, o)
	}
	if !a.waitConnected(r.Context().Done()) {
		writeJSON(w, 503, map[string]any{"error": ErrLinkDown.Error(), "retryAfterMs": linkDownRetry.Milliseconds()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	// HARD FAIL-CLOSED selfOnly GATE: never cast a vote in any group with another participant.
	info, err := a.link.GetGroupInfo(ctx, chat)
	if err != nil {
		if errors.Is(err, ErrLinkDown) {
			sendStatus(w, err)
			return
		}
		writeJSON(w, 502, map[string]string{"error": "group info fetch failed on WhatsApp"})
		return
	}
	if !info.SelfOnly || info.ParticipantCount != 1 {
		writeJSON(w, 403, errSelfOnlyGroup)
		return
	}

	poll, found := a.st.GetPoll(chat, pollID)
	if !found {
		writeJSON(w, 404, map[string]string{"error": "poll not found"})
		return
	}
	cleanOpts, err := validatePollSelection(poll.Options, poll.Selectable, opts)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	now := a.clock()
	if poll.CreatedAt > 0 {
		deadline := poll.CreatedAt + int64(a.st.pollExpiryDuration().Seconds())
		if now.Unix() > deadline {
			writeJSON(w, 409, map[string]string{"error": ErrPollExpired.Error()})
			return
		}
	}

	sendMu.Lock()
	defer sendMu.Unlock()
	id, err := a.link.VotePoll(ctx, chat, pollID, cleanOpts)
	if err != nil {
		switch {
		case errors.Is(err, ErrLinkDown), errors.Is(err, ErrSendDisabled):
			sendStatus(w, err)
		case errors.Is(err, ErrPollNotFound):
			writeJSON(w, 404, map[string]string{"error": "poll not found"})
		case errors.Is(err, whatsmeow.ErrOriginalMessageSecretNotFound):
			writeJSON(w, 502, map[string]string{"error": "poll vote failed: original poll secret not found"})
		default:
			writeJSON(w, 502, map[string]string{"error": "poll vote failed on WhatsApp"})
		}
		return
	}

	// WhatsApp typically does not echo our own fromMe poll vote back as an inbound event:
	// persist locally and publish the SSE poll_vote ping immediately so GET /polls/{id}/votes
	// and downstream SSE consumers (client-desk) see the vote right away.
	voter := a.ownVoter()
	votedAt := a.clock()
	ts := votedAt.Unix()
	tsMs := votedAt.UnixMilli()
	applied, saveErr := a.st.SavePollVoteMeta(chat, pollID, voter, "", cleanOpts, ts, tsMs, id)
	if saveErr == nil && applied && a.hub != nil {
		a.hub.Publish(Event{Type: "poll_vote", Chat: chat, PollID: pollID})
	}
	writeJSON(w, 200, map[string]any{
		"ok":       true,
		"id":       id,
		"chat":     chat,
		"poll_id":  pollID,
		"options":  cleanOpts,
		"recorded": saveErr == nil,
	})
}

func (a *API) ownVoter() string {
	if l, ok := a.link.(*Link); ok && l != nil && l.cli != nil && l.cli.Store != nil && l.cli.Store.ID != nil {
		return l.cli.Store.ID.ToNonAD().String()
	}
	return "self"
}

func (l *Link) VotePoll(ctx context.Context, chat, pollID string, options []string) (string, error) {
	if !l.cfg.SendEnabled {
		return "", ErrSendDisabled
	}
	j, err := types.ParseJID(chat)
	if err != nil {
		return "", err
	}
	q, ok := l.st.QuoteOf(chat, pollID)
	if !ok {
		return "", ErrPollNotFound
	}
	var candidates []types.JID
	if q.Sender != "" {
		if sj, err := types.ParseJID(q.Sender); err == nil && !sj.IsEmpty() {
			candidates = append(candidates, sj.ToNonAD())
		}
	}
	if q.FromMe && l.cli != nil && l.cli.Store != nil {
		if !l.cli.Store.LID.IsEmpty() {
			candidates = append(candidates, l.cli.Store.LID.ToNonAD())
		}
		if l.cli.Store.ID != nil {
			candidates = append(candidates, l.cli.Store.ID.ToNonAD())
		}
	}
	var sender types.JID
	seen := map[types.JID]bool{}
	for _, c := range candidates {
		if c.IsEmpty() || seen[c] {
			continue
		}
		seen[c] = true
		if sender.IsEmpty() {
			sender = c
		}
		if l.cli != nil && l.cli.Store != nil && l.cli.Store.MsgSecrets != nil {
			if secret, realSender, err := l.cli.Store.MsgSecrets.GetMessageSecret(ctx, j, c, types.MessageID(pollID)); err == nil && len(secret) > 0 {
				if !realSender.IsEmpty() {
					sender = realSender.ToNonAD()
				} else {
					sender = c
				}
				break
			}
		}
	}
	if sender.IsEmpty() {
		return "", fmt.Errorf("%w: missing poll sender", ErrPollNotFound)
	}
	pollInfo := &types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:     j,
			Sender:   sender,
			IsFromMe: q.FromMe,
			IsGroup:  j.Server == types.GroupServer,
		},
		ID: types.MessageID(pollID),
	}
	voteMsg, err := l.cli.BuildPollVote(ctx, pollInfo, options)
	if err != nil {
		return "", err
	}
	resp, err := l.cli.SendMessage(ctx, j, voteMsg)
	if err != nil {
		return "", linkDown(err)
	}
	return resp.ID, nil
}
