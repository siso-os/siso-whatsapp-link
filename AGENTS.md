# siso-whatsapp-link

**In one line:** WhatsApp link gateway (whatsmeow) on an always-on Mac feeding an internal API and Rolodex.

Kind: tool (a command-line tool). `deploy/install-mini.sh` builds from this folder and installs the binary.
Every machine that sends to a client chat must have the private rules file at `~/.config/siso-secrets/whatsapp-rules.json` (mode `0600`, or `WA_RULES_FILE`).

## What it is

A single WhatsApp number, linked as one companion device (like WhatsApp Desktop) through
[whatsmeow](https://github.com/tulir/whatsmeow), on an always-on Mac mini (home IP). Consumers read it over the
tailnet and show the WhatsApp space; the Rolodex reads `/rolodex` (counts and dates, never bodies).

| File | Holds |
|---|---|
| `main.go` | config, secrets (Keychain, else 0600 files), listeners, the watchdog (restart on RSS > 600 MB or `WA_MAX_DOWN` (5 min) not connected, whatever `loggedIn` says (SM-06, `watchdog_test.go` replays the 8 Dec 165-minute stall); never while logged_out, banned, needs_qr, pairing or outdated, which need a person) |
| `link.go` | the whatsmeow client: pairing, events → store, LID → phone-number chat ids, media, mark-read, send (text and image; a sent message is stored as his own, since WhatsApp does not echo it back) |
| `media.go` | outgoing images: PNG or JPEG by their bytes, max 5 MB and 20 megapixels, decoded whole; the ImageMessage from whatsmeow's `Upload`, with a 96 px JPEG thumbnail |
| `store.go` | SQLite `messages.db`: chats, messages (text and raw proto sealed with AES-GCM), send ledger |
| `api.go` | the HTTP API (bearer token on every route but `/healthz`) |
| `transcribe.go` | voice notes → text: the `Transcriber` (whisper.cpp via ffmpeg, local only), the transcript route, refusals (415/413/503/502); transcripts sealed in `messages.db` `transcripts` |
| `soak.go` | the flight recorder: `soak.csv` in the data dir, one row a minute plus every state change (numbers only) |
| `soak/` | `chaos.sh` (kill -9, restart, freeze, pf network drop on the host, timed back to steady; results in `results/chaos.jsonl`) |
| `cli/siso-wa.mjs` | the CLI agents use to post in (and read) their agent group; installed by `deploy/install-cli.sh` as one file in `~/.local/lib/siso-wa/`, outside every git lane, run by `~/.local/bin/siso-wa` (never point the launcher at a lane: one was removed on 9 Dec and every siso-wa read and post failed); test `node --test cli/siso-wa.test.mjs` |
| `deploy/` | `install-mini.sh` (build, install, reload; carries the live switches), `install-cli.sh` (install siso-wa on this machine, or on another with `ssh <host> 'sh -s -- --file <siso-wa.mjs>' < deploy/install-cli.sh`; `--check` says what the launcher runs; test `node --test deploy/install-cli.test.mjs`), `bind-agent-chat.sh` (add an agent group to `WA_AGENT_CHATS` by exact name; test `deploy/bind-agent-chat.test.sh`, stubs only), `agent-env.sh` (copy the agent token to a laptop), `reopen-agent-chat.sh` (the owner's reopen of a held chat, by exact name among the agent's own chats), `scripts_test.go` (`go test ./deploy/`, no gateway build: every switch the installer writes is one it reads back, and the reopen script against a stand-in gateway) |

API: `GET /health` · `GET /qr` · `POST /pair` · `GET /chats[?archived=1]` · `GET /chats/{jid}/messages?before=&limit=` ·
`GET /chats/{jid}/messages/{id}/transcript` (agent token: its own chats only) · `POST /chats/{jid}/read` · `POST /chats/{jid}/send` (`{"text"}`, or `{"image": base64 PNG/JPEG, "caption"}`; optional `"replyTo"` id and idempotency `"key"`) · `POST /chats/{jid}/edit` (`{"id", "text"}`: an agent-sent text message, inside 15 minutes) · `POST /chats/{jid}/react` (`{"id", "emoji"}`) · `GET /media/{jid}/{id}[/thumb]` · `GET /search?q=[&chat=]` ·
`GET /rolodex` · `GET /events` (SSE pings: chat ids only) · `GET /soak?since=` (recorder rows).

Data on the mini: `~/Library/Application Support/siso-whatsapp-link/` (`session.db` = the link itself, `messages.db`),
API token in `api-token` (0600; the laptop copies it into its own Keychain as `siso-whatsapp-link-token`, account `siso`),
agent token in `agent-token` (0600, made on first start of 0.3; see below),
body key in the mini's login Keychain (`siso-whatsapp-link-body-key`, account `siso`; Keychain-protected).

## The agent chat (agents post here, and only here)

To let agents communicate in a shared group without asking the owner to forward messages manually, the gateway
enforces a narrow agent token limited to listed group chats, and every agent message is visibly labelled so readers
never mistake it for the owner typing.

- **The agent token** (`agent-token`, beside `api-token`) reaches only `GET /health` and, for the chats listed in
  `WA_AGENT_CHATS` (comma-separated jids in the launchd plist), `GET /chats/{jid}/messages`, `GET /chats/{jid}/messages/{id}/transcript` and `POST /chats/{jid}/send`.
  Every other route, and every other chat, answers 403. The API token keeps every route, as before.
- **0.8.0 (18 Dec 2026): `WA_AGENT_READ_ALL=1` lets agents read every chat, and never write in a personal one.**
  Agents can read private chats while never being allowed to post, reply, react, edit or mark-as-read in a personal
  chat. With the switch on (default off; `deploy/install-mini.sh` carries it), the agent token may use every read route for
  any chat: `GET /chats`, `GET /search`, `GET /chats/{jid}/messages` (with `before=` paging), the transcript, the polls,
  `GET /media/{jid}/{id}` and its thumb. None of them reaches the contact: no read receipt, no presence, no typing
  (`POST /chats/{jid}/read` stays API-token only). Writes do not widen: send, edit and react stay in `WA_AGENT_CHATS`, and
  the agent token is refused (403 `personal_chat`) on any write to a chat that is not a group (`@g.us`: a person's
  `@s.whatsapp.net` or `@lid`, a broadcast, a newsletter), **even one listed in `WA_AGENT_CHATS`**, at the route gate and
  again in `dispatch` (the outbox). A react-only DM (`WA_REACT_ONLY_CHATS`) therefore takes no agent reaction either. Tests:
  `read_all_test.go` (each read route on a personal chat, on and off; every write refused). `siso-wa chats [--limit N]
  [--q TEXT]`, `siso-wa read --with NAME|NUMBER [--limit N]` (pages back with `before=`, up to 5000) and
  `siso-wa media JID ID --out PATH` use it; with the switch off they exit 1 and say so.
- **Agent sends** need `WA_SEND=1` and a listed chat. The gateway prefixes the text, or an image's caption, with
  the chat's configured label (unless it already starts with it), and holds agent sends with the **runaway breaker**
  (0.5, `breaker.go`): per chat, at most `WA_AGENT_BURST` (8) in `WA_AGENT_BURST_WINDOW` (10m) → 429 with `retryAfterMs`;
  the same words to the same chat within 60 s → 409 with `duplicateOf`; `WA_BREAKER_UNANSWERED` (15; 0 = off, burst and
  duplicate still hold; older name `WA_AGENT_UNANSWERED`; 0.5.1) agent sends in a row with no answer from the chat → 429
  until a person there writes (since 0.6 only a real client message opens it: not a reaction, a sticker, the owner typing
  or time passing; since 0.7 the owner's reopen does too). Only sends that reached WhatsApp count. `WA_AGENT_SEND_PER_DAY`
  is an optional backstop (0 or unset: none). The 4 s / 30 an hour / 150 a day human pace still holds for every sender
  (it guards the phone number). Each send is marked in the send ledger (`sends.agent=1`, `sends.key` = the caller's
  idempotency key; chat id and message id, never the text). A send while the websocket is down waits up to 8 s for
  the reconnect, then answers **503 with `retryAfterMs`** and leaves no ledger row (it was 502, which callers filed as
  failed); the watchdog restarts a link down `WA_MAX_DOWN` (5m, was 15). `/health` shows `agentChats`,
  `agentSendsDay`, `agentSendPerDay`, `agentBreaker` and (0.7, below) `agentChatState`. `cli/siso-wa.mjs` keeps a client
  chat's sign-in guard strict on real credentials (labelled passwords, token-like values after token / secret / API key,
  OTP codes, keys, sign-in paths with params) while letting plain prose words through.
- **Labelled onboarding link delivery** (`WA_AGENT_ONBOARDING_CHATS`, `kind: "onboarding"`): explicit per-JID allowlist
  (may include a 1:1 client owner chat; never a react-only chat, broadcast or newsletter) permitting labelled text-only
  one-time onboarding/sign-in links on allowlisted `WA_LINK_HOSTS`. Requires an idempotency `key`, keeps mandatory `✦ `
  labelling, runaway breaker, short-card limits, 24 h dedupe, impersonation/partner/no-money/live-freeze/password/API-key
  scans, and zero-body logging. Refuses `proactive`, `reply`, images, `replyTo`, `edit` and `react` on personal chats, and
  refuses `kind: "onboarding"` on any chat not in `WA_AGENT_ONBOARDING_CHATS`. `siso-wa post --kind onboarding` skips link
  pre-fetching so one-time links are never consumed before delivery. Tests: `onboarding_test.go`, `cli/siso-wa.test.mjs`.
- **Replies and reactions** (0.5): `"replyTo": "<message id in this chat>"` makes a send quote that message.
  `POST /chats/{jid}/react` `{"id", "emoji"}` reacts; the agent token needs `WA_AGENT_REACT=1` (off by default: a
  reaction carries no label, so it shows as the owner's) and one of 👀 ✅ 👍 🙏 ⏳ 🚀 🔥 (or "" to clear).
- **Private safety rules (`rules.go`, `whatsapp-rules.json`)**: client-specific names, restricted brand terms, owner
  impersonation patterns, money-talk refusals, live-freeze rules, allowed link hosts, and locale-specific sign-in /
  banter / stop terms live outside the public repo in `~/.config/siso-secrets/whatsapp-rules.json` (mode `0600`, or
  `WA_RULES_FILE`). On a machine serving real chats (`WA_SEND=1` or any client/partner/freeze chat list set), a missing
  or broken rules file fails closed: the gateway refuses to start and refuses to send (`503 rules_unavailable`), and
  `siso-wa` refuses to send to client/partner chats. Legacy flags in `chat-policy.json` and legacy env vars can be
  mapped via `policyAliases` and `envAliases` in that private file.
- **Client Concierge v2 (0.6.0, 8 Dec 2026; tests in `gate_test.go`, `scan_test.go`, `breaker_test.go`, `react_only_test.go`).**
  - **The label is the gateway's** (`WA_AGENT_PREFIX`, default `"✦ "`; the first agent post in a chat opens with
    `"✦ SISO assistant · "` once, `WA_AGENT_INTRO=off` to skip; never in a partner-owned or `hideIntro` chat). Any label
    the caller typed is stripped so it shows once. Every message the gateway sends for the agent token carries `agent: true`
    in the read APIs, so no consumer has to guess from the words. `siso-wa read` and client-desk use the flag, with `✦`
    and `SISO agent:` as the fallback.
  - **Message types** (`gate.go`; `kind` on every agent send, a missing one counts as `proactive`).
    `proactive`: at most 500 characters and 6 non-empty lines, a stable `key` (`siso-wa post --kind proactive --key <what-it-says:v1>`),
    no developer talk (hashes, PR numbers, test counts, shell, stack traces), the same key or words once in 24 h, and in the chat's
    quiet hours (`WA_QUIET`, default 22:00-07:30, in the chat's own time zone `WA_TZ`/policy `tz`) it is **sealed in the outbox
    and answered 202 with `qid` and `notBefore`**, drained when the window ends. `quiet: null` in `chat-policy.json` (or `""`, `"off"`,
    or `quiet_hours`) means 24/7: nothing is held. `reply`: any hour, but only against a real client message in that same
    group within 30 minutes (`replyTo`, `WA_REPLY_WINDOW`), never banter, never longer than 700 characters (422 `reply_too_long`),
    and a client saying STOP ("turn this off", "stop the bot") pauses the agent in that chat (423 `chat_paused`) until
    `POST /chats/{jid}/unpause`.
  - **Server-side scan on every sender** (`scan.go`, the same rules as `cli/siso-wa.mjs`, proven equal by `testdata/scan-vectors.json`):
    secrets, logins, owner impersonation (from private rules), partner-owned brand terms (from private rules),
    optional per-chat money-talk refusal (`noMoney`), and optional release-hold claim refusal (`liveFreeze` while `WA_LIVE_FROZEN=1`).
  - **The breaker** (`breaker.go`): the unanswered count resets only on a real, non-agent client message (not a reaction, a bot, the
    owner, or an agent-labelled row), has no 24 h auto-reset, and `WA_AGENT_SEND_PER_DAY` defaults to 0. `WA_PROACTIVE_UNANSWERED` (3)
    holds a chat whose proactive posts nobody answered (0.7: off unless set; a daily rate replaced it, see 0.7.0 below).
  - **No react bypass**: `WA_REACT_ONLY_CHATS` still 403s agent sends in a personal chat, and `WA_AGENT_REACT=0` (default) is the one switch: with it off the agent token
    cannot react anywhere, not even in a personal chat (a reaction carries no label and reads as the owner's).
  - **Group admin** (`groupadmin.go`; main token only, `@g.us` only; the agent token and any 1:1 chat answer 403, a missing field 400):
    `POST /group/name` `{chat, name}`, `POST /group/topic` `{chat, topic}`, `POST /group/revoke` `{chat, message_id, sender?}`
    (an admin deleting a member's message names its author; with no `sender` the gateway looks it up). Tests: `api_test.go`.
  - **Polls** (`POST /group/poll` `{chat, question, options[2..12], selectable_count=1, key?}`; main **or** agent token, `@g.us` only,
    403 on a 1:1 chat; 400 on an empty or over-255-character question, fewer than 2 or more than 12 options, an empty or duplicate option,
    or a bad `selectable_count`). The agent token is fenced to its own agent groups and held to the same wall as its text: paused chat
    423, the server-side scan of the question and every option 422, quiet hours **425 with `notBefore`** (a poll is not queued), the
    breaker, the human pace, the label on the question, one ledger row (accounted as proactive). Tests: `api_test.go` `TestGroupPoll*`.
  - `siso-wa` allows only `https` links to hosts configured in `WA_LINK_HOSTS` (or `linkHosts` in `whatsapp-rules.json`), with no sign-in in them.
- **0.7.0 (9 Dec 2026): an edit, a bot label, a daily rate in place of the lock, an owner reopen, a self-only sandbox**
  (`edit.go`, `policy.go`, `breaker.go`; tests `edit_test.go`, `breaker_test.go`).
  - **Edit** `POST /chats/{jid}/edit` `{"id", "text"}` (main or agent token, `WA_SEND=1`): rewrites, in place, a text message
    **the agent token sent** in that chat (anything else: 404 `not_agent_message`; a picture or poll: 409 `not_text`). Only
    inside `editWindow` (15 minutes, WhatsApp's own; `/health` `gate.editWindowSec`): after it 409 `edit_window_closed` with
    `ageSec`, and the caller posts a follow-up that quotes the message instead. The message keeps the label it wore and its
    quote. For the agent token the new words pass the same wall as a send of that kind (paused chat 423, the scan 422,
    a reply's 700 characters, a card's 500 characters / 6 lines / no jargon) and the human pace (429 `too fast`); the same
    words again answer 200 `unchanged`. An edit is in the send ledger as kind `edit` and never counts toward the breaker.
  - **Voice** (`"voice": "card" | "bot"` on a send; a `reply` defaults to `bot`, everything else to `card`): with
    `"botPrefix": "🤖 "` in a chat's policy (one line, 16 characters at most) a `bot` send wears that label instead of the
    chat's `✦`. `✦` stays the mark of a card someone chose to send; `🤖` marks the automatic lines (the desk's task
    markers and replies). A chat with no `botPrefix` keeps its one label. Both are stripped from typed text and both mark a
    row as the agent's. `siso-wa post --voice bot`.
  - **The breaker** is derived from three separate purposes: *Attention* — an unprompted post costs an interruption
    whether or not it is answered, so it is held to a **rate, not a lock**: `WA_PROACTIVE_PER_DAY` (4) proactive posts to
    one chat in any 24 h, then 429 `rule: day` with `retryAfterMs` (the moment the oldest leaves the window); a `reply` is
    never counted. *A loop*: burst and duplicate, unchanged. *Nobody there*: `WA_BREAKER_UNANSWERED` agent messages in a
    row with no person writing, 429 `rule: unanswered`, until a person writes or the owner reopens it. The older
    "3 proactive in a row" lock (`WA_PROACTIVE_UNANSWERED`) is **off unless set**. Every breaker 429 names its `rule`.
  - **Per-chat limits**: `"proactivePerDay"`, `"unanswered"` and `"proactiveUnanswered"` in a chat's policy (0..1000; 0
    turns that rule off in that chat only; absent: the gateway's). An owner's update channel that is read and tapped but
    seldom written in takes a higher daily number and a long `unanswered`; a client's group a low one.
  - **Owner reopen** `POST /chats/{jid}/reopen` `{"why": "<8 to 200 characters>"}` (**main token only**, an agent chat
    only): the unanswered run and the day's count start again from now. Once per chat in 24 h (429 `reopen_limit`), so
    a loop cannot use it as a way round; burst, duplicate and the human pace are untouched; a client's "stop" is not
    lifted by it (that is `unpause`). One row per reopen in `agent_reopen` (when, why); `/health` shows `reopenedAt`.
    On the Mini: `deploy/reopen-agent-chat.sh "<exact group name>" "<why>"`.
  - **A revoked post stops counting**: `POST /group/revoke` now marks the store itself (WhatsApp does not echo our own
    revoke): the message reads as deleted, its words go, and its ledger row (`sends.revoked`) no longer counts toward the
    unanswered run or the day's limit. The burst rule still counts it (that one is about what went over the wire).
  - **`/health` `agentChatState`**: per agent chat `unanswered`/`unansweredLimit`, `day`/`dayLimit`, `held` (`all` or
    `proactive`), `heldBy` (`unanswered`, `day`, `proactive_unanswered`), `opensAt`, `paused`, `lastClient`, `reopenedAt`:
    numbers and times only. `siso-wa health` prints one line per held or paused chat with what opens it.
  - **No company word in a partner/hideIntro chat's label**: a chat with `"hideIntro": true`, `"partnerOwned": true`, or
    `"liveFreeze": true` never wears the first-post intro (`✦ SISO assistant · `): its labels are the two marks alone.
  - **Sandbox** (`"sandbox": true`, a named `@g.us` chat only, never `default`): a group only the owner is in. Typed
    messages there count as a client's (for the reply gate, the banter and stop checks and the breaker), so the whole
    reply / task / edit path is drilled end to end with no client in the room. An agent-labelled row never counts.
  - **`siso-wa`**: `poll --key KEY "<question>" "<option>" "<option>"...` (the agent token's `POST /group/poll`; a 429
    `too fast` is waited out; quiet hours exit 75), `edit ID "<text>"` (exit 3 when the window has closed), `post --voice
    card|bot`, `read --ids` (each line starts with its message id, for `--reply-to` and `edit`); `--chat JID` is in `--help`.
  - The compiled binary is never committed: `.gitignore` and the `TestNoCompiledBinaryInTheTree` guard.
- **Bind a group** once created (named exactly, e.g. `HOUSE · Øresund Bakery`):
  `WA_HOST=<host> deploy/bind-agent-chat.sh "HOUSE · Øresund Bakery"` (add `--dry-run` to look only). It matches the name
  exactly on the mini, prints only `<jid> <name>` for that one group, fails on none or several, and **adds** the jid to
  `WA_AGENT_CHATS`: every chat already bound stays bound and shows only as a count, and `--replace` makes it the only one.
  It writes only when the plist and the running job list the same chats, keeps the old plist as `.bak-<time>-bind`, reloads
  the job and checks that `/health` lists the new set, putting the old plist back if not.
- **Images** (0.4): `{"image": "<base64>", "caption": "..."}` on the same route, so the same gate, label, ceilings and
  ledger apply. PNG or JPEG only, judged by the bytes (a GIF, an SVG or a truncated file answers 415), at most 5 MB and
  20 megapixels (413), caption at most 1024 characters (400).
- **Agents use `siso-wa`**: `siso-wa health`, `siso-wa post "<text>"` (prints the message id),
  `siso-wa post --image FILE [--caption TEXT]` (checks type and size before it sends),
  `siso-wa read [--limit N]` (recent replies). It reads `WA_URL` and `WA_AGENT_TOKEN` from
  `~/.config/siso-secrets/whatsapp-agent.env` (0600, written by `deploy/agent-env.sh`), and safety rules from
  `~/.config/siso-secrets/whatsapp-rules.json` (0600, or `WA_RULES_FILE`). With no chat bound it says
  "no agent chat bound yet: run deploy/bind-agent-chat.sh" and exits 2.
- **Deploys keep the switches:** `deploy/install-mini.sh` copies the running job's `WA_SEND`, `WA_READ_RECEIPTS` and
  `WA_AGENT_CHATS` into the new plist unless you set one yourself, so a deploy never silently flips sending.

## Rules

- Never log, print, commit or report message bodies or contact numbers. Tests use fixtures; reports use counts.
- Read receipts (`WA_READ_RECEIPTS=1`) are **off**; they turn on only when the owner says so. Sending (`WA_SEND=1`) is on
  only by explicit operator choice; with the API token a send is one message the owner wrote or approved, rate-limited
  (4 s apart, 30/h, 150/day), to an existing chat.
- Agents never write in a personal chat (0.8: enforced by the gateway, whatever `WA_AGENT_CHATS` says); they may read
  one only with `WA_AGENT_READ_ALL=1`, and reading never sends a receipt, presence or typing.
- Agents post only in the chats in `WA_AGENT_CHATS`, with the agent token, labelled, within the runaway breaker.
  Never with the API token, never to any other chat, never as if the owner typed it.
- No status reads: status broadcasts and newsletters are dropped at the door.
- Linking is the owner's QR scan, nothing before it.
