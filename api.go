package main

// The HTTP API Agent Base's node reads over the tailnet. Every route needs a bearer token; there is no
// anonymous route but /healthz (operational status only). Responses carry message text to the app only;
// the access log records method, path shape, status and time, never a query string or a body.
//
// Two tokens. The API token (api-token) reaches every route. The agent token (agent-token) is for SISO agents and
// reaches only GET /health and, for the chats in WA_AGENT_CHATS, GET /chats/{jid}/messages and
// POST /chats/{jid}/send (text, or an image with a caption, either optionally a reply), POST /chats/{jid}/edit (its own
// message, inside WhatsApp's edit window: edit.go) and POST /chats/{jid}/react when WA_AGENT_REACT=1; everything else
// answers 403. Its sends (an image's caption too) are labelled by the gateway
// ("✦ " by default, WA_AGENT_PREFIX), pass the message-type gate (gate.go: proactive or reply, quiet hours, jargon, banter,
// stop) and the content scan (scan.go), and are held by the runaway breaker (breaker.go), not a daily cap. Each is tagged
// agent:true in the message APIs, so no consumer has to guess from the words.
// A personal 1:1 chat in WA_REACT_ONLY_CHATS lets the agent token do nothing (the send route answers 403): agents never
// type in a person's own chat, so no one mistakes them for the owner there. The gate checks the chat, not the client.
//
// 0.8: WA_AGENT_READ_ALL=1 lets the agent token read chats without ever writing to a personal chat.
// opens every read route to the agent token for any chat: GET /chats, /search, /chats/{jid}/messages (before= paging),
// the transcript, the polls, /media/{jid}/{id} and its thumb. None of them reaches the contact: no read receipt, no
// presence, no typing (POST /chats/{jid}/read stays API-token only). Writes do not widen: send, edit and react stay in
// WA_AGENT_CHATS, and the agent token never writes to a chat that is not a group (@g.us), even one listed there
// (errPersonalChat, checked in gate and again in dispatch for the outbox).

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	qrcode "github.com/skip2/go-qrcode"
)

type API struct {
	st      *Store
	link    Linker
	hub     *Hub
	cfg     Config
	started time.Time
	histMu  sync.Mutex
	histAt  map[string]time.Time
	soak    *Soak
	tr      Transcriber // voice notes to text on this machine (transcribe.go); nil answers 503
	recent  recentSends // the agent duplicate check (breaker.go)
	alone   aloneIn     // the groups nobody but us is in (gate.go nobodyThere)
	rules   *RulesStore // private per-installation safety rules (rules.go)
	policy  *Policy     // per-chat label, time zone, quiet hours and scan rules (policy.go)
	now     func() time.Time
	closing chan struct{} // closed when the server shuts down; ends every /events stream
}

func NewAPI(cfg Config, st *Store, link Linker, hub *Hub) *API {
	rules := NewRulesStore(cfg.RulesPath, cfg.RequireRules)
	_ = rules.Load()
	pol := NewPolicy(cfg)
	pol.rules = rules
	return &API{st: st, link: link, hub: hub, cfg: cfg, started: time.Now(), histAt: map[string]time.Time{},
		rules: rules, policy: pol, now: time.Now, closing: make(chan struct{})}
}

// clock is the gateway's time (a test replaces it to cross a quiet window).
func (a *API) clock() time.Time { return a.now() }

// agentScope is what the agent token may do on a route. A route not marked is API-token only.
type agentScope int

const (
	agentNone  agentScope = iota // API token only
	agentAny                     // the agent token may call it (no chat in the path)
	agentChat                    // a read of one chat: WA_AGENT_CHATS only, or any chat with WA_AGENT_READ_ALL=1
	agentRead                    // a read the agent token gets only with WA_AGENT_READ_ALL=1, then for any chat (list, search, media)
	agentSend                    // agentChat (groups) or WA_AGENT_ONBOARDING_CHATS (labelled kind:"onboarding" text only); react-only refused
	agentEdit                    // group agentChat only; never a personal chat
	agentReact                   // the agent token may call it for a chat in WA_AGENT_CHATS or WA_REACT_ONLY_CHATS
)

type role int

const (
	roleMain role = iota + 1
	roleAgent
)

type roleKey struct{}

func roleOf(r *http.Request) role { v, _ := r.Context().Value(roleKey{}).(role); return v }

func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h http.HandlerFunc, scope agentScope) { mux.Handle(pattern, a.gate(scope, h)) }
	mux.HandleFunc("GET /healthz", a.healthz)
	handle("GET /health", a.health, agentAny)
	handle("GET /qr", a.qr, agentNone)
	handle("POST /pair", a.pair, agentNone)
	handle("GET /chats", a.chats, agentRead)
	handle("GET /chats/{jid}/messages", a.messages, agentChat)
	handle("GET /chats/{jid}/messages/{id}/transcript", a.transcript, agentChat)
	handle("POST /chats/{jid}/read", a.read, agentNone)
	handle("POST /chats/{jid}/send", a.send, agentSend)
	handle("POST /chats/{jid}/react", a.react, agentReact)
	handle("POST /chats/{jid}/edit", a.edit, agentEdit) // the agent's own message, inside WhatsApp's edit window (edit.go)
	handle("POST /chats/{jid}/pause", a.pause, agentNone)
	handle("POST /chats/{jid}/unpause", a.unpause, agentNone)
	handle("POST /chats/{jid}/reopen", a.reopen, agentNone) // the owner's switch for a chat the unanswered rule holds
	handle("GET /group/info", a.groupInfo, agentNone)       // read-only group metadata: main token, @g.us only (groupadmin.go)
	handle("POST /group/name", a.groupName, agentNone)      // group admin: main token, @g.us only (groupadmin.go)
	handle("POST /group/topic", a.groupTopic, agentNone)
	handle("POST /group/revoke", a.groupRevoke, agentNone)
	handle("POST /group/poll", a.groupPoll, agentAny)      // main or agent token; the handler fences the agent to its own groups
	handle("POST /group/poll/vote", a.groupPollVote, agentNone) // self-only group vote: main token, @g.us, selfOnly && participantCount==1
	handle("GET /chats/{jid}/polls", a.chatPolls, agentChat)
	handle("GET /chats/{jid}/polls/{id}/votes", a.pollVotes, agentChat)
	handle("GET /outbox", a.outboxStats, agentNone)
	handle("DELETE /outbox/{qid}", a.outboxCancel, agentNone)
	handle("GET /media/{jid}/{id}/thumb", a.thumb, agentRead)
	handle("GET /media/{jid}/{id}", a.media, agentRead)
	handle("GET /search", a.search, agentRead)
	handle("GET /rolodex", a.rolodex, agentNone)
	handle("GET /events", a.events, agentNone)
	handle("GET /soak", a.soakRows, agentNone)
	return a.logged(a.auth(mux))
}

var errAgentScope = map[string]string{"error": "forbidden: the agent token reaches only /health and the agent chat"}
var errReactOnly = map[string]string{"error": "react-only chat: agents may only react here; send text in the group chat"}
var errPersonalChat = map[string]string{"code": "personal_chat", "error": "forbidden: the agent token never writes in a personal chat; it may read it with WA_AGENT_READ_ALL=1"}
var errOwnerLane = map[string]string{"code": "owner_lane_mismatch", "error": "chat owned by another lane"}

// gate runs after routing, so the chat it checks is exactly the one the handler will use (jidParam).
func (a *API) gate(scope agentScope, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if roleOf(r) == roleAgent {
			jid := jidParam(r)
			switch {
			case (scope == agentSend || scope == agentEdit) && a.isReactOnly(jid):
				writeJSON(w, 403, errReactOnly)
				return
			case (scope == agentEdit || scope == agentReact) && !isGroupJID(jid):
				writeJSON(w, 403, errPersonalChat)
				return
			case scope == agentSend && !isGroupJID(jid) && !a.isOnboardingChat(jid):
				writeJSON(w, 403, errPersonalChat)
				return
			case scope == agentNone,
				scope == agentRead && !a.cfg.AgentReadAll,
				scope == agentChat && !a.cfg.AgentReadAll && !a.isAgentChat(jid),
				scope == agentSend && !a.isAgentChat(jid) && !a.isOnboardingChat(jid),
				scope == agentEdit && !a.isAgentChat(jid),
				scope == agentReact && !a.isAgentChat(jid) && !a.isReactOnly(jid):
				writeJSON(w, 403, errAgentScope)
				return
			}
			if (scope == agentSend || scope == agentEdit || scope == agentReact) && !a.checkOwnerLane(w, r, jid) {
				return
			}
		}
		h(w, r)
	})
}

func sanitizeLogLane(s string) string {
	if s == "" {
		return "<missing>"
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= 64 {
			b.WriteString("...")
			break
		}
		if r < 0x20 || r == 0x7f {
			b.WriteByte('?')
		} else {
			b.WriteRune(r)
		}
		n++
	}
	return fmt.Sprintf("%q", b.String())
}

// checkOwnerLane enforces an optional per-chat single-writer owner_lane lock on agent write requests.
// Main API token bypasses this check; chats with empty owner_lane keep existing behavior unchanged.
func (a *API) checkOwnerLane(w http.ResponseWriter, r *http.Request, jid string) bool {
	if roleOf(r) != roleAgent {
		return true
	}
	want := strings.TrimSpace(a.policy.For(jid).OwnerLane)
	if want == "" {
		return true
	}
	got := strings.TrimSpace(r.Header.Get("X-Siso-Lane"))
	if got != want {
		log.Printf("owner_lane rejected method=%s path=%s lane=%s", r.Method, pathShape(r.URL.Path), sanitizeLogLane(got))
		writeJSON(w, 403, errOwnerLane)
		return false
	}
	return true
}

// isAgentChat: a chat the agent token may read and post in. A chat also listed react-only is not one.
func (a *API) isAgentChat(jid string) bool {
	return jid != "" && !a.isReactOnly(jid) && inList(a.cfg.AgentChats, jid)
}

// isGroupJID: a WhatsApp group id (<digits>@g.us, one "@"). A person (@s.whatsapp.net, @lid), a broadcast list, a
// newsletter or anything malformed is not one, and the agent token never writes to it.
func isGroupJID(jid string) bool {
	user, server, ok := strings.Cut(jid, "@")
	return ok && user != "" && server == "g.us"
}

// isDirectOrGroupJID accepts a WhatsApp group (@g.us) or direct person chat (@s.whatsapp.net or @lid), never broadcasts/newsletters.
func isDirectOrGroupJID(jid string) bool {
	user, server, ok := strings.Cut(jid, "@")
	return ok && user != "" && !strings.Contains(server, "@") && (server == "g.us" || server == "s.whatsapp.net" || server == "lid")
}

// isOnboardingChat: an explicitly allowlisted chat (may be a 1:1 owner chat) where the agent token may deliver labelled kind:"onboarding" links only.
func (a *API) isOnboardingChat(jid string) bool {
	return jid != "" && !a.isReactOnly(jid) && isDirectOrGroupJID(jid) && inList(a.cfg.AgentOnboardingChats, jid)
}

// isReactOnly: a personal 1:1 chat where the agent token may only react (WA_REACT_ONLY_CHATS).
func (a *API) isReactOnly(jid string) bool { return jid != "" && inList(a.cfg.ReactOnlyChats, jid) }

func inList(list []string, jid string) bool {
	for _, c := range list {
		if c == jid {
			return true
		}
	}
	return false
}

func (a *API) auth(mux *http.ServeMux) http.Handler {
	want := []byte("Bearer " + a.cfg.Token)
	wantAgent := []byte("Bearer " + a.cfg.AgentToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			mux.ServeHTTP(w, r)
			return
		}
		got := []byte(r.Header.Get("Authorization"))
		switch {
		case subtle.ConstantTimeCompare(got, want) == 1:
			r = r.WithContext(context.WithValue(r.Context(), roleKey{}, roleMain))
		case a.cfg.AgentToken != "" && subtle.ConstantTimeCompare(got, wantAgent) == 1:
			// No route, a wrong method, or a path the mux would redirect: 403 too, never a 404/405/301 hint.
			if _, pat := mux.Handler(r); pat == "" || path.Clean(r.URL.Path) != r.URL.Path {
				writeJSON(w, 403, errAgentScope)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), roleKey{}, roleAgent))
		default:
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// pathShape hides chat ids in the log: /chats/<jid>/messages, never the number.
func pathShape(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		if strings.Contains(s, "@") || (i == 3 && strings.HasPrefix(p, "/media/")) ||
			(i == 2 && strings.HasPrefix(p, "/outbox/")) ||
			(i == 4 && strings.HasPrefix(p, "/chats/") && (parts[3] == "messages" || parts[3] == "polls")) {
			parts[i] = "<id>"
		}
	}
	return strings.Join(parts, "/")
}

func (a *API) logged(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: 200}
		next.ServeHTTP(sw, r)
		if r.URL.Path != "/healthz" && r.URL.Path != "/events" {
			log.Printf("http %s %s %d %dms", r.Method, pathShape(r.URL.Path), sw.code, time.Since(t).Milliseconds())
		}
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func intParam(r *http.Request, k string, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(k))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func jidParam(r *http.Request) string {
	j, _ := url.PathUnescape(r.PathValue("jid"))
	return j
}

// rssMB is the process's resident memory as the OS sees it (what the watchdog and the soak graph use).
func rssMB() int {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if kb, e := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && e == nil {
		return kb >> 10
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int(m.Sys >> 20)
}

// Keep anonymous liveness independent of pairing and expose only these four fields.
func (a *API) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		OK        bool   `json:"ok"`
		Version   string `json:"version"`
		Connected bool   `json:"connected"`
		Uptime    int64  `json:"uptime_s"`
	}{
		OK: true, Version: version, Connected: a.link.Status().Connected,
		Uptime: int64(a.clock().Sub(a.started) / time.Second),
	})
}

func (a *API) health(w http.ResponseWriter, r *http.Request) {
	s := a.link.Status()
	burstN, burstFor := a.cfg.burst()
	agentChats := a.cfg.AgentChats
	if agentChats == nil {
		agentChats = []string{}
	}
	onboardingChats := a.cfg.AgentOnboardingChats
	if onboardingChats == nil {
		onboardingChats = []string{}
	}
	reactOnly := a.cfg.ReactOnlyChats
	if reactOnly == nil {
		reactOnly = []string{}
	}
	writeJSON(w, 200, map[string]any{
		"link": s, "counts": a.st.Counts(), "uptimeSec": int(time.Since(a.started).Seconds()), "rssMB": rssMB(),
		"sendEnabled": a.cfg.SendEnabled, "readReceipts": a.cfg.ReadReceipts, "version": version,
		"agentChats": agentChats, "agentOnboardingChats": onboardingChats, "reactOnlyChats": reactOnly, "agentSendsDay": a.st.AgentSendsSince(time.Now().Add(-24 * time.Hour)),
		"agentSendPerDay": a.cfg.AgentPerDay, // 0: no daily backstop; the breaker holds
		"agentBreaker": map[string]any{"burst": burstN, "burstWindowSec": int(burstFor.Seconds()),
			"unanswered": a.cfg.unanswered(), "proactiveUnanswered": a.cfg.proactiveUnanswered(),
			"dedupeSec": int(agentDedupeFor.Seconds()), "react": a.cfg.AgentReact},
		"agentChatState": a.chatStates(), // per chat: unanswered counts, its limits, held, paused (numbers only)
		"gate": map[string]any{"prefix": a.cfg.prefix(), "quiet": a.cfg.Quiet, "tz": a.cfg.TZ,
			"replyWindowSec": int(a.cfg.replyWindow().Seconds()), "editWindowSec": int(editWindow.Seconds())},
		"outbox": a.st.OutboxStats(a.clock()),
	})
}

// soakRows serves the flight recorder (numbers and states only) from ?since=<unix>, default the last 25 hours.
func (a *API) soakRows(w http.ResponseWriter, r *http.Request) {
	since := time.Now().Add(-25 * time.Hour).Unix()
	if v, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64); err == nil {
		since = v
	}
	rows := []SoakRow{}
	if a.soak != nil {
		rows = append(rows, a.soak.Rows(since)...)
	}
	writeJSON(w, 200, map[string]any{"rows": rows, "now": time.Now().Unix()})
}

func (a *API) qr(w http.ResponseWriter, r *http.Request) {
	code, active := a.link.QR()
	st := a.link.Status()
	out := map[string]any{"state": st.State, "active": active}
	if code != "" {
		png, err := qrcode.Encode(code, qrcode.Medium, 320)
		if err == nil {
			out["png"] = "data:image/png;base64," + b64(png)
		}
	}
	writeJSON(w, 200, out)
}

func (a *API) pair(w http.ResponseWriter, r *http.Request) {
	if err := a.link.StartPairing(); err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 202, map[string]string{"state": a.link.Status().State})
}

func (a *API) chats(w http.ResponseWriter, r *http.Request) {
	cs, err := a.st.Chats(intParam(r, "limit", 200, 2000), intParam(r, "offset", 0, 1<<30), r.URL.Query().Get("archived") == "1")
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	for i := range cs {
		cs[i].Name = a.link.DisplayName(cs[i].JID, cs[i].Name)
	}
	writeJSON(w, 200, map[string]any{"chats": cs, "counts": a.st.Counts()})
}

func (a *API) messages(w http.ResponseWriter, r *http.Request) {
	jid := jidParam(r)
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	beforeID := strings.TrimSpace(r.URL.Query().Get("beforeId"))
	limit := intParam(r, "limit", 60, 500)
	ms, err := a.st.MessagesBefore(jid, before, beforeID, limit)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	a.st.MarkAgent(jid, ms)
	for i := range ms {
		if !ms[i].FromMe && ms[i].Sender != "" {
			ms[i].SenderName = a.link.DisplayName(ms[i].Sender, ms[i].SenderName)
		}
	}
	// Scrolled to the top of what we hold: ask the phone for older ones (at most once per chat per 10 minutes).
	asked := false
	if before > 0 && len(ms) < limit {
		a.histMu.Lock()
		if time.Since(a.histAt[jid]) > 10*time.Minute {
			a.histAt[jid] = time.Now()
			asked = true
		}
		a.histMu.Unlock()
		if asked {
			if o, ok := a.st.Oldest(jid); ok {
				ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
				if err := a.link.RequestHistory(ctx, o); err != nil {
					asked = false
				}
				cancel()
			}
		}
	}
	c, _ := a.st.Chat(jid)
	c.Name = a.link.DisplayName(jid, c.Name)
	writeJSON(w, 200, map[string]any{"chat": c, "messages": ms, "olderRequested": asked})
}

func (a *API) read(w http.ResponseWriter, r *http.Request) {
	jid := jidParam(r)
	ms, _ := a.st.Messages(jid, 0, 30)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if err := a.link.MarkRead(ctx, jid, ms); err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	a.hub.Publish(Event{Type: "chat", Chat: jid})
	writeJSON(w, 200, map[string]bool{"ok": true, "receipts": a.cfg.ReadReceipts})
}

// Human pace: one send at a time, at least MinGap apart, and hourly and daily ceilings. No bulk, ever.
// The agent token is held by its runaway breaker on top (breaker.go), and its text always carries the label.
const (
	sendMinGap   = 4 * time.Second
	sendPerHour  = 30
	sendPerDay   = 150
	sendMaxChars = 4000
	agentPrefix  = "SISO agent: "
	sendBodyMax  = imageMaxBytes*4/3 + 64<<10 // a 5 MB image in base64, plus its caption
)

var sendMu sync.Mutex

// agentPerDay reads WA_AGENT_SEND_PER_DAY, now an optional backstop: empty, 0, "off" or invalid is none (the breaker
// holds), and it never passes the link's own daily ceiling.
func agentPerDay(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return 0
	}
	if n > sendPerDay {
		return sendPerDay
	}
	return n
}

// sendKeyOK: an idempotency key is a short token of letters, digits, - _ . : (a draft id, a uuid), never words.
func sendKeyOK(k string) bool {
	if len(k) > 80 {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.:", c)) {
			return false
		}
	}
	return true
}

// reactEmoji is what the agent token may react with: a receipt and a few plain signals, nothing that reads as the owner's
// own feeling. The API token may use any single emoji (or "" to take a reaction off).
var reactEmoji = map[string]bool{"👀": true, "✅": true, "👍": true, "🙏": true, "⏳": true, "🚀": true, "🔥": true, "": true}

// sendStatus maps a send error to its HTTP answer: 503 with retryAfterMs when the link was down (nothing left this
// machine, a retry is safe), 403 when sending is off, else 502.
func sendStatus(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrLinkDown):
		writeJSON(w, 503, map[string]any{"error": err.Error(), "retryAfterMs": linkDownRetry.Milliseconds()})
	case errors.Is(err, ErrSendDisabled):
		writeJSON(w, 403, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, 502, map[string]string{"error": err.Error()})
	}
}

// react puts one emoji on a message in the chat ({"id", "emoji"}; "" takes it off). The agent token needs
// WA_AGENT_REACT=1 and an emoji from reactEmoji: a reaction carries no label, so it shows as the owner's. With
// WA_AGENT_REACT=0 (the default) there is no exception of any kind: not in an agent chat, not in a react-only DM. It keeps
// the human pace and is marked in the send ledger as kind "react", which the breaker does not count as words.
func (a *API) react(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.SendEnabled {
		writeJSON(w, 403, map[string]string{"error": ErrSendDisabled.Error()})
		return
	}
	agent := roleOf(r) == roleAgent
	if agent && !a.cfg.AgentReact {
		writeJSON(w, 403, map[string]string{"error": "reactions are off for the agent token (WA_AGENT_REACT=1 turns them on)"})
		return
	}
	var body struct {
		ID    string `json:"id"`
		Emoji string `json:"emoji"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil || body.ID == "" {
		writeJSON(w, 400, map[string]string{"error": "body must be JSON: {\"id\", \"emoji\"}"})
		return
	}
	if agent && !reactEmoji[body.Emoji] {
		writeJSON(w, 400, map[string]string{"error": "the agent token reacts only with 👀 ✅ 👍 🙏 ⏳ 🚀 🔥"})
		return
	}
	if utf8.RuneCountInString(body.Emoji) > 8 {
		writeJSON(w, 400, map[string]string{"error": "one emoji"})
		return
	}
	jid := jidParam(r)
	target, ok := a.st.QuoteOf(jid, body.ID)
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such message in this chat"})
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
	id, err := a.link.React(ctx, jid, target, body.Emoji)
	if errors.Is(err, ErrLinkDown) {
		sendStatus(w, err)
		return
	}
	a.st.LogSendKind(jid, id, err == nil, agent, "", "react", "")
	if err != nil {
		sendStatus(w, err)
		return
	}
	writeJSON(w, 200, map[string]string{"id": id})
}

func (a *API) thumb(w http.ResponseWriter, r *http.Request) {
	raw := a.st.Raw(jidParam(r), r.PathValue("id"))
	t := a.link.Thumbnail(raw)
	if len(t) == 0 {
		http.Error(w, "no thumbnail", 404)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Write(t)
}

const mediaMaxCapBytes = 25 << 20 // 25 MiB upper clamp for ?maxBytes=

func (a *API) media(w http.ResponseWriter, r *http.Request) {
	var maxBytes int64
	if q := strings.TrimSpace(r.URL.Query().Get("maxBytes")); q != "" {
		n, err := strconv.ParseInt(q, 10, 64)
		if err != nil || n <= 0 {
			writeJSON(w, 400, map[string]string{"error": "maxBytes must be a positive integer"})
			return
		}
		if n > mediaMaxCapBytes {
			n = mediaMaxCapBytes
		}
		maxBytes = n
	}
	raw := a.st.Raw(jidParam(r), r.PathValue("id"))
	if raw == nil {
		http.Error(w, "not found", 404)
		return
	}
	if maxBytes > 0 {
		fl, kind := mediaMetaFromRaw(raw)
		if fl > uint64(maxBytes) {
			writeJSON(w, 413, map[string]any{"error": "media too large", "mediaBytes": fl, "maxBytes": maxBytes})
			return
		}
		if kind == "video" && fl == 0 {
			writeJSON(w, 413, map[string]any{"error": "media size unknown; bounded transfer refused", "maxBytes": maxBytes})
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	b, mime, err := a.link.Download(ctx, raw)
	if err != nil {
		http.Error(w, "download failed", 502)
		return
	}
	if maxBytes > 0 && int64(len(b)) > maxBytes {
		writeJSON(w, 413, map[string]any{"error": "media too large", "mediaBytes": len(b), "maxBytes": maxBytes})
		return
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.Write(b)
}

func (a *API) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	ms, err := a.st.Search(q, r.URL.Query().Get("chat"), intParam(r, "limit", 50, 500))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	// Chat-name matches too, so "search" finds a person before any of their words.
	cs, _ := a.st.Chats(5000, 0, true)
	lq := strings.ToLower(strings.TrimSpace(q))
	names := []Chat{}
	for _, c := range cs {
		c.Name = a.link.DisplayName(c.JID, c.Name)
		if lq != "" && strings.Contains(strings.ToLower(c.Name), lq) {
			names = append(names, c)
			if len(names) >= 20 {
				break
			}
		}
	}
	writeJSON(w, 200, map[string]any{"chats": names, "messages": ms})
}

func (a *API) rolodex(w http.ResponseWriter, r *http.Request) {
	rows, err := a.st.Rolodex()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	for i := range rows {
		rows[i].Name = a.link.DisplayName(rows[i].JID, rows[i].Name)
	}
	writeJSON(w, 200, map[string]any{"generatedAt": time.Now().Unix(), "people": rows})
}

// events is a server-sent stream of "something changed" pings (chat ids, no content); the app refetches.
// Supports monotonic event IDs and Last-Event-ID replay from the bounded 256-event ring.
func (a *API) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", 500)
		return
	}
	var lastSeq uint64
	lastRaw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastRaw == "" {
		lastRaw = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
	}
	if lastRaw != "" {
		if n, err := strconv.ParseUint(lastRaw, 10, 64); err == nil {
			lastSeq = n
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	ch, backlog, gap := a.hub.SubscribeFrom(lastSeq)
	defer a.hub.Unsubscribe(ch)
	fmt.Fprintf(w, "event: hello\ndata: {}\n\n")
	if gap {
		fmt.Fprintf(w, "event: resync\ndata: {\"type\":\"resync\"}\n\n")
	}
	writeSSE := func(e Event) {
		b, _ := json.Marshal(e)
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Type, b)
	}
	for _, e := range backlog {
		writeSSE(e)
	}
	fl.Flush()
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.closing:
			return
		case <-tick.C:
			fmt.Fprintf(w, ": ping\n\n")
			fl.Flush()
		case e := <-ch:
			writeSSE(e)
			fl.Flush()
		}
	}
}
