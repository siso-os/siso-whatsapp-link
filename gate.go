package main

// The asymmetric message-type gate for the agent token (0.6). Every word an agent sends to a chat passes here, whoever
// the caller is (client-desk, siso-wa, a relay, curl with the agent token); no client-side check is authoritative.
//
//   - kind "proactive" (the default for the agent token: the strictest): the agent speaks first. It needs a stable key
//     naming what it says, one short card (at most 500 characters and 6 lines), no developer jargon, and it is never a
//     repeat of the same key or the same words within 24 h. In the chat's quiet hours (its own time zone) it is not
//     refused: it is sealed into the outbox and sent when the window ends (outbox.go).
//   - kind "reply": the agent answers a client. It goes at any hour, but only against a real client message in that
//     chat, newer than the reply window (30 min), never to a burst of banter, and a client who says "stop the bot"
//     pauses the agent in that chat until the owner lifts it (POST /chats/{jid}/unpause). Over 700 characters it is
//     refused with reply_too_long, so the caller publishes a Brief page and replies with two lines and the link.
//
// A reply is never taken from another chat: a message a client wrote privately to the owner is never answered, echoed or
// summarised in their group (reply_chat_not_allowed). Only the chat that holds the message is answered, and only a group.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type Kind string

const (
	KindProactive  Kind = "proactive"
	KindReply      Kind = "reply"
	KindOnboarding Kind = "onboarding"

	proactiveMaxRunes     = 500
	proactiveMaxLines     = 6
	teamProactiveMaxRunes = 1500
	teamProactiveMaxLines = 20
	opsProactiveMaxRunes  = 2500
	opsProactiveMaxLines  = 30
	replyMaxRunes         = 700
	replyMaxLines         = 10
	replyMaxLineRunes     = 220
	replyDenseBlockRunes  = 360
	replyDenseBlockLines  = 3
	fpKeepFor             = 24 * time.Hour
	pauseHoldFor          = 15 * time.Minute
)

// proactiveLimits returns the character and line caps for a proactive post in a chat with this policy.
// Default / "exec" keeps the strict 500-rune / 6-line card; "team" opens to 1500/20; "ops" and internalOps open to 2500/30.
func proactiveLimits(pol ChatPolicy) (maxRunes, maxLines int) {
	switch {
	case pol.InternalOps || pol.Tier == "ops":
		return opsProactiveMaxRunes, opsProactiveMaxLines
	case pol.Tier == "team":
		return teamProactiveMaxRunes, teamProactiveMaxLines
	default:
		return proactiveMaxRunes, proactiveMaxLines
	}
}

// skipJargon reports whether proactive developer-jargon checks are skipped for this chat's tier.
func skipJargon(pol ChatPolicy) bool {
	return pol.InternalOps || pol.Tier == "team" || pol.Tier == "ops"
}

// stripCleanURLs replaces clean, allow-listed https:// URLs with spaces so readable doc slugs containing short hex
// suffixes (e.g. /i/2026-12-20-stock-export-f59527a) do not falsely trip jargonClass("commit-hash").
func stripCleanURLs(text string, hosts []string) string {
	clean := stripFormat(text)
	return urlInText.ReplaceAllStringFunc(clean, func(m string) string {
		if badLink(trimTail.ReplaceAllString(m, ""), hosts) == "" {
			return " "
		}
		return m
	})
}

func stripCleanOnboardingURLs(text string, hosts []string, cr *compiledRules) string {
	clean := stripFormat(text)
	return urlInText.ReplaceAllStringFunc(clean, func(m string) string {
		if badOnboardingLinkWithRules(trimTail.ReplaceAllString(m, ""), hosts, cr) == "" {
			return " "
		}
		return m
	})
}

// gateOut is a refusal (4xx), a deferral (202) or an early success (200 deduped). nil: go on to the breaker.
type gateOut struct {
	HTTP      int
	Code      string
	Msg       string
	NotBefore time.Time // with 202
	Extra     map[string]any
}

func (o *gateOut) body() map[string]any {
	b := map[string]any{"code": o.Code}
	if o.Msg != "" {
		b["error"] = o.Msg
	}
	for k, v := range o.Extra {
		b[k] = v
	}
	if !o.NotBefore.IsZero() {
		b["notBefore"] = o.NotBefore.UnixMilli()
	}
	return b
}

type GateIn struct {
	Kind      Kind
	Chat      string // where the words go
	Bare      string // text or caption, no label
	Image     []byte
	Key       string
	ReplyTo   string // id of the client message answered
	ReplyChat string // the chat that message is in, when the caller names it (it may only be Chat)
	Now       time.Time
}

func refuse(code int, w, msg string, kv ...any) *gateOut {
	o := &gateOut{HTTP: code, Code: w, Msg: msg}
	if len(kv) > 0 {
		o.Extra = map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			o.Extra[kv[i].(string)] = kv[i+1]
		}
	}
	return o
}

// gateAgent runs every agent-token send. pol is the chat's policy.
func (a *API) gateAgent(in GateIn, pol ChatPolicy) *gateOut {
	if err := a.rules.Ready(); err != nil {
		return refuse(503, "rules_unavailable", "safety rules file is missing or invalid; refusing to send")
	}
	if a.st.Paused(in.Chat) {
		return refuse(423, "chat_paused", "the agent is paused in this chat until the owner lifts it")
	}
	if out := a.nobodyThere(in.Chat, pol); out != nil {
		return out
	}
	if in.Kind == KindOnboarding && !a.isOnboardingChat(in.Chat) {
		return refuse(403, "onboarding_not_allowed", "onboarding sends go only to chats in WA_AGENT_ONBOARDING_CHATS")
	}
	if f := agentFaultsForKindWithRules(in.Bare, in.Kind, pol, a.cfg, a.rules.Current()); len(f) > 0 { // names of what was found, never the values
		return refuse(422, "unclean", "the server-side scan refused this ("+strings.Join(f, ", ")+")", "found", f)
	}
	switch in.Kind {
	case KindProactive, "":
		in.Kind = KindProactive
		return a.gateProactive(in, pol)
	case KindReply:
		return a.gateReply(in, pol)
	case KindOnboarding:
		return a.gateOnboarding(in, pol)
	}
	return refuse(400, "bad_kind", `kind is "proactive", "reply" or "onboarding"`)
}

// mayStart: this chat lets a message with this key start a conversation (policy.go StartKeys).
func mayStart(key string, pol ChatPolicy) *gateOut {
	for _, k := range pol.StartKeys {
		if strings.HasPrefix(key, k) {
			return nil
		}
	}
	if len(pol.StartKeys) == 0 {
		return nil
	}
	return refuse(403, "desk_starts_here", "only the client's own desk starts a message in this chat, once a day: put your news on their page "+
		"(client-desk page say). A reply to what a person there just wrote still goes")
}

// nobodyThere: the client left this group, or was taken out of it, and only the account itself is in it.
// Refuse to post so an agent never reports to an empty room and counts the client as told.
func (a *API) nobodyThere(chat string, pol ChatPolicy) *gateOut {
	if !pol.Client || pol.Sandbox || !isGroupJID(chat) || !a.alone.in(chat, a.link.GetGroupInfo, time.Now()) {
		return nil
	}
	return refuse(409, "nobody_there", "only the owner is in this group, so the client would never see it: they have not been told")
}

const aloneFor = 10 * time.Minute // how long an answer about who is in a group is trusted

// aloneIn remembers which groups hold nobody but us. A group WhatsApp will not describe just now is taken as it was, and
// one never seen as not empty: a lookup that fails holds up no answer to a client.
type aloneIn struct {
	mu   sync.Mutex
	seen map[string]aloneAt
}

type aloneAt struct {
	alone bool
	at    time.Time
}

func (c *aloneIn) in(chat string, info func(context.Context, string) (GroupInfo, error), now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	was, ok := c.seen[chat]
	if ok && now.Sub(was.at) < aloneFor {
		return was.alone
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got, err := info(ctx, chat); err == nil {
		was.alone = got.SelfOnly
	}
	if c.seen == nil {
		c.seen = map[string]aloneAt{}
	}
	c.seen[chat] = aloneAt{was.alone, now}
	return was.alone
}

// gateOnboarding handles explicit labelled onboarding-link delivery to allowlisted chats (WA_AGENT_ONBOARDING_CHATS).
// Always requires a stable key, keeps short-card limits, jargon checks and 24h dedupe, and sends immediately so one-time links never stale in the outbox.
func (a *API) gateOnboarding(in GateIn, pol ChatPolicy) *gateOut {
	if !a.isOnboardingChat(in.Chat) {
		return refuse(403, "onboarding_not_allowed", "onboarding sends go only to chats in WA_AGENT_ONBOARDING_CHATS")
	}
	if in.Key == "" {
		return refuse(400, "key_required", "an onboarding message needs a stable key naming what it delivers (for example owner-link:v1)")
	}
	if n := utf8.RuneCountInString(in.Bare); n > proactiveMaxRunes {
		return refuse(422, "too_long", fmt.Sprintf("onboarding: one short card and a link (at most %d characters)", proactiveMaxRunes),
			"limit", proactiveMaxRunes, "runes", n)
	}
	if n := nonEmptyLines(in.Bare); n > proactiveMaxLines {
		return refuse(422, "too_many_lines", fmt.Sprintf("onboarding: at most %d lines", proactiveMaxLines), "limit", proactiveMaxLines, "lines", n)
	}
	if !skipJargon(pol) {
		if c := jargonClass(stripCleanOnboardingURLs(in.Bare, pol.Hosts, a.rules.Current())); c != "" {
			return refuse(422, "jargon", "say it the way the client would", "class", c)
		}
	}
	if id, ok := a.st.KeySeen(in.Chat, in.Key, in.Now.Add(-keyKeepFor)); ok {
		return &gateOut{HTTP: 200, Code: "deduped", Extra: map[string]any{"id": id, "deduped": true}}
	}
	if id, ok := a.st.SentWithFP(in.Chat, fingerprint(in.Chat, in.Bare, in.Image), in.Now.Add(-fpKeepFor)); ok {
		return refuse(409, "duplicate", "these words already went to this chat in the last 24 h", "duplicateOf", id)
	}
	return nil
}

func (a *API) gateProactive(in GateIn, pol ChatPolicy) *gateOut {
	if in.Key == "" {
		return refuse(400, "key_required", "a proactive message needs a stable key naming what it says (for example wave-4-shipped:v1)")
	}
	if out := mayStart(in.Key, pol); out != nil {
		return out
	}
	maxRunes, maxLines := proactiveLimits(pol)
	if n := utf8.RuneCountInString(in.Bare); n > maxRunes {
		return refuse(422, "too_long", fmt.Sprintf("proactive: one short card and a link (at most %d characters)", maxRunes),
			"limit", maxRunes, "runes", n)
	}
	if n := nonEmptyLines(in.Bare); n > maxLines {
		return refuse(422, "too_many_lines", fmt.Sprintf("proactive: at most %d lines", maxLines), "limit", maxLines, "lines", n)
	}
	if !skipJargon(pol) {
		if c := jargonClass(stripCleanURLs(in.Bare, pol.Hosts)); c != "" {
			return refuse(422, "jargon", "say it the way the client would", "class", c)
		}
	}
	// cross-caller dedupe: the key (sent or queued) first, then the words
	if id, ok := a.st.KeySeen(in.Chat, in.Key, in.Now.Add(-keyKeepFor)); ok {
		return &gateOut{HTTP: 200, Code: "deduped", Extra: map[string]any{"id": id, "deduped": true}}
	}
	if id, ok := a.st.SentWithFP(in.Chat, fingerprint(in.Chat, in.Bare, in.Image), in.Now.Add(-fpKeepFor)); ok {
		return refuse(409, "duplicate", "these words already went to this chat in the last 24 h", "duplicateOf", id)
	}
	if until, ok := quietUntil(in.Now, pol.Location(), pol.Quiet); ok {
		return &gateOut{HTTP: 202, Code: "quiet_hours", NotBefore: until, Msg: "queued until the client's morning window"}
	}
	return nil
}

func (a *API) gateReply(in GateIn, pol ChatPolicy) *gateOut {
	if in.ReplyChat != "" && in.ReplyChat != in.Chat {
		return refuse(403, "reply_chat_not_allowed",
			"a message from another chat (a private 1:1) is never answered here: nothing from a DM goes into a group")
	}
	if !strings.HasSuffix(in.Chat, "@g.us") {
		return refuse(403, "reply_chat_not_allowed", "a reply goes only to a client's group chat")
	}
	if in.ReplyTo == "" {
		return refuse(403, "reply_needs_inbound", "a reply names the client message it answers (replyTo)")
	}
	m, ok := a.st.InboundMeta(in.Chat, in.ReplyTo, a.who(in.Chat))
	if !ok {
		return refuse(403, "reply_needs_inbound", "no real client message in this chat has that id")
	}
	win := a.cfg.replyWindow()
	if in.Now.Sub(time.Unix(m.TS, 0)) > win {
		return refuse(403, "reply_window_closed", "that message is older than the reply window", "windowMin", int(win.Minutes()))
	}
	// The burst being answered: the client's messages since this account last wrote in the chat (inside the window), and
	// always the one named, so a follow-up to a message already answered still counts as a real ask.
	since := a.st.LastOutbound(in.Chat)
	if lo := in.Now.Add(-win).Unix(); since < lo {
		since = lo
	}
	burst := a.st.ClientMessagesSince(in.Chat, since, a.who(in.Chat), 20)
	seen := false
	for _, b := range burst {
		seen = seen || b.ID == m.ID
	}
	if !seen {
		burst = append(burst, m)
	}
	texts := make([]inText, 0, len(burst))
	for _, b := range burst {
		texts = append(texts, inText{b.Kind, b.Text})
	}
	if anyStopWithRules(texts, a.rules.Current()) {
		a.st.Pause(in.Chat, "stop intent")
		return refuse(423, "chat_paused", "the client asked us to stop: the agent is paused here until the owner lifts it", "stop", true)
	}
	if allBanterWithRules(texts, a.rules.Current()) {
		return refuse(422, "banter", "nothing to answer")
	}
	if out := checkReplyReadability(in.Bare); out != nil {
		return out
	}
	return nil // replies ignore quiet hours: the assistant answers whenever the client asks
}

var numberedItemRE = regexp.MustCompile(`^\d+\.\s+`)

func isListLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "- ") ||
		strings.HasPrefix(trimmed, "• ") ||
		numberedItemRE.MatchString(trimmed)
}

// checkReplyReadability enforces concise, scannable replies without penalizing URL lines:
//   - total length <= replyMaxRunes (700)
//   - non-empty lines <= replyMaxLines (10)
//   - no single non-URL line > replyMaxLineRunes (220)
//   - no dense wall-of-text > replyDenseBlockRunes (360) non-URL runes with >= 3 lines and 0 blank lines
//     unless formatted with bullets/numbered items ("- ", "• ", "1. ").
func checkReplyReadability(bare string) *gateOut {
	if n := utf8.RuneCountInString(bare); n > replyMaxRunes {
		return refuse(422, "reply_too_long",
			"reply too long: send a concise scannable card + /docs/... link for long material",
			"limit", replyMaxRunes, "runes", n)
	}
	if n := nonEmptyLines(bare); n > replyMaxLines {
		return refuse(422, "reply_too_many_lines",
			fmt.Sprintf("reply: at most %d lines; send a concise scannable card + /docs/... link for long material", replyMaxLines),
			"limit", replyMaxLines, "lines", n)
	}
	normalized := strings.Trim(strings.ReplaceAll(bare, "\r\n", "\n"), "\n")
	lines := strings.Split(normalized, "\n")
	var nonEmpty, blankLines int
	hasListFormat := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			blankLines++
			continue
		}
		nonEmpty++
		if isListLine(trimmed) {
			hasListFormat = true
		}
		nonURL := strings.TrimSpace(urlInText.ReplaceAllString(line, ""))
		if n := utf8.RuneCountInString(nonURL); n > replyMaxLineRunes {
			return refuse(422, "reply_wall_of_text",
				fmt.Sprintf("reply line is %d chars (max %d): break it into a scannable card + /docs/... link", n, replyMaxLineRunes),
				"limit", replyMaxLineRunes, "lineRunes", n)
		}
	}
	nonURLTotal := utf8.RuneCountInString(strings.TrimSpace(urlInText.ReplaceAllString(normalized, "")))
	if nonEmpty >= replyDenseBlockLines && blankLines == 0 && !hasListFormat && nonURLTotal > replyDenseBlockRunes {
		return refuse(422, "reply_wall_of_text",
			"dense wall of text: use bullets, blank lines, or a concise scannable card + /docs/... link",
			"limit", replyDenseBlockRunes, "runes", nonURLTotal, "lines", nonEmpty)
	}
	return nil
}

// onInbound is called for every live message that arrives from someone else: a stop request pauses the agent in that chat
// at once, even when the desk filtered the message as chatter. Only chats the agent writes in (or has been walled out of).
func (a *API) onInbound(m Message) {
	if m.FromMe || !(a.isAgentChat(m.ChatJID) || a.isReactOnly(m.ChatJID) || a.policyKnows(m.ChatJID)) {
		return
	}
	if !isClientMessage(m, a.who(m.ChatJID)) {
		return
	}
	if anyStopWithRules([]inText{{m.Kind, m.Text}}, a.rules.Current()) {
		a.st.Pause(m.ChatJID, "stop intent")
	}
}

func (a *API) policyKnows(chat string) bool { return a.policy.For(chat).Client }

// OnInbound is the hook the link calls for live inbound messages.
func (a *API) OnInbound(m Message) { a.onInbound(m) }

// ---- quiet hours -----------------------------------------------------------------------------------------------

// quietUntil: when now (in loc) is inside window "HH:MM-HH:MM" (it may wrap midnight), the instant the window ends.
// ok=false: send now.
func quietUntil(now time.Time, loc *time.Location, window string) (time.Time, bool) {
	s, e, ok := parseWindow(window)
	if !ok || s == e {
		return time.Time{}, false
	}
	n := now.In(loc)
	m := n.Hour()*60 + n.Minute()
	wrap := s > e
	inside := (!wrap && m >= s && m < e) || (wrap && (m >= s || m < e))
	if !inside {
		return time.Time{}, false
	}
	end := time.Date(n.Year(), n.Month(), n.Day(), e/60, e%60, 0, 0, loc)
	if wrap && m >= s { // the evening side: the window ends tomorrow morning
		end = end.AddDate(0, 0, 1)
	}
	return end, true
}

func parseWindow(w string) (s, e int, ok bool) {
	var sh, sm, eh, em int
	if n, _ := fmt.Sscanf(strings.TrimSpace(w), "%d:%d-%d:%d", &sh, &sm, &eh, &em); n != 4 {
		return 0, 0, false
	}
	if sh > 23 || eh > 23 || sm > 59 || em > 59 || sh < 0 || eh < 0 || sm < 0 || em < 0 {
		return 0, 0, false
	}
	return sh*60 + sm, eh*60 + em, true
}

// ---- jargon (RE2 has no lookahead, so the hash test is code) ----------------------------------------------------

var (
	hexRun    = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
	jargonREs = []struct {
		class string
		re    *regexp.Regexp
	}{
		{"test-runner", regexp.MustCompile(`(?i)\b(vitest|jest|pytest|playwright|cypress|eslint|tsc)\b`)},
		{"pr-number", regexp.MustCompile(`(?i)\bPR\s*#?\d+\b`)},
		{"test-counts", regexp.MustCompile(`(?i)\b\d+\s+(tests?\s+)?passed\b|\b\d+\s+failed\b|passed,?\s*0\s*failed`)},
		{"shell", regexp.MustCompile(`(?i)\b(git|npm|pnpm|wrangler|docker|kubectl)\s+[a-z]+`)},
		{"trace", regexp.MustCompile(`(?i)\b(stack ?trace|traceback|segfault|null pointer)\b`)},
	}
)

// jargonClass names the kind of developer talk in s ("" when it reads like a person). A commit hash is a run of 7-40
// hex characters holding both a digit and a letter, so a date (20261208) and a word (decade) pass.
func jargonClass(s string) string {
	s = stripFormat(s)
	for _, m := range hexRun.FindAllString(strings.ToLower(s), -1) {
		if strings.IndexFunc(m, unicode.IsDigit) >= 0 && strings.IndexFunc(m, unicode.IsLetter) >= 0 {
			return "commit-hash"
		}
	}
	for _, j := range jargonREs {
		if j.re.MatchString(s) {
			return j.class
		}
	}
	return ""
}

func nonEmptyLines(s string) (n int) {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return
}

// ---- banter and stop ---------------------------------------------------------------------------------------------

type inText struct{ Kind, Text string } // kind: text image audio sticker ...

func normBanter(s string) string {
	s = strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsSpace(r) {
			return r
		}
		return -1 // punctuation and emoji drop out, so "👍" and "lol!!" normalise
	}, s))
	return strings.Join(strings.Fields(s), " ")
}

func isBanterWithRules(m inText, cr *compiledRules) bool {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	switch m.Kind {
	case "sticker":
		return true
	case "text", "":
		n := normBanter(m.Text)
		return n == "" || cr.banterRE.MatchString(n)
	}
	return false // a voice note, a photo, a file is never banter
}

func allBanterWithRules(ms []inText, cr *compiledRules) bool {
	for _, m := range ms {
		if !isBanterWithRules(m, cr) {
			return false
		}
	}
	return true // an empty burst is nothing to answer
}

// anyStop: a short message (at most 12 words) that tells us to stop. Longer text ("can you turn this notification off for
// staff, they get too many") is a request to be answered, not a stop.
func anyStop(ms []inText) bool {
	return anyStopWithRules(ms, defaultCompiledRules())
}

func anyStopWithRules(ms []inText, cr *compiledRules) bool {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	for _, m := range ms {
		if (m.Kind == "text" || m.Kind == "") && len(strings.Fields(m.Text)) <= 12 && cr.stopRE.MatchString(m.Text) {
			return true
		}
	}
	return false
}

// who says which stored messages count as a client's in one chat: never a known bot's, and in a sandbox or internalOps
// group what the owner types (agent=0) counts as a real human message so commands/drills can be answered with
// replyTo. What the agent token sent is never a client's, in any chat.
type who struct {
	bots        []string
	sandbox     bool
	internalOps bool
	botPrefix   string
}

func (w who) allowSelf() bool { return w.sandbox || w.internalOps }

func (a *API) who(chat string) who {
	pol := a.policy.For(chat)
	return who{
		bots:        a.cfg.BotSenders,
		sandbox:     pol.Sandbox,
		internalOps: pol.InternalOps && !pol.Client && !pol.PartnerOwned && isGroupJID(chat),
		botPrefix:   pol.BotPrefix,
	}
}

// isClientMessage: a message that counts as a person in the chat speaking to us. Not our own account (except in a
// sandbox or internalOps group when not sent by the agent), not a sticker or an unreadable "other", not a known bot,
// and not one wearing an agent's label (another bot echoing ours would otherwise keep two bots answering each other
// forever). When allowSelf is true, the caller has marked which of our own rows the agent token sent (Store.MarkAgent).
func isClientMessage(m Message, w who) bool {
	if m.Deleted || m.Kind == "sticker" || m.Kind == "other" {
		return false
	}
	if m.FromMe && !(w.allowSelf() && !m.Agent) {
		return false
	}
	if !m.FromMe && m.Sender != "" && inList(w.bots, m.Sender) {
		return false
	}
	if w.botPrefix != "" && strings.HasPrefix(strings.TrimLeft(m.Text, " \t\r\n"), strings.TrimRight(w.botPrefix, " ")) {
		return false
	}
	return !hasAgentLabel(m.Text)
}

func fingerprint(chat, text string, image []byte) string {
	h := sha256.New()
	h.Write([]byte(chat))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(text)))
	h.Write([]byte{0})
	h.Write(image)
	return hex.EncodeToString(h.Sum(nil))
}
