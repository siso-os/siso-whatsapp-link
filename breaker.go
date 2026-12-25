package main

// The agent token's breaker: three separate rules, each derived from its own purpose:
//
//   - a person's attention. An unprompted post costs an interruption whether or not it is answered, and an owner who
//     reads "your job is done" never types back. So a rate, not a lock: at most ProactivePerDay unprompted (proactive)
//     posts to one chat in any 24 hours (WA_PROACTIVE_PER_DAY, default 4; "proactivePerDay" in chat-policy.json for one
//     chat; 0 turns it off); 429 with retryAfterMs, the moment the oldest leaves the window. A reply to what a person
//     there wrote is never counted. Quiet hours and the length limits (gate.go) are the rest of this purpose.
//   - an agent that loops. burst: at most AgentBurst agent sends to one chat in AgentBurstFor (default 8 in 10 min);
//     429 with retryAfterMs, so a caller queues the message instead of dropping it. duplicate: the same words (or the
//     same picture and caption) to the same chat within a minute answer 409 with the first send's id.
//   - nobody is there. unanswered: after AgentUnanswered agent messages in a row with no real client message
//     (WA_BREAKER_UNANSWERED, default 15; 0 turns it off; "unanswered" per chat), 429 until a person writes there or
//     the owner reopens the chat (POST /chats/{jid}/reopen, the main token, a reason, once in 24 h). The count starts
//     at the last REAL client message (Store.LastClientMessage) or the last reopen, never at a wall clock, and a
//     sticker, a reaction, a history backfill row, a known bot or a message wearing an agent label never reopens it, so
//     two bots in one group cannot keep each other going. A chat that is held says so in /health (agentChatState).
//     The older "N proactive in a row" lock (WA_PROACTIVE_UNANSWERED, "proactiveUnanswered") is off unless set: it
//     measured typing, not attention, and deadlocked with exactly the people who read and say nothing.
//
// Only sends that reached WhatsApp count, and one that was deleted for everyone afterwards (POST /group/revoke) stops
// counting as standing (the burst rule still counts it). The link's human pace (4 s apart, 30 an hour, 150 a day,
// every sender) still holds: that guards his number, not the agent. WA_AGENT_SEND_PER_DAY remains as an optional
// backstop (default 0: none, so a client can talk to the assistant 24/7). Message words are never stored for this: the
// duplicate check keeps a sha256 in memory for one minute.

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	agentBurstDefault          = 8
	agentBurstForDefault       = 10 * time.Minute
	agentUnansweredDefault     = 15
	proactivePerDayDefault     = 4
	proactiveDay               = 24 * time.Hour
	reopenEvery                = 24 * time.Hour // one owner reopen per chat in this long: a loop cannot use it as a way round
	reopenWhyMin, reopenWhyMax = 8, 200
	agentDedupeFor             = 60 * time.Second
	keyKeepFor                 = 24 * time.Hour // how long an idempotency key answers with its first send's id
	connectWaitDefault         = 8 * time.Second
	linkDownRetry              = 15 * time.Second // retryAfterMs a 503 suggests while the link reconnects
)

func (c Config) burst() (int, time.Duration) {
	n, d := c.AgentBurst, c.AgentBurstFor
	if n < 1 {
		n = agentBurstDefault
	}
	if d <= 0 {
		d = agentBurstForDefault
	}
	return n, d
}

// unanswered is the unanswered-sends limit: AgentUnanswered when set, the default when 0 (unset), and 0 (rule off)
// when negative (WA_BREAKER_UNANSWERED=0, see parseUnanswered).
func (c Config) unanswered() int {
	switch {
	case c.AgentUnanswered < 0:
		return 0
	case c.AgentUnanswered == 0:
		return agentUnansweredDefault
	}
	return c.AgentUnanswered
}

// parseUnanswered reads WA_BREAKER_UNANSWERED (else the older WA_AGENT_UNANSWERED): empty or invalid is the default
// (stored 0), "0" is the rule off (stored -1), a positive number is that limit.
func parseUnanswered(vals ...string) int {
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		switch {
		case err != nil || n < 0:
			return 0
		case n == 0:
			return -1
		}
		return n
	}
	return 0
}

// proactiveUnanswered: the older lock, N proactive messages in a row with no client message between. Off since 0.7
// unless WA_PROACTIVE_UNANSWERED names a number (or a chat's policy does): the per-day rate replaced it.
func (c Config) proactiveUnanswered() int {
	if c.ProactiveUnanswered <= 0 {
		return 0
	}
	return c.ProactiveUnanswered
}

// proactivePerDay: unprompted posts one chat gets in any 24 hours (default 4; WA_PROACTIVE_PER_DAY=0 turns it off).
func (c Config) proactivePerDay() int {
	switch {
	case c.ProactivePerDay < 0:
		return 0
	case c.ProactivePerDay == 0:
		return proactivePerDayDefault
	}
	return c.ProactivePerDay
}

func (c Config) connectWait() time.Duration {
	if c.ConnectWait <= 0 {
		return connectWaitDefault
	}
	return c.ConnectWait
}

// recentSends remembers, for one minute, a fingerprint of each agent send and its id (no words).
type recentSends struct {
	mu   sync.Mutex
	seen map[string]recentSend
}

type recentSend struct {
	id string
	at time.Time
}

func (r *recentSends) lookup(fp string, now time.Time) (recentSend, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range r.seen {
		if now.Sub(v.at) > agentDedupeFor {
			delete(r.seen, k)
		}
	}
	v, ok := r.seen[fp]
	return v, ok
}

func (r *recentSends) remember(fp, id string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]recentSend{}
	}
	r.seen[fp] = recentSend{id, now}
}

// breakerTrip is why an agent send may not go now: the HTTP code, the reason, how long to wait (0: until the chat
// answers) and, for a duplicate, the id already sent.
type breakerTrip struct {
	code   int
	reason string
	retry  time.Duration
	dupOf  string
	rule   string // duplicate, burst, unanswered, proactive_unanswered, day, ceiling
}

// agentBreaker checks one agent send to chat (fp: its fingerprint) against the duplicate, burst, unanswered and
// per-day rules.
func (a *API) agentBreaker(chat, fp, kind string, now time.Time) *breakerTrip {
	if prev, ok := a.recent.lookup(fp, now); ok {
		return &breakerTrip{code: 409, rule: "duplicate", reason: fmt.Sprintf("duplicate: the same message went to this chat %d s ago",
			int(now.Sub(prev.at).Seconds())), dupOf: prev.id}
	}
	limit, window := a.cfg.burst()
	if n, oldest := a.st.AgentSentToChat(chat, now.Add(-window)); n >= limit {
		wait := time.Unix(oldest, 0).Add(window).Sub(now)
		if wait < time.Second {
			wait = time.Second
		}
		return &breakerTrip{code: 429, rule: "burst", reason: fmt.Sprintf("burst breaker: %d agent sends to this chat in %s", n, window),
			retry: wait}
	}
	s := a.chatState(chat, now)
	const opens = "it opens when a person there writes, or when the owner reopens it (POST /chats/<id>/reopen with a reason)"
	switch {
	case s.HeldBy == "unanswered":
		return &breakerTrip{code: 429, rule: s.HeldBy, reason: fmt.Sprintf(
			"runaway breaker: %d agent sends in a row with no answer from this chat; %s", s.Unanswered, opens)}
	case kind != string(KindProactive):
		// a reply to what a person there wrote is held by nothing below
	case s.HeldBy == "proactive_unanswered":
		return &breakerTrip{code: 429, rule: s.HeldBy, reason: fmt.Sprintf(
			"runaway breaker: %d proactive messages in a row with no answer from this chat; %s", s.Proactive, opens)}
	case s.HeldBy == "day":
		wait := time.Unix(s.OpensAt, 0).Sub(now)
		if wait < time.Minute {
			wait = time.Minute
		}
		return &breakerTrip{code: 429, rule: s.HeldBy, retry: wait, reason: fmt.Sprintf(
			"daily limit: %d updates to this chat in 24 h, its limit; the next may go in %s. A reply to what a person there wrote still goes",
			s.Day, wait.Round(time.Minute))}
	}
	if c := a.cfg.AgentPerDay; c > 0 && a.st.AgentSendsSince(now.Add(-24*time.Hour)) >= c {
		return &breakerTrip{code: 429, rule: "ceiling", reason: fmt.Sprintf("agent send ceiling reached (%d a day)", c)}
	}
	return nil
}

// chatState is one agent chat's breaker numbers: counts, limits and times only, never a word. agentBreaker decides from
// it and /health shows it, so the two cannot disagree and operators can see immediately when a chat is held and why.
type chatState struct {
	Unanswered      int    `json:"unanswered"`           // agent messages standing since a person there last wrote (or the reopen)
	UnansweredLimit int    `json:"unansweredLimit"`      // 0: the rule is off in this chat
	Day             int    `json:"day"`                  // unprompted posts standing from the last 24 h (or since the reopen)
	DayLimit        int    `json:"dayLimit"`             // 0: no daily limit in this chat
	Proactive       int    `json:"proactive"`            // unprompted posts in a row (the older lock's number)
	ProactiveLimit  int    `json:"proactiveLimit"`       // 0: off (the default since 0.7)
	Held            string `json:"held,omitempty"`       // "all": nothing goes; "proactive": only a reply goes
	HeldBy          string `json:"heldBy,omitempty"`     // unanswered, proactive_unanswered or day
	OpensAt         int64  `json:"opensAt,omitempty"`    // held by "day": when the next unprompted post may go (unix)
	Paused          bool   `json:"paused,omitempty"`     // a client told us to stop; only the main token lifts it
	LastClient      int64  `json:"lastClient,omitempty"` // when a person there last wrote (unix)
	ReopenedAt      int64  `json:"reopenedAt,omitempty"` // when the owner last reopened it (unix)
}

func (a *API) chatState(chat string, now time.Time) chatState {
	pol := a.policy.For(chat)
	last := a.st.LastClientMessage(chat, a.who(chat))
	reopened, _ := a.st.LastReopen(chat, now)
	from := time.Unix(max(last, reopened), 0) // a run starts at the last person's message, or at the owner's reopen
	s := chatState{LastClient: last, ReopenedAt: reopened, Paused: a.st.Paused(chat),
		UnansweredLimit: limitOr(pol.Unanswered, a.cfg.unanswered()),
		ProactiveLimit:  limitOr(pol.ProactiveUnanswered, a.cfg.proactiveUnanswered()),
		DayLimit:        limitOr(pol.ProactivePerDay, a.cfg.proactivePerDay())}
	s.Unanswered = a.st.AgentStanding(chat, from)
	s.Proactive, _ = a.st.AgentKindSince(chat, string(KindProactive), from)
	dayFrom := now.Add(-proactiveDay)
	if r := time.Unix(reopened, 0); r.After(dayFrom) {
		dayFrom = r // a reopen is the owner starting the chat again: the day's count starts again with it
	}
	var oldest int64
	s.Day, oldest = a.st.AgentKindSince(chat, string(KindProactive), dayFrom)
	switch {
	case s.UnansweredLimit > 0 && s.Unanswered >= s.UnansweredLimit:
		s.Held, s.HeldBy = "all", "unanswered"
	case s.ProactiveLimit > 0 && s.Proactive >= s.ProactiveLimit:
		s.Held, s.HeldBy = "proactive", "proactive_unanswered"
	case s.DayLimit > 0 && s.Day >= s.DayLimit:
		s.Held, s.HeldBy, s.OpensAt = "proactive", "day", time.Unix(oldest, 0).Add(proactiveDay).Unix()
	}
	return s
}

// chatStates is chatState for every agent chat (/health).
func (a *API) chatStates() map[string]chatState {
	out, now := map[string]chatState{}, time.Now()
	for _, chat := range a.cfg.AgentChats {
		out[chat] = a.chatState(chat, now)
	}
	return out
}

// waitConnected gives a dropped link a few seconds to come back (whatsmeow reconnects on its own) before a send gives
// up with 503. It returns whether the link is up.
func (a *API) waitConnected(stop <-chan struct{}) bool {
	deadline := time.Now().Add(a.cfg.connectWait())
	for {
		if a.link.Status().Connected {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-stop:
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}
