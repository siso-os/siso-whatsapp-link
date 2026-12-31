package main

// siso-whatsapp-link: WhatsApp, linked as one companion device on an always-on box, served
// over the tailnet. See AGENTS.md for why it is shaped this way.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const version = "0.8.0"

type Config struct {
	DataDir        string
	Listen         []string
	Token          string
	AgentToken     string   // the narrow token: /health, and read+send in AgentChats only (api.go agentScope)
	AgentChats           []string // WA_AGENT_CHATS: the chats the agent token may read and post in (exact jids)
	AgentOnboardingChats []string // WA_AGENT_ONBOARDING_CHATS: explicit JIDs (may include a 1:1 owner chat) for labelled kind:"onboarding" links only
	ReactOnlyChats       []string // WA_REACT_ONLY_CHATS: personal 1:1 chats where the agent token may only react, never send
	AgentReadAll   bool     // WA_AGENT_READ_ALL=1: the agent token may use every read route for any chat (0.8; writes stay in AgentChats, groups only)
	AgentPerDay    int      // WA_AGENT_SEND_PER_DAY: an optional backstop on agent sends a rolling day (0, the default: none)
	SendEnabled    bool
	ReadReceipts   bool
	MemLimitMB     int
	MaxRSSMB       int
	MaxDownFor     time.Duration
	// The agent token's runaway breaker (breaker.go), in place of a flat daily cap: a client who is talking gets every
	// answer, a loop is stopped. Zero values take the defaults.
	AgentBurst          int           // WA_AGENT_BURST: agent sends to one chat within AgentBurstFor (default 8)
	AgentBurstFor       time.Duration // WA_AGENT_BURST_WINDOW (default 10m)
	AgentUnanswered     int           // WA_BREAKER_UNANSWERED (older: WA_AGENT_UNANSWERED): sends in a row with no answer (0 unset: 15; -1: off)
	AgentReact          bool          // WA_AGENT_REACT=1: the agent token may react (a reaction carries no label; off by default, and no chat is an exception)
	ProactiveUnanswered int           // WA_PROACTIVE_UNANSWERED: proactive messages in a row with no client message between (0 unset or -1: off since 0.7)
	ProactivePerDay     int           // WA_PROACTIVE_PER_DAY: unprompted posts one chat gets in any 24 h (0 unset: 4; -1: off)
	// 0.6: the label, the message-type gate and the server-side scan (policy.go, gate.go, scan.go).
	AgentPrefix       string        // WA_AGENT_PREFIX: the label on every agent message (default "✦ ")
	AgentIntro        string        // WA_AGENT_INTRO: the label on a chat's first agent message (default "✦ SISO assistant · "; "off": none)
	TZ                string        // WA_TZ: a chat's time zone when its policy names none (default Asia/Ho_Chi_Minh)
	Quiet             string        // WA_QUIET: "HH:MM-HH:MM" local window in which a proactive message waits ("" none; tests leave it empty)
	ReplyWindow       time.Duration // WA_REPLY_WINDOW: how old a client message may be and still be answered (default 30m)
	ClientChats       []string      // WA_CLIENT_CHATS: a client's chats: links, IPs, emails, keys and sign-ins are refused in them
	PartnerOwnedChats []string      // WA_PARTNER_OWNED_CHATS: a partner's own clients: configured agency brand terms are refused in them
	LiveFreezeChats   []string      // WA_LIVE_FREEZE_CHATS: chats under a release hold while WA_LIVE_FROZEN=1
	NoMoneyChats      []string      // WA_NO_MONEY_CHATS: chats where money-talk terms are refused
	LiveFrozen        bool          // WA_LIVE_FROZEN=1 (release hold active)
	BotSenders        []string      // WA_BOT_SENDERS: other bots' ids in a group: what they write never counts as a client answering
	LinkHosts         []string      // WA_LINK_HOSTS: hosts a client's chat may get links to (falls back to rules.json linkHosts)
	PolicyPath        string        // WA_CHAT_POLICY: chat-policy.json (default <data>/chat-policy.json)
	RulesPath         string        // WA_RULES_FILE: private safety rules JSON (default <data>/whatsapp-rules.json or ~/.config/siso-secrets/whatsapp-rules.json)
	RequireRules      bool          // true on a machine serving real chats: missing/broken rules file refuses to start and send
	ConnectWait       time.Duration // how long a send waits for a dropped link to come back before 503 (default 8s)
}

// envInt and envDuration read a number or a Go duration ("10m"); empty or invalid is def.
func envInt(k string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k))); err == nil && n > 0 {
		return n
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv(k))); err == nil && d > 0 {
		return d
	}
	return def
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// secret returns a 32-byte hex secret: from the macOS Keychain when available (service name given), otherwise from a
// 0600 file in the data dir. Created on first run. The value is never printed.
func secret(dataDir, service, file string) (string, error) {
	if service != "" && runtime.GOOS == "darwin" && os.Getenv("WA_NO_KEYCHAIN") == "" {
		out, err := exec.Command("security", "find-generic-password", "-s", service, "-a", "siso", "-w").Output()
		if err == nil && len(strings.TrimSpace(string(out))) == 64 {
			return strings.TrimSpace(string(out)), nil
		}
		v := newHex()
		if err := exec.Command("security", "add-generic-password", "-U", "-s", service, "-a", "siso", "-w", v).Run(); err == nil {
			if chk, err := exec.Command("security", "find-generic-password", "-s", service, "-a", "siso", "-w").Output(); err == nil && strings.TrimSpace(string(chk)) == v {
				return v, nil
			}
		}
		log.Printf("secret %s: keychain unavailable, using a 0600 file", service)
	}
	p := filepath.Join(dataDir, file)
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) == 64 {
		return strings.TrimSpace(string(b)), nil
	}
	v := newHex()
	return v, os.WriteFile(p, []byte(v+"\n"), 0o600)
}

// splitList turns "a, b,,c" into [a b c]: trimmed, no empties, never nil.
func splitList(v string) []string {
	out := []string{}
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func newHex() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

const hubRingSize = 256

type Event struct {
	Type   string `json:"type"`
	Chat   string `json:"chat,omitempty"`
	PollID string `json:"pollId,omitempty"`
	Seq    uint64 `json:"seq,omitempty"`
}

type Hub struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
	seq  uint64
	ring [hubRingSize]Event
	used int
}

func NewHub() *Hub { return &Hub{subs: map[chan Event]struct{}{}} }

func (h *Hub) Subscribe() chan Event {
	ch, _, _ := h.SubscribeFrom(0)
	return ch
}

// SubscribeFrom subscribes to live events and atomically snapshots any buffered events after lastSeq.
// gap is true if lastSeq fell behind the bounded 256-event ring (or exceeded the current sequence after a restart).
func (h *Hub) SubscribeFrom(lastSeq uint64) (ch chan Event, backlog []Event, gap bool) {
	ch = make(chan Event, 64)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subs[ch] = struct{}{}
	if lastSeq == 0 {
		return ch, nil, false
	}
	if h.used == 0 || lastSeq > h.seq {
		return ch, nil, lastSeq > h.seq
	}
	oldest := h.seq - uint64(h.used) + 1
	if lastSeq < oldest-1 {
		gap = true
	}
	if lastSeq < h.seq {
		start := lastSeq + 1
		if start < oldest {
			start = oldest
		}
		backlog = make([]Event, 0, int(h.seq-start+1))
		for s := start; s <= h.seq; s++ {
			backlog = append(backlog, h.ring[int((s-1)%hubRingSize)])
		}
	}
	return ch, backlog, gap
}

func (h *Hub) Unsubscribe(ch chan Event) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func (h *Hub) Publish(e Event) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	e.Seq = h.seq
	h.ring[int((h.seq-1)%hubRingSize)] = e
	if h.used < hubRingSize {
		h.used++
	}
	for ch := range h.subs {
		select {
		case ch <- e:
		default: // a slow reader misses a live push and replays via Last-Event-ID or refetches
		}
	}
}

// Validate the full list before starting any listener, including on mixed configurations.
func listenAddresses(raw string, localOnly bool) ([]string, error) {
	addrs := strings.Split(raw, ",")
	for i, addr := range addrs {
		addrs[i] = strings.TrimSpace(addr)
		if !localOnly {
			continue
		}
		host, port, err := net.SplitHostPort(addrs[i])
		if err != nil || (host != "127.0.0.1" && host != "::1" && host != "localhost") {
			return nil, fmt.Errorf("--local-only: listener %d must use 127.0.0.1, [::1] or localhost with a port", i+1)
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, fmt.Errorf("--local-only: listener %d requires a numeric port from 0 to 65535", i+1)
		}
		if host == "localhost" {
			host = "127.0.0.1" // Never rely on hostname resolution for the loopback guarantee.
		}
		addrs[i] = net.JoinHostPort(host, port)
	}
	return addrs, nil
}

func main() {
	home, _ := os.UserHomeDir()
	dataDir := flag.String("data", env("WA_DATA_DIR", filepath.Join(home, "Library/Application Support/siso-whatsapp-link")), "data directory")
	listen := flag.String("listen", env("WA_LISTEN", "127.0.0.1:5480"), "comma-separated listen addresses")
	localOnly := flag.Bool("local-only", false, "restrict every HTTP listener to 127.0.0.1, [::1] or localhost")
	printToken := flag.Bool("print-token-path", false, "print where the API token lives, then exit")
	flag.Parse()

	addrs, err := listenAddresses(*listen, *localOnly)
	if err != nil {
		log.Fatal(err)
	}
	cfg := Config{DataDir: *dataDir, Listen: addrs,
		SendEnabled: env("WA_SEND", "0") == "1", ReadReceipts: env("WA_READ_RECEIPTS", "0") == "1",
		MemLimitMB: 200, MaxRSSMB: 600, MaxDownFor: envDuration("WA_MAX_DOWN", 5*time.Minute)}
	syscall.Umask(0o077) // the session and the store are his account: owner-only, always
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	os.Chmod(cfg.DataDir, 0o700)
	if *printToken {
		log.Printf("token: %s/api-token (0600); agent token: %s/agent-token (0600)", cfg.DataDir, cfg.DataDir)
		return
	}
	debug.SetMemoryLimit(int64(cfg.MemLimitMB) << 20)

	// The API token is a network credential the laptop must copy over ssh, which cannot read the login Keychain, so it
	// lives in a 0600 file. The body key (what protects the store at rest) stays in the Keychain.
	tok, err := secret(cfg.DataDir, "", "api-token")
	if err != nil {
		log.Fatal("token: ", err)
	}
	cfg.Token = tok
	// The agent token is a second, narrower credential (agents post only in the agent group, labelled). Same 0600
	// file shape beside api-token, made on first start.
	agentTok, err := secret(cfg.DataDir, "", "agent-token")
	if err != nil {
		log.Fatal("agent token: ", err)
	}
	if agentTok == tok {
		log.Fatal("agent token: equals the API token; remove agent-token and restart")
	}
	cfg.AgentToken = agentTok
	cfg.AgentChats = splitList(env("WA_AGENT_CHATS", ""))
	cfg.AgentOnboardingChats = splitList(env("WA_AGENT_ONBOARDING_CHATS", ""))
	cfg.AgentReadAll = env("WA_AGENT_READ_ALL", "0") == "1"
	cfg.AgentPerDay = agentPerDay(env("WA_AGENT_SEND_PER_DAY", ""))
	cfg.AgentBurst = envInt("WA_AGENT_BURST", 0)
	cfg.AgentBurstFor = envDuration("WA_AGENT_BURST_WINDOW", 0)
	cfg.AgentUnanswered = parseUnanswered(os.Getenv("WA_BREAKER_UNANSWERED"), os.Getenv("WA_AGENT_UNANSWERED"))
	cfg.ReactOnlyChats = splitList(env("WA_REACT_ONLY_CHATS", ""))
	cfg.AgentReact = env("WA_AGENT_REACT", "0") == "1" // the older WA_ALLOW_REACT alias is gone: one switch
	cfg.ProactiveUnanswered = parseUnanswered(os.Getenv("WA_PROACTIVE_UNANSWERED"))
	cfg.ProactivePerDay = parseUnanswered(os.Getenv("WA_PROACTIVE_PER_DAY"))
	cfg.AgentPrefix = os.Getenv("WA_AGENT_PREFIX")
	cfg.AgentIntro = os.Getenv("WA_AGENT_INTRO")
	cfg.TZ = env("WA_TZ", defaultTZ)
	cfg.Quiet = env("WA_QUIET", defaultQuiet)
	if v, ok := os.LookupEnv("WA_QUIET"); ok && strings.TrimSpace(v) == "" {
		cfg.Quiet = "" // set and empty: no quiet window
	}
	cfg.ReplyWindow = envDuration("WA_REPLY_WINDOW", 0)
	cfg.ClientChats = splitList(env("WA_CLIENT_CHATS", ""))
	cfg.PartnerOwnedChats = splitList(env("WA_PARTNER_OWNED_CHATS", ""))
	cfg.LiveFreezeChats = splitList(env("WA_LIVE_FREEZE_CHATS", ""))
	cfg.NoMoneyChats = splitList(env("WA_NO_MONEY_CHATS", ""))
	cfg.LiveFrozen = env("WA_LIVE_FROZEN", "0") == "1"
	cfg.BotSenders = splitList(env("WA_BOT_SENDERS", ""))
	cfg.LinkHosts = splitList(env("WA_LINK_HOSTS", ""))
	cfg.PolicyPath = env("WA_CHAT_POLICY", filepath.Join(cfg.DataDir, "chat-policy.json"))
	cfg.RulesPath = resolveRulesPath(cfg.DataDir, home)
	cfg.RequireRules = cfg.SendEnabled || len(cfg.ClientChats) > 0 || len(cfg.PartnerOwnedChats) > 0 || len(cfg.LiveFreezeChats) > 0 || len(cfg.NoMoneyChats) > 0 || len(cfg.AgentOnboardingChats) > 0
	rules := NewRulesStore(cfg.RulesPath, cfg.RequireRules)
	if err := rules.Load(); err != nil {
		log.Fatal("rules: ", err)
	}
	cr := rules.Current()
	if len(cfg.LiveFreezeChats) == 0 && cr.envAliases.LiveFreezeChats != "" {
		cfg.LiveFreezeChats = splitList(env(cr.envAliases.LiveFreezeChats, ""))
	}
	if os.Getenv("WA_LIVE_FROZEN") == "" && cr.envAliases.LiveFrozen != "" {
		cfg.LiveFrozen = env(cr.envAliases.LiveFrozen, "0") == "1"
	}
	if len(cfg.LinkHosts) == 0 && len(cr.linkHosts) > 0 {
		cfg.LinkHosts = append([]string{}, cr.linkHosts...)
	}
	if _, err := time.LoadLocation(cfg.TZ); err != nil {
		log.Fatalf("WA_TZ: unknown time zone %q", cfg.TZ)
	}
	if cfg.Quiet != "" {
		if _, _, ok := parseWindow(cfg.Quiet); !ok {
			log.Fatalf("WA_QUIET: %q is not HH:MM-HH:MM", cfg.Quiet)
		}
	}
	keyHex, err := secret(cfg.DataDir, "siso-whatsapp-link-body-key", "body-key")
	if err != nil {
		log.Fatal("body key: ", err)
	}
	key, _ := hex.DecodeString(keyHex)

	st, err := OpenStore(filepath.Join(cfg.DataDir, "messages.db"), key)
	if err != nil {
		log.Fatal("store: ", err)
	}
	hub := NewHub()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	link, err := NewLink(ctx, cfg, st, hub)
	if err != nil {
		log.Fatal("link: ", err)
	}
	soak := NewSoak(cfg.DataDir, time.Now())
	link.soak = soak
	if err := link.Start(); err != nil {
		log.Printf("connect: %v (auto-reconnect continues)", err)
	}

	api := NewAPI(cfg, st, link, hub)
	api.rules = rules
	api.policy.rules = rules
	if err := api.policy.Load(); err != nil { // a bad chat-policy.json at start is fatal; a bad reload keeps the last good one
		log.Fatal("policy: ", err)
	}
	link.onInbound = api.OnInbound
	go api.RunOutbox(ctx)
	api.soak = soak
	tr := newWhisperCpp(cfg.DataDir)
	api.tr = tr
	if err := tr.Ready(); err != nil {
		log.Printf("transcripts: %v (GET .../transcript answers 503)", err)
	}
	soakDone := make(chan struct{})
	go func() { soak.Run(ctx, link, st, hub, time.Minute); close(soakDone) }()
	srv := newServer(api)
	for _, addr := range cfg.Listen {
		go func() {
			for {
				ln, err := net.Listen("tcp", addr)
				if err != nil {
					// The tailnet address may come up after us at boot; keep trying rather than die.
					log.Printf("listen %s: %v (retrying)", addr, err)
					time.Sleep(15 * time.Second)
					continue
				}
				log.Printf("listening on %s", addr)
				if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					log.Printf("serve %s: %v", addr, err)
				}
				return
			}
		}()
	}
	go watchdog(ctx, cfg, link, stop)
	log.Printf("siso-whatsapp-link %s up (send=%v receipts=%v agentChats=%d agentReadAll=%v)", version, cfg.SendEnabled, cfg.ReadReceipts, len(cfg.AgentChats), cfg.AgentReadAll)
	<-ctx.Done()
	log.Printf("shutting down")
	select { // let the recorder write its stop row before the store closes
	case <-soakDone:
	case <-time.After(3 * time.Second):
	}
	sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
	srv.Shutdown(sctx)
	c()
	link.Close()
	st.Close()
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// newServer builds the HTTP server. Shutdown waits for open requests, and an /events stream never ends by itself, so
// it is told to end; other requests (a send in flight) still get to finish.
func newServer(api *API) *http.Server {
	srv := &http.Server{Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second}
	srv.RegisterOnShutdown(sync.OnceFunc(func() { close(api.closing) }))
	return srv
}

var exitCode int

// downWatch decides when a link that is not connected has been down long enough to restart. SM-06: it used to count
// only `LoggedIn && !Connected`, so a first connect that failed after a reboot (state connecting, loggedIn=false,
// connected=false) was never counted and the gateway sat there for 165 minutes on 8 Dec 2026. Now any link that is not
// connected counts, whatever LoggedIn says, except the states where a restart cannot help and only a person can: an
// unlinked phone (logged_out), a ban, no device yet or a QR to scan (needs_qr, pairing), or a library too old
// (outdated). Those clear the clock, so a gateway waiting for a human is never restarted in a loop. A restart is at
// most one per `max`, because the fresh process starts a new clock.
type downWatch struct{ since time.Time }

func watchdogHolds(state string) bool {
	switch state {
	case "logged_out", "banned", "needs_qr", "pairing", "outdated":
		return true
	}
	return false
}

// observe is one look at the link at time `now`; it returns true when the process should restart.
func (d *downWatch) observe(s LinkStatus, now time.Time, max time.Duration) bool {
	if s.Connected || watchdogHolds(s.State) {
		d.since = time.Time{}
		return false
	}
	if d.since.IsZero() {
		d.since = now
		return false
	}
	return now.Sub(d.since) >= max
}

// statusSource is the one thing the watchdog reads from the link.
type statusSource interface{ Status() LinkStatus }

// watchdog exits (launchd restarts us) when memory runs away or the link stays down too long: a fresh process is the
// most reliable reconnect there is.
func watchdog(ctx context.Context, cfg Config, link statusSource, stop context.CancelFunc) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	var down downWatch
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if mb := rssMB(); mb > cfg.MaxRSSMB {
			log.Printf("watchdog: memory %d MB over %d, restarting", mb, cfg.MaxRSSMB)
			exitCode = 3
			stop()
			return
		}
		s := link.Status()
		if down.observe(s, time.Now(), cfg.MaxDownFor) {
			log.Printf("watchdog: down for %s (state %s, loggedIn=%v), restarting", time.Since(down.since).Round(time.Second), s.State, s.LoggedIn)
			exitCode = 4
			stop()
			return
		}
	}
}
