package main

// Per-chat policy for the agent token (0.6): the label, the client's own time zone and quiet window, which chats are a
// client's (full scan), a partner-owned client's (brand wall) or under a release hold, and the link allow list.
//
// Sources, weakest first: the defaults in main.go (WA_AGENT_PREFIX, WA_AGENT_INTRO, WA_TZ, WA_QUIET, WA_LINK_HOSTS), the
// env lists (WA_CLIENT_CHATS, WA_PARTNER_OWNED_CHATS, WA_LIVE_FREEZE_CHATS, WA_NO_MONEY_CHATS), then an optional
// chat-policy.json in the data dir (0600, local state: it is the one place a chat id and its time zone sit together,
// never in git, never printed):
//
//	{"default": {"tz": "Asia/Ho_Chi_Minh", "quiet": "22:00-07:30"},
//	 "chats":   {"<jid>": {"client": true, "partnerOwned": true, "liveFreeze": false, "noMoney": false,
//	                       "tz": "Europe/London", "quiet": "22:00-07:30",
//	                       "linkHosts": ["example.org"], "botPrefix": "🤖 ", "unanswered": 40, "proactiveUnanswered": 24}}}
//
// 0.7: "sandbox": true marks a group only the owner is in: what they type there counts as a client's words, so the reply
// path, the labels and the breaker can be drilled end to end with no client in the room. A chat may name a second label, botPrefix, worn by an automatic answer (a reply, or a send that says voice "bot")
// so the people in it can tell a card someone chose to send ("✦ ") from a bot answering on its own ("🤖 "); and its own
// unanswered limits (breaker.go), for a chat that is mostly read and tapped, like an owner's update channel, where the
// default of three proactive posts would close it for good. 0 turns that rule off in that chat only.
//
// "startKeys": ["page-line:"] names who may start a message in a chat, by the first letters of its key.
//
// Legacy flag names in chat-policy.json can be mapped to liveFreeze/noMoney/hideIntro via policyAliases in the private
// rules file (rules.go), keeping client names out of public source.
//
// The file is re-read when its mtime changes. A bad file at start is fatal (main.go); a bad reload keeps the last good
// policy and logs why: config fails closed, never into silence.

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // tz names resolve on any host, so a quiet window never fails at runtime
	"unicode/utf8"
)

const (
	defaultPrefix = "✦ "
	defaultIntro  = "✦ SISO assistant · "
	defaultTZ     = "Asia/Ho_Chi_Minh"
	defaultQuiet  = "22:00-07:30"
)

var defaultLinkHosts = []string{}

// knownPrefixes are every label an agent post has worn; the gateway strips them from a caller's words so the label is
// applied exactly once, by the gateway, and so the 0.5 label still reads as an agent in old rows.
var knownPrefixes = []string{"SISO agent: ", "SISO agent:", defaultIntro, "✦ SISO assistant ·", "✦ ", "✦"}

type ChatPolicy struct {
	Client       bool     // a client's chat: the full content scan (links, IPs, emails, keys, sign-ins)
	PartnerOwned bool     // a partner-owned client's chat: refuse configured agency brand terms
	LiveFreeze   bool     // no release claim while WA_LIVE_FROZEN=1 (release hold)
	NoMoney      bool     // refuse money-talk terms configured in the private rules file
	HideIntro    bool     // omit the first-post intro label in this chat
	InternalOps  bool     // an internal ops group: relaxed limits & no jargon/LIVE-freeze, still scans keys/sign-ins/impersonation
	Tier         string   // "" | "exec" (default: 500/6 + no jargon) | "team" (1500/20) | "ops" (2500/30)
	Sandbox      bool     // a group only the owner is in: what they type there counts as a client's words (gate.go who)
	TZ           string   // IANA zone of the people in the chat
	Quiet        string   // "HH:MM-HH:MM" local window in which a proactive message waits ("" none)
	Hosts        []string // link allow list for a client's chat
	Prefix       string
	Intro        string // the first agent post in a chat uses this instead of Prefix ("" none)
	BotPrefix    string // the label of an automatic answer (voice "bot"); "" wears Prefix
	// This chat's own breaker limits (breaker.go): 0 takes the gateway's, -1 turns the rule off here.
	Unanswered          int
	ProactiveUnanswered int
	ProactivePerDay     int
	StartKeys           []string // who may start a message here: a key that begins with one of these; empty: any agent
	OwnerLane           string   // optional single-writer lane name; when set, agent writes must carry matching X-Siso-Lane
}

// Voice is which of a chat's two labels an agent send wears: the assistant's ("card": something a person or an owner
// thread chose to send) or the bot's ("bot": an automatic answer, a task marker). A chat with no botPrefix has one label.
type Voice string

const (
	VoiceCard Voice = "card"
	VoiceBot  Voice = "bot"

	botPrefixMaxRunes = 16
)

// voiceOf is the voice a send wears: the one it names, else the bot's for a reply and the assistant's for the rest.
func voiceOf(named string, kind Kind) (Voice, bool) {
	switch Voice(named) {
	case VoiceCard, VoiceBot:
		return Voice(named), true
	case "":
		if kind == KindReply {
			return VoiceBot, true
		}
		return VoiceCard, true
	}
	return "", false
}

type filePolicy struct {
	Client       *bool           `json:"client"`
	PartnerOwned *bool           `json:"partnerOwned"`
	LiveFreeze   *bool           `json:"liveFreeze"`
	NoMoney      *bool           `json:"noMoney"`
	HideIntro    *bool           `json:"hideIntro"`
	InternalOps  *bool           `json:"internalOps"` // internal ops group (mutually exclusive with client and partnerOwned)
	Tier         string          `json:"tier"`        // "" | "exec" | "team" | "ops"
	Sandbox      bool            `json:"sandbox"`     // a group only the owner is in, for drills: typed messages count as a client's there
	TZ           string          `json:"tz"`
	Quiet        optString       `json:"quiet"`       // "HH:MM-HH:MM"; null, "" or "off": no quiet hours (24/7); omitted: the default
	QuietHours   optString       `json:"quiet_hours"` // the roster's name for the same thing; either key works
	LinkHosts    []string        `json:"linkHosts"`
	Prefix       string          `json:"prefix"`
	BotPrefix    string          `json:"botPrefix"` // the label of an automatic answer in this chat ("🤖 "); omitted: the one label
	// Agent sends (and proactive ones) in a row with no client message before the breaker holds the chat. A number is
	// this chat's own limit, 0 turns the rule off here, omitted takes the gateway's (WA_BREAKER_UNANSWERED, WA_PROACTIVE_UNANSWERED).
	Unanswered          *int `json:"unanswered"`
	ProactiveUnanswered *int `json:"proactiveUnanswered"`
	// Unprompted posts this chat gets in any 24 hours (0: no daily limit here; omitted: the gateway's WA_PROACTIVE_PER_DAY).
	ProactivePerDay *int `json:"proactivePerDay"`
	// Only a post whose key begins with one of these may start a message here (["page-line:"]). News from every other agent
	// goes on the client's page. A reply to what a person there just wrote is never held by this.
	StartKeys  []string        `json:"startKeys"`
	OwnerLane  string          `json:"owner_lane"` // optional single-writer lane; agent writes must send matching X-Siso-Lane
	extraFlags map[string]bool `json:"-"`          // legacy boolean flags mapped via private rules policyAliases
}

func (f *filePolicy) UnmarshalJSON(b []byte) error {
	type plain filePolicy
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*f = filePolicy(p)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for k, v := range raw {
		switch k {
		case "client", "partnerOwned", "liveFreeze", "noMoney", "hideIntro", "internalOps",
			"tier", "sandbox", "tz", "quiet", "quiet_hours", "linkHosts", "prefix", "botPrefix",
			"unanswered", "proactiveUnanswered", "proactivePerDay", "startKeys", "owner_lane":
			continue
		}
		var bv bool
		if err := json.Unmarshal(v, &bv); err == nil {
			if f.extraFlags == nil {
				f.extraFlags = map[string]bool{}
			}
			f.extraFlags[k] = bv
		}
	}
	return nil
}

// optString tells a JSON string from null from absent. null (and "" and "off") set the chat to no quiet hours at all;
// absent inherits the default. A chat that must be reachable 24/7 says "quiet": null, and its proactive posts are then
// never held in the outbox.
type optString struct {
	Set bool
	Val string
}

func (o *optString) UnmarshalJSON(b []byte) error {
	o.Set = true
	if strings.TrimSpace(string(b)) == "null" {
		o.Val = ""
		return nil
	}
	return json.Unmarshal(b, &o.Val)
}

// window is the quiet window this entry sets: (window, true), where "" means none; (_, false) when it says nothing.
func (f filePolicy) window() (string, bool) {
	for _, o := range []optString{f.Quiet, f.QuietHours} {
		if o.Set {
			if v := strings.TrimSpace(o.Val); !strings.EqualFold(v, "off") {
				return v, true
			}
			return "", true
		}
	}
	return "", false
}

type policyFile struct {
	Default filePolicy            `json:"default"`
	Chats   map[string]filePolicy `json:"chats"`
}

type Policy struct {
	cfg   Config
	rules *RulesStore
	mu    sync.Mutex
	mtime time.Time
	file  policyFile
}

func NewPolicy(cfg Config) *Policy { return &Policy{cfg: cfg} }

// Load reads chat-policy.json once; an error is returned so main can refuse to start on a bad file.
func (p *Policy) Load() error { return p.reload(true) }

func (p *Policy) reload(strict bool) error {
	path := p.cfg.PolicyPath
	if path == "" {
		return nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			p.mu.Lock()
			p.file, p.mtime = policyFile{}, time.Time{}
			p.mu.Unlock()
			return nil
		}
		return err
	}
	p.mu.Lock()
	same := fi.ModTime().Equal(p.mtime)
	p.mu.Unlock()
	if same {
		return nil
	}
	b, err := os.ReadFile(path)
	var f policyFile
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	if err == nil {
		err = f.validate(p.cfg)
	}
	if err != nil {
		if strict {
			return fmt.Errorf("%s: %w", path, err)
		}
		log.Printf("policy: %s: %v (keeping the last good policy)", path, err)
		p.mu.Lock()
		p.mtime = fi.ModTime() // do not log the same failure on every request
		p.mu.Unlock()
		return nil
	}
	p.mu.Lock()
	p.file, p.mtime = f, fi.ModTime()
	p.mu.Unlock()
	return nil
}

func (f policyFile) validate(cfg Config) error {
	check := func(where string, c filePolicy) error {
		if c.TZ != "" {
			if _, err := time.LoadLocation(c.TZ); err != nil {
				return fmt.Errorf("%s: unknown time zone %q", where, c.TZ)
			}
		}
		if w, set := c.window(); set && w != "" {
			if _, _, ok := parseWindow(w); !ok {
				return fmt.Errorf("%s: quiet must be HH:MM-HH:MM, or null for no quiet hours", where)
			}
		}
		switch c.Tier {
		case "", "exec", "team", "ops":
		default:
			return fmt.Errorf("%s: tier must be \"exec\", \"team\" or \"ops\"", where)
		}
		if b := c.BotPrefix; b != "" && (strings.TrimSpace(b) == "" || strings.ContainsAny(b, "\r\n") || utf8.RuneCountInString(b) > botPrefixMaxRunes) {
			return fmt.Errorf("%s: botPrefix must be a short label on one line (at most %d characters)", where, botPrefixMaxRunes)
		}
		for name, n := range map[string]*int{"unanswered": c.Unanswered, "proactiveUnanswered": c.ProactiveUnanswered,
			"proactivePerDay": c.ProactivePerDay} {
			if n != nil && (*n < 0 || *n > 1000) {
				return fmt.Errorf("%s: %s must be 0 (off) to 1000", where, name)
			}
		}
		for _, k := range c.StartKeys {
			if len(k) < 3 || !sendKeyOK(k) {
				return fmt.Errorf("%s: startKeys are the first letters of a key, at least 3", where)
			}
		}
		if c.OwnerLane != "" {
			lane := strings.TrimSpace(c.OwnerLane)
			if lane == "" || len(lane) > 80 || strings.ContainsAny(c.OwnerLane, "\r\n\t") {
				return fmt.Errorf("%s: owner_lane must be a single-line lane name (at most 80 characters)", where)
			}
			for _, r := range lane {
				if r < 0x20 || r == 0x7f {
					return fmt.Errorf("%s: owner_lane must not contain control characters", where)
				}
			}
		}
		return nil
	}
	if err := check("default", f.Default); err != nil {
		return err
	}
	if f.Default.Sandbox {
		return fmt.Errorf("default: sandbox is set on one group only the owner is in, never as the default")
	}
	if f.Default.InternalOps != nil && *f.Default.InternalOps {
		return fmt.Errorf("default: internalOps is set on an internal ops group, never as the default")
	}
	defClient := f.Default.Client != nil && *f.Default.Client
	defPartner := f.Default.PartnerOwned != nil && *f.Default.PartnerOwned
	for jid, c := range f.Chats { // the chat id is never named in an error
		if err := check("a chat entry", c); err != nil {
			return err
		}
		if c.Sandbox && !strings.HasSuffix(jid, "@g.us") {
			return fmt.Errorf("a chat entry: sandbox is for a group only the owner is in, never a 1:1 chat")
		}
		if c.InternalOps != nil && *c.InternalOps {
			if !strings.HasSuffix(jid, "@g.us") {
				return fmt.Errorf("a chat entry: internalOps is for an internal ops group, never a 1:1 chat")
			}
			effClient := inList(cfg.ClientChats, jid) || defClient || (c.Client != nil && *c.Client)
			effPartner := inList(cfg.PartnerOwnedChats, jid) || defPartner || (c.PartnerOwned != nil && *c.PartnerOwned)
			if effClient || effPartner {
				return fmt.Errorf("a chat entry: internalOps cannot be combined with client or partnerOwned")
			}
		}
	}
	return nil
}

// For is the policy of one chat.
func (p *Policy) For(chat string) ChatPolicy {
	p.reload(false)
	c := p.cfg
	var cr *compiledRules
	if p.rules != nil {
		cr = p.rules.Current()
	}
	hosts := c.linkHosts()
	if len(hosts) == 0 && cr != nil && len(cr.linkHosts) > 0 {
		hosts = cr.linkHosts
	}
	out := ChatPolicy{
		Client:       inList(c.ClientChats, chat),
		PartnerOwned: inList(c.PartnerOwnedChats, chat),
		LiveFreeze:   inList(c.LiveFreezeChats, chat),
		NoMoney:      inList(c.NoMoneyChats, chat),
		TZ:           c.TZ,
		Quiet:        c.Quiet,
		Hosts:        hosts,
		Prefix:       c.prefix(),
		Intro:        c.intro(),
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	apply := func(f filePolicy) {
		if f.Client != nil {
			out.Client = out.Client || *f.Client
		}
		if f.PartnerOwned != nil {
			out.PartnerOwned = out.PartnerOwned || *f.PartnerOwned
		}
		if f.LiveFreeze != nil {
			out.LiveFreeze = out.LiveFreeze || *f.LiveFreeze
		}
		if f.NoMoney != nil {
			out.NoMoney = out.NoMoney || *f.NoMoney
		}
		if f.HideIntro != nil {
			out.HideIntro = out.HideIntro || *f.HideIntro
		}
		if cr != nil && len(f.extraFlags) > 0 {
			for k, on := range f.extraFlags {
				if !on {
					continue
				}
				if alias, ok := cr.policyAliases[k]; ok {
					out.LiveFreeze = out.LiveFreeze || alias.LiveFreeze
					out.NoMoney = out.NoMoney || alias.NoMoney
					out.HideIntro = out.HideIntro || alias.HideIntro
				}
			}
		}
		if f.InternalOps != nil {
			out.InternalOps = out.InternalOps || *f.InternalOps
		}
		if f.Tier != "" {
			out.Tier = f.Tier
		}
		out.Sandbox = out.Sandbox || f.Sandbox
		if f.TZ != "" {
			out.TZ = f.TZ
		}
		if w, set := f.window(); set {
			out.Quiet = w
		}
		if len(f.LinkHosts) > 0 {
			out.Hosts = f.LinkHosts
		}
		if f.Prefix != "" {
			out.Prefix = f.Prefix
		}
		if f.BotPrefix != "" {
			out.BotPrefix = f.BotPrefix
		}
		if f.Unanswered != nil {
			out.Unanswered = ownLimit(*f.Unanswered)
		}
		if f.ProactiveUnanswered != nil {
			out.ProactiveUnanswered = ownLimit(*f.ProactiveUnanswered)
		}
		if f.ProactivePerDay != nil {
			out.ProactivePerDay = ownLimit(*f.ProactivePerDay)
		}
		if len(f.StartKeys) > 0 {
			out.StartKeys = f.StartKeys
		}
		if lane := strings.TrimSpace(f.OwnerLane); lane != "" {
			out.OwnerLane = lane
		}
	}
	apply(p.file.Default)
	if f, ok := p.file.Chats[chat]; ok {
		apply(f)
	}
	if out.Client || out.PartnerOwned {
		out.InternalOps = false
	}
	if out.PartnerOwned || out.LiveFreeze || out.HideIntro {
		// The intro names the agency: partner-owned and hideIntro chats wear only the plain label.
		out.Intro = ""
	}
	return out
}

// ownLimit stores a chat's own breaker limit: a positive number is the limit, 0 (the rule off in this chat) is kept as -1,
// so the zero value still means "the gateway's".
func ownLimit(n int) int {
	if n <= 0 {
		return -1
	}
	return n
}

// limitOr is a chat's own limit when it names one (0 when it turned the rule off), else the gateway's.
func limitOr(own, gateway int) int {
	switch {
	case own < 0:
		return 0
	case own > 0:
		return own
	}
	return gateway
}

// Location is the chat's own zone; UTC when none is set or it does not resolve.
func (c ChatPolicy) Location() *time.Location {
	if c.TZ != "" {
		if l, err := time.LoadLocation(c.TZ); err == nil {
			return l
		}
	}
	return time.UTC
}

func (c Config) prefix() string {
	if c.AgentPrefix == "" {
		return defaultPrefix
	}
	return c.AgentPrefix
}

// intro: the label of a chat's first agent post. WA_AGENT_INTRO=off turns it off.
func (c Config) intro() string {
	switch c.AgentIntro {
	case "":
		return defaultIntro
	case "off":
		return ""
	}
	return c.AgentIntro
}

func (c Config) linkHosts() []string {
	if len(c.LinkHosts) == 0 {
		return defaultLinkHosts
	}
	return c.LinkHosts
}

func (c Config) replyWindow() time.Duration {
	if c.ReplyWindow <= 0 {
		return 30 * time.Minute
	}
	return c.ReplyWindow
}

// stripPrefixes removes every label an agent's words may already carry, so none doubles and the gate sees only words.
func (c ChatPolicy) stripPrefixes(text string) string {
	t := strings.TrimLeft(text, " \t\r\n")
	for changed := true; changed; {
		changed = false
		for _, k := range append(append([]string{}, knownPrefixes...), c.Prefix, c.Intro, c.BotPrefix) {
			if k != "" && strings.HasPrefix(t, k) {
				t, changed = strings.TrimLeft(strings.TrimPrefix(t, k), " \t"), true
			}
		}
	}
	return t
}

// label puts the chat's label on bare words, once. first: the chat's first agent post, which wears the intro.
func (c ChatPolicy) label(bare string, first bool) string {
	pre := c.Prefix
	if first && c.Intro != "" {
		pre = c.Intro
	}
	return pre + bare
}

// labelFor is label for a send's voice: the bot's label when the chat has one and the send is an automatic answer (it
// never wears the intro: the bot's own mark says what it is), else the assistant's.
func (c ChatPolicy) labelFor(bare string, first bool, v Voice) string {
	if v == VoiceBot && c.BotPrefix != "" {
		return c.BotPrefix + bare
	}
	return c.label(bare, first)
}

// wornLabel is the label a stored agent message opens with (the longest that fits), so an edit keeps it; the chat's
// plain label when it wears none we know.
func (c ChatPolicy) wornLabel(text string) string {
	best := ""
	for _, k := range append(append([]string{}, knownPrefixes...), c.Prefix, c.Intro, c.BotPrefix) {
		if k != "" && strings.HasPrefix(text, k) && len(k) > len(best) {
			best = k
		}
	}
	if best == "" {
		return c.Prefix
	}
	return best
}

// hasAgentLabel: a message's words open with a label an agent wears (the legacy fallback for rows from before the
// ledger flag, and how another bot posting our label is kept from opening the breaker).
func hasAgentLabel(text string) bool {
	t := strings.TrimLeft(text, " \t\r\n")
	for _, k := range knownPrefixes {
		if strings.HasPrefix(t, strings.TrimRight(k, " ")) {
			return true
		}
	}
	return false
}
