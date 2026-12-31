#!/usr/bin/env node
// siso-wa: SISO agents post into the agent WhatsApp groups (and read them) through the gateway on the Mac mini.
// It holds the agent token only, which the gateway limits to /health and the chats in WA_AGENT_CHATS; every send is
// labelled by the gateway ("✦ " by default, "🤖 " for an automatic answer where the chat names one; callers never type
// the label), gated by kind (proactive or reply, quiet hours,
// jargon, banter, stop: gateway 0.6) and held by its runaway breaker (a burst per chat, a duplicate, too many unanswered
// posts), not a daily cap. Agents post only in the agent group, labelled, so no one mistakes them for the owner typing;
// in a personal 1:1 chat the gateway never lets them post or react.
//
//   siso-wa health                 is the link connected; which chat is bound; agent sends today; the breaker
//   siso-wa post [--kind proactive|reply] "<text>"
//                                  post to the bound agent chat (text "-" reads stdin); prints the message id.
//                                  --kind proactive (the default): the agent speaks first. Needs --key (a stable name for what
//                                    it says, e.g. wave-4-shipped:v1: the same key never posts twice, from any run), at most
//                                    500 characters and 6 lines, no hashes, PR numbers or test counts. In the chat's quiet
//                                    hours (22:00-07:30 its own time) the gateway queues it (202) and sends it in the morning.
//                                  --kind reply --reply-to ID: the agent answers a real client message of the last 30 min
//                                    (at any hour); at most 700 characters, else publish a Brief page and reply with the link.
//                                    Banter gets no reply; a stop request pauses the chat until the owner lifts it.
//   siso-wa post --image FILE [--caption TEXT]
//                                  post a PNG or JPEG (max 5 MB) with a caption (labelled too; "-" reads stdin)
//     --reply-to ID                quote that message of the chat (the client sees which ask it answers)
//     --key KEY                    idempotency key (a draft id): a retry, even from another run, never posts twice
//     --voice card|bot             which of the chat's two labels it wears (gateway 0.7): "card", the assistant's "✦", for
//                                  something a person or an owner thread chose to send; "bot" ("🤖" where the chat's policy
//                                  names one) for an automatic answer or a task marker. A reply is the bot's by default.
//   siso-wa poll --key KEY "<question>" "<option>" "<option>" [...]
//                                  a native WhatsApp poll in the agent group (2 to 12 options, one tap answers); held to the
//                                  same wall as a proactive post. In the chat's quiet hours it is not queued: exit 75.
//   siso-wa edit ID "<text>"       change the words of a message an agent sent, in place (WhatsApp shows "Edited", nobody
//                                  is notified again). Only for 15 minutes after the send: after that it exits 3 and the
//                                  caller posts a follow-up with --reply-to instead.
//   siso-wa react ID EMOJI         react to a message (👀 ✅ 👍 🙏 ⏳ 🚀 🔥; "" takes it off); also --msg ID --emoji EMOJI.
//                                  Off for agents (gateway WA_AGENT_REACT=0, no exception for any chat): a reaction carries no
//                                  label and reads as the account owner's own.
//   siso-wa read [--limit N] [--ids]
//                                  that chat's recent messages, oldest first (for reading replies); --ids puts each
//                                  message's id first, for --reply-to and edit
//   --chat JID                     which bound agent chat (needed when more than one is bound; health lists them)
//   --json                         raw gateway JSON (health, read, chats)
//
// Reading any chat (gateway 0.8, WA_AGENT_READ_ALL=1 on the mini; off, these answer 403). Read only: nothing here sends a
// read receipt, presence or typing, and the gateway refuses every agent write to a personal chat.
//   siso-wa chats [--limit N] [--q TEXT]
//                                  the chat list, newest first (archived ones too): id, group or person, last message, unread,
//                                  name; --q keeps the chats whose name or id holds TEXT
//   siso-wa read --with NAME|NUMBER [--limit N] [--ids]
//                                  any chat, found by its name (exact, else the only one that holds it) or its number; pages
//                                  back with before= until it has N messages (up to 5000), oldest first
//   siso-wa media JID ID --out PATH
//                                  a message's photo, voice note, video, document or sticker, written to PATH (0600; never
//                                  over an existing file)
//
// A send the link could not make yet is retried, never dropped: no answer, 503 (the link is reconnecting), 504, a 502
// that says the websocket is not connected, and 429 "too fast" wait and try again (2, 5, 10, 20, 40 s by default;
// SISO_WA_RETRY_MS="ms,ms,..." sets the waits, "" none), with the same key each time. When they run out, or the gateway
// says to wait longer (the burst breaker), it exits 75 (EX_TEMPFAIL): a relay keeps the draft queued and tries again
// later. A refusal that needs a person (the runaway breaker, a bad link, a 4xx) exits 1. A duplicate (409) prints the
// id already sent and exits 0.
//
// A client's chat is kept clean: a post (or caption) to a chat named in WA_CLIENT_CHATS that holds an IP address, an
// email, a key or a sign-in, any restricted brand term configured in the private rules file, or a link that is not on
// WA_LINK_HOSTS is refused before it leaves this machine, and says which (never the value). A link goes only when it is
// https, its host is on WA_LINK_HOSTS (or rules.json linkHosts) and nothing in it could carry a sign-in: no sign-in path
// (/invite, /login ...) with anything after it, no token, code, key, sig or password in its query or #fragment, no long
// random string, no port, no user:password@.
//
// Every post, to any chat, has its https links opened first (two tries, 10 s each). One that does not answer, or answers
// 404, 410 or 5xx, refuses the whole post (exit 1) and names the link. A page behind a login counts as open.
//
// Config: ~/.config/siso-secrets/whatsapp-agent.env (0600, written by deploy/agent-env.sh): WA_URL, WA_AGENT_TOKEN,
// WA_CLIENT_CHATS (optional, comma-separated jids: the bound chats that belong to a client), WA_LINK_HOSTS
// (optional, comma-separated hosts a client's chat may get links to, each with its subdomains; falls back to rules.json),
// WA_PARTNER_OWNED_CHATS (optional: a partner's own clients' chats, where partnerBrandTerms from rules.json are refused),
// and WA_RULES_FILE (optional: private safety rules JSON; default ~/.config/siso-secrets/whatsapp-rules.json, mode 0600).
// Missing or broken rules on a client/partner send fail closed (exit 1).
// SISO_WA_ENV points at another env file. Exit codes: 0 ok (or a duplicate already sent), 1 error or refused, 2 no agent
// chat bound, 3 an edit past WhatsApp's edit window (post a follow-up instead), 64 usage, 75 not sent yet but safe to
// retry (link down, gateway unreachable, burst breaker, a poll in quiet hours).
// No dependencies (Node 18+). Source: sisodias/siso apps/whatsapp-link/cli/siso-wa.mjs.

import { readFileSync, realpathSync, statSync, writeFileSync } from "node:fs";
import { createHash } from "node:crypto";
import { homedir } from "node:os";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const ENV_PATH = process.env.SISO_WA_ENV || join(homedir(), ".config/siso-secrets/whatsapp-agent.env");
const DEFAULT_RULES_PATH = join(homedir(), ".config/siso-secrets/whatsapp-rules.json");

const BASE_SIGNIN_SEGMENTS = [
  "invite", "invitation", "join", "login", "log-in", "signin", "sign-in",
  "signup", "sign-up", "auth", "oauth2?", "sso", "magic", "magic-link",
  "reset", "reset-password", "verify", "confirm", "activate", "otp", "token",
  "callback", "cdn-cgi",
];
const BASE_HARD_SIGNIN_SEGMENTS = ["cdn-cgi"];
const BASE_SAFE_DOC_PREFIX = "^/(i|b|cases|updates|docs|guides|huong-dan|library)/";
const BASE_CREDENTIAL_KEYS = [
  "token", "code", "apikey", "secret", "password", "passwd", "pass", "pwd",
  "sig", "signature", "auth", "authorization", "otp", "session", "sessionid",
  "sid", "jwt", "nonce", "ticket", "hmac", "invite", "magic", "credentials?",
];
const BASE_HARD_LABELS = ["password", "passwd", "pwd"];
const BASE_ONE_TIME_CODE_LABELS = [
  "otp", "verification code", "one[- ]time (?:code|password)", "security code", "passcode",
];

const reEscape = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
const stripCaseFlag = (p) => String(p).trim().replace(/^\(\?i\)/, "");

function compileRules(raw = {}) {
  const version = raw.version ?? 1;
  if (version !== 1) return { error: `unsupported rules version ${version} (want 1)` };
  try {
    const si = raw.signin || {};
    const extra = (arr) => (Array.isArray(arr) ? arr.map((s) => String(s).trim()).filter(Boolean).map(reEscape) : []);
    const segs = [...BASE_SIGNIN_SEGMENTS, ...extra(si.extraSegments)];
    const hardSegs = [...BASE_HARD_SIGNIN_SEGMENTS, ...extra(si.extraHardSegments)];
    const credKeys = [...BASE_CREDENTIAL_KEYS, ...extra(si.extraCredentialKeys)];
    const hardLabels = [...BASE_HARD_LABELS, ...extra(si.extraHardLabels)];
    const otpLabels = [...BASE_ONE_TIME_CODE_LABELS, ...extra(si.extraOneTimeCodeLabels)];
    const partnerBrand = [];
    for (const [i, bt] of (raw.partnerBrandTerms || []).entries()) {
      if (!bt?.name || !bt?.pattern) return { error: `partnerBrandTerms[${i}]: name and pattern are required` };
      partnerBrand.push([String(bt.name), new RegExp(stripCaseFlag(bt.pattern), "iu")]);
    }
    return {
      rules: {
        ownerLabel: String(raw.owner?.label || "the owner").trim() || "the owner",
        linkHosts: Array.isArray(raw.linkHosts) ? raw.linkHosts.map((h) => String(h)) : [],
        partnerBrand,
        signinSegment: new RegExp(`^(?:${segs.join("|")})$`, "i"),
        hardSigninSegment: new RegExp(`^(?:${hardSegs.join("|")})$`, "i"),
        safeDocPrefix: new RegExp(String(si.safeDocPrefix || "").trim() || BASE_SAFE_DOC_PREFIX),
        credentialKey: new RegExp(`^(?:x-amz-[a-z-]+|x-goog-[a-z-]+|(?:[a-z]+[_-])?(?:${credKeys.join("|")})|[a-z]+[_-]key)$`, "i"),
        hardLabel: new RegExp(`(?<![\\p{L}\\p{N}_])(?:${hardLabels.join("|")})\\s*[:=：]`, "iu"),
        oneTimeCode: new RegExp(`(?<![\\p{L}\\p{N}_])(?:${otpLabels.join("|")})(?![\\p{L}\\p{N}_])[^\\n\\d]{0,24}?\\b\\d{4,8}\\b`, "iu"),
      },
    };
  } catch (e) {
    return { error: `invalid rule regex: ${e.message}` };
  }
}

const DEFAULT_RULES = compileRules({ version: 1 }).rules;

function loadRules(rulesPath, { required = false } = {}) {
  let text;
  try {
    text = readFileSync(rulesPath, "utf8");
  } catch (e) {
    if (e.code === "ENOENT" && !required) return { rules: DEFAULT_RULES };
    return { error: `${rulesPath}: missing or unreadable safety rules file (${e.code || e.message}); refusing to send` };
  }
  let raw;
  try {
    raw = JSON.parse(text);
  } catch (e) {
    return { error: `${rulesPath}: broken safety rules JSON (${e.message}); refusing to send` };
  }
  return compileRules(raw);
}

// Per-group publishing convention. A configured group accepts a picture only
// during its publisher's reviewed send. A second machine can opt into the rule
// without hosting a publisher. Never log the group, paths, hashes or caption.
// This catches direct CLI mistakes. Sender permissions remain the gateway's job.
const digest = data => createHash("sha256").update(data).digest("hex");
function checkImageReview(jid, key, body) {
  const dir = join(homedir(), ".local/share/siso-concierge/reviewed-images", digest(jid));
  const refuse = () => die("this group uses a reviewed image publisher. Choose one card there with its caption and page link.");
  try {
    const st = statSync(dir);
    if (!st.isDirectory() || (st.mode & 0o077)) refuse();
  } catch (e) {
    if (e.code === "ENOENT") return;
    refuse();
  }
  if (!key || !body.caption.trim()) refuse();
  const imageHash = digest(Buffer.from(body.image, "base64"));
  const name = digest(JSON.stringify([key, imageHash, digest(body.caption)]));
  try {
    const mark = statSync(join(dir, "publisher", name));
    const age = Date.now() - mark.mtimeMs;
    if (!mark.isFile() || (mark.mode & 0o077) || age < -1000 || age > 120000) refuse();
  } catch { refuse(); }
}
const UNBOUND = "no agent chat bound yet: run deploy/bind-agent-chat.sh";
const IMAGE_MAX = 5 * 1024 * 1024; // the gateway's limit (media.go imageMaxBytes); it checks again

// readImage checks a picture before it leaves the laptop: PNG or JPEG by its own bytes, at most 5 MB.
function readImage(file) {
  let size, bytes;
  try {
    size = statSync(file).size;
    if (size > IMAGE_MAX) die(`${file}: image too large (max 5 MB)`, 64);
    bytes = readFileSync(file);
  } catch (e) {
    die(`cannot read ${file} (${e.code || e.message})`, 64);
  }
  const png = bytes.subarray(0, 8).equals(Buffer.from("89504e470d0a1a0a", "hex"));
  const jpg = bytes.subarray(0, 3).equals(Buffer.from("ffd8ff", "hex"));
  if (!png && !jpg) die(`${file}: only PNG or JPEG images can be sent`, 64);
  return bytes;
}

function die(msg, code = 1) {
  process.stderr.write(`siso-wa: ${msg}\n`);
  process.exit(code);
}

function loadEnv() {
  let text;
  try {
    text = readFileSync(ENV_PATH, "utf8");
  } catch {
    die(`no config at ${ENV_PATH}: run apps/whatsapp-link/deploy/agent-env.sh`);
  }
  const env = {};
  for (const line of text.split("\n")) {
    const m = line.match(/^\s*([A-Z_][A-Z0-9_]*)\s*=\s*(.*?)\s*$/);
    if (m) env[m[1]] = m[2].replace(/^["']|["']$/g, "");
  }
  if (!env.WA_URL || !env.WA_AGENT_TOKEN) die(`${ENV_PATH} needs WA_URL and WA_AGENT_TOKEN`);
  const clientChats = (env.WA_CLIENT_CHATS || "").split(",").map((c) => c.trim()).filter(Boolean);
  const partnerOwnedChats = (env.WA_PARTNER_OWNED_CHATS || "").split(",").map((c) => c.trim()).filter(Boolean);
  const explicitRulesFile = (process.env.WA_RULES_FILE || env.WA_RULES_FILE || "").trim();
  const rulesPath = explicitRulesFile || DEFAULT_RULES_PATH;
  return {
    url: env.WA_URL.replace(/\/+$/, ""), token: env.WA_AGENT_TOKEN, clientChats, partnerOwnedChats,
    linkHostsRaw: env.WA_LINK_HOSTS || "",
    linkHosts: linkHosts(env.WA_LINK_HOSTS || LINK_HOSTS),
    rulesPath,
    explicitRulesFile: Boolean(explicitRulesFile),
  };
}

// Allowed client link hosts live in WA_LINK_HOSTS or the private rules file (whatsapp-rules.json linkHosts).
const LINK_HOSTS = "";

/** The allow list from WA_LINK_HOSTS (unset: LINK_HOSTS). An entry that names a private place never opens. */
function linkHosts(value = LINK_HOSTS) {
  return value
    .split(",")
    .map((h) => h.trim().toLowerCase().replace(/^https?:\/\//, "").replace(/^\*?\./, "").replace(/\/.*$/, ""))
    .filter((h) => h.includes(".") && !privateHost(h));
}

/** Strip Unicode format characters (category Cf: ZWSP, ZWNJ, ZWJ, RLO, soft hyphen, BOM, etc.). */
const FORMAT_CHARS = /\p{Cf}/gu;
function stripFormat(s) {
  return String(s).replace(FORMAT_CHARS, "");
}

/** Why a host is a private place (an IP, localhost, a tailnet name), or "". */
function privateHost(host) {
  if (/^\[|:/.test(host) || /^\d+\.\d+\.\d+\.\d+$/.test(host)) return "a link to an IP address";
  if (/(^|\.)localhost$/.test(host)) return "a link to localhost";
  if (/(^|\.)(ts\.net|tailscale\.net)$/.test(host)) return "a link to a tailnet name";
  return "";
}

// Generic English sign-in path segments and credential keys live here; locale- or app-specific ones live in the
// private rules file (signin.extraSegments, signin.extraHardSegments, signin.extraCredentialKeys).
const READABLE_SLUG = /^(?:\d{4}-\d{2}-\d{2}-)?[a-z][a-z0-9]*(?:-[a-z0-9]+){2,}$/;

/** Recognizes kebab-case doc slugs (e.g. 2026-12-20-stock-export-sync-fix), never random tokens or hex hashes. */
function isReadableSlug(s) {
  return READABLE_SLUG.test(s) && !/^[0-9a-f]+$/i.test(s.replace(/-/g, ""));
}

/** A long string with the look of a token: hex or digits, or letters and digits changing class often (not a slug). */
function looksRandom(value) {
  const s = value.replace(/[-_.~=+/%]/g, "");
  if (s.length < 16) return false;
  if (/^[0-9a-f]+$/i.test(s)) return true;
  const kind = (c) => (/[a-z]/.test(c) ? "l" : /[A-Z]/.test(c) ? "U" : /\d/.test(c) ? "d" : "o");
  let changes = 0;
  for (let i = 1; i < s.length; i++) {
    const a = kind(s[i - 1]), b = kind(s[i]);
    if (a !== b && !(a === "U" && b === "l")) changes++; // CamelCase is words, not noise
  }
  return changes / s.length >= 0.3;
}

function decode(s) {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

/** Why one https link with a scheme must not reach a client's chat, or "". Names the part, never its value. */
function badLink(raw, hosts, rules = DEFAULT_RULES) {
  raw = stripFormat(raw);
  if (!/^https:\/\//i.test(raw)) return "a link without https://";
  let u;
  try {
    u = new URL(raw);
  } catch {
    return "a link that cannot be read";
  }
  if (u.username || u.password) return "a link with a sign-in in it";
  if (/[@\\]/.test(raw)) return "a link with an @ or \\";
  const host = u.hostname.toLowerCase();
  const priv = privateHost(host);
  if (priv) return priv;
  if (u.port) return "a link with a port";
  if (!hosts.some((h) => host === h || host.endsWith("." + h))) return "a link to a host off the allow list";
  const signin = (where) => `a link that looks like a sign-in (${where})`;
  const segments = u.pathname.split("/").filter(Boolean);
  const isDocPath = rules.safeDocPrefix.test(u.pathname);
  for (const [i, seg] of segments.entries()) {
    const word = decode(seg);
    if (
      rules.signinSegment.test(word) &&
      (!isDocPath || rules.hardSigninSegment.test(word)) &&
      (i < segments.length - 1 || u.search.length > 1 || u.hash.length > 1)
    )
      return signin(`path /${word.toLowerCase()}`);
    if (looksRandom(word) && !isReadableSlug(word)) return signin("path holds a random string");
  }
  if (/:\/\//.test(decode(u.pathname))) return "a link inside a link";
  const pairs = (label, params) => {
    for (const [k, v] of params) {
      if (looksRandom(k) || looksRandom(v)) return signin(`${label} holds a random string`);
      if (rules.credentialKey.test(k)) return signin(`${label} ${k.slice(0, 24)}`);
      if (/:\/\/|^\/\//.test(v)) return "a link inside a link"; // also a scheme-relative //host
    }
    return "";
  };
  const q = pairs("query", u.searchParams);
  if (q) return q;
  const frag = decode(u.hash.slice(1));
  if (frag) {
    if (/:\/\//.test(frag)) return "a link inside a link";
    if (/[=&]/.test(frag)) return pairs("#fragment", new URLSearchParams(frag));
    if (looksRandom(frag)) return signin("#fragment holds a random string");
  }
  return "";
}

const URL_IN_TEXT = /\b[a-z][a-z0-9+.-]*:\/\/[^\s<>"'`]+/gi;
const BARE_LINK = /\bwww\.|\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:com|net|org|io|dev|app|ai|co|vn|space|site|cloud|me|xyz|sh|so|gg|ly|tech|info|online|page|link|to)\b(?![.\w])|\blocalhost\b/gi;
const EMAIL = /\b[\w.+-]+@[\w-]+(?:\.[\w-]+)+\b/;

/** Why one https link must not go in a --kind onboarding message (host must be allowlisted; sign-in tokens permitted). */
function badOnboardingLink(raw, hosts) {
  raw = stripFormat(raw);
  if (!/^https:\/\//i.test(raw)) return "a link without https://";
  let u;
  try {
    u = new URL(raw);
  } catch {
    return "a link that cannot be read";
  }
  if (u.username || u.password) return "a link with a sign-in in it";
  if (/[@\\]/.test(raw)) return "a link with an @ or \\";
  const host = u.hostname.toLowerCase();
  const priv = privateHost(host);
  if (priv) return priv;
  if (u.port) return "a link with a port";
  if (!hosts.some((h) => host === h || host.endsWith("." + h))) return "a link to a host off the allow list";
  if (/:\/\//.test(decode(u.pathname))) return "a link inside a link";
  for (const [, v] of u.searchParams) {
    if (/:\/\/|^\/\//.test(v)) return "a link inside a link";
  }
  const frag = decode(u.hash.slice(1));
  if (frag && /:\/\//.test(frag)) return "a link inside a link";
  return "";
}

function onboardingLinkFaults(text, hosts) {
  text = stripFormat(text);
  const faults = [];
  const matches = [...text.matchAll(URL_IN_TEXT)];
  if (matches.length > 1) faults.push("more than one link in an onboarding message");
  for (const [m] of matches) {
    const why = badOnboardingLink(m.replace(/[.,;:!?)\]}'"”’»]+$/, ""), hosts);
    if (why) faults.push(why);
  }
  const rest = text.replace(URL_IN_TEXT, " ").replace(new RegExp(EMAIL.source, "g"), " ");
  for (const [m] of rest.matchAll(BARE_LINK))
    faults.push(/^localhost$/i.test(m) ? "a link to localhost" : /(^|\.)ts\.net$/i.test(m) ? "a link to a tailnet name" : "a link without https://");
  return faults;
}

/** Why the links in `text` must not reach a client's chat (empty when every link is one of our own pages). */
function linkFaults(text, hosts, rules = DEFAULT_RULES) {
  text = stripFormat(text);
  const faults = [];
  for (const [m] of text.matchAll(URL_IN_TEXT)) {
    const why = badLink(m.replace(/[.,;:!?)\]}'"”’»]+$/, ""), hosts, rules);
    if (why) faults.push(why);
  }
  const rest = text.replace(URL_IN_TEXT, " ").replace(new RegExp(EMAIL.source, "g"), " ");
  for (const [m] of rest.matchAll(BARE_LINK))
    faults.push(/^localhost$/i.test(m) ? "a link to localhost" : /(^|\.)ts\.net$/i.test(m) ? "a link to a tailnet name" : "a link without https://");
  return faults;
}

// A sign-in the way a person pastes one: a label, then the value. Generic English labels live here; locale-specific
// labels live in the private rules file (signin.extraHardLabels, signin.extraOneTimeCodeLabels).
const SOFT_LABEL = /(?<![\p{L}\p{N}_])(pass|token|secret|api[_ -]?key)\s*([:=：])\s*(["'`“‘]?)([^\s"'`”’,;)]*)/giu;

/** Whether `text` holds a sign-in: a labelled password, a labelled token-like value, or a one-time code. */
function signinValue(text, rules = DEFAULT_RULES) {
  text = stripFormat(text);
  if (rules.hardLabel.test(text) || rules.oneTimeCode.test(text)) return true;
  for (const [, label, sep, quote, value] of text.matchAll(SOFT_LABEL)) {
    if (/^pass$/i.test(label) && /^[\d.,]*[/%][\d.,%]*$/.test(value)) continue; // "pass: 12/12", "pass: 98%": a test count
    if (sep !== ":" && sep !== "：") return true; // KEY=value
    if (quote) return true;
    if (/\d/.test(value) || /.[A-Z]/.test(value) || (value.length >= 8 && /[-_.+/]/.test(value))) return true;
  }
  return false;
}

const KEY_RE =
  /-----BEGIN [A-Z ]*PRIVATE KEY|\b(?:sk|pk|rk)[-_](?:live|test|ant|proj)?[-_]?[A-Za-z0-9_-]{16,}|\b(?:ghp|gho|ghs|ghu|github_pat|xox[abprs]|glpat|AKIA|AIza|eyJ)[A-Za-z0-9_\-.]{12,}/;
const LONG_RUN = /[A-Za-z0-9_-]{32,}/g;

/** Whether `text` holds a secret/key shape, or a non-URL 32+ char token (readable kebab-case slugs excluded). */
function hasKey(text) {
  text = stripFormat(text);
  if (KEY_RE.test(text)) return true;
  const stripped = text.replace(URL_IN_TEXT, " ");
  for (const [run] of stripped.matchAll(LONG_RUN)) {
    if (isReadableSlug(run)) continue;
    if (/\d/.test(run) && /[A-Za-z]/.test(run)) return true;
  }
  return false;
}

/** The kinds of thing in `text` a client's chat must never get (empty when it is clean). partnerOwned adds brand terms from rules. */
function unclean(text, hosts, { partnerOwned = false, onboarding = false, rules = DEFAULT_RULES } = {}) {
  const clean = stripFormat(text);
  const found = [];
  if (/\b(?:\d{1,3}\.){3}\d{1,3}\b|\b(?:[0-9a-f]{1,4}:){4,7}[0-9a-f]{1,4}\b|\b(?:[0-9a-f]{1,4}:){1,6}:(?:[0-9a-f]{1,4})?\b/i.test(clean))
    found.push("an IP address");
  if (EMAIL.test(clean)) found.push("an email address");
  if (hasKey(clean)) found.push("a key");
  if (signinValue(clean, rules)) found.push("a sign-in");
  if (partnerOwned) {
    for (const [what, re] of rules.partnerBrand || []) {
      if (re.test(clean)) found.push(what);
    }
  }
  const lf = onboarding ? onboardingLinkFaults(clean, hosts) : linkFaults(clean, hosts, rules);
  return [...new Set([...lf, ...found])];
}

const TEMPFAIL = 75;

/** The https links of a message that a reader will tap, once each. A sign-in link is left out: opening it could use it up. */
function linksToOpen(text) {
  const links = [...stripFormat(text).matchAll(URL_IN_TEXT)].map(([m]) => m.replace(/[.,;:!?)\]}'"”’»]+$/, ""));
  return [...new Set(links)].filter(
    (link) => /^https:/i.test(link) && URL.canParse(link) && !/sign-in/.test(badLink(link, [new URL(link).hostname.toLowerCase()])),
  );
}

/** Why a link is not ready to send, or "". A page that asks for a login (401, 403) is there; a missing or broken one is not. */
async function deadLink(link) {
  let why = "";
  for (let tries = 0; tries < 2; tries++) {
    if (tries) await new Promise((ok) => setTimeout(ok, 1_000));
    try {
      const res = await fetch(link, { signal: AbortSignal.timeout(10_000) });
      await res.body?.cancel();
      if (res.status !== 404 && res.status !== 410 && res.status < 500) return "";
      why = `it answers ${res.status}`;
    } catch (e) {
      why = `no answer (${e.cause?.code || e.name})`;
    }
  }
  return why;
}

/** Opens every https link of a message first, so nobody is sent to a page that is not there. */
async function openLinks(text) {
  const links = linksToOpen(text);
  const why = await Promise.all(links.map(deadLink));
  const dead = links.flatMap((link, i) => (why[i] ? [`${new URL(link).origin}${new URL(link).pathname}: ${why[i]}`] : []));
  if (dead.length) die(`refused, nothing was sent: a link in the message does not open\n  ${dead.join("\n  ")}\nGet the page up, open it yourself, then post again.`);
}
const EDIT_CLOSED = 3; // an edit past WhatsApp's own window: not an error to retry, a cue to post a follow-up
const RETRY_MS = [2_000, 5_000, 10_000, 20_000, 40_000];

/** The waits between tries: SISO_WA_RETRY_MS="ms,ms,..." ("" none), else RETRY_MS. */
function retryWaits() {
  const v = process.env.SISO_WA_RETRY_MS;
  if (v === undefined) return RETRY_MS;
  return v.split(",").map((x) => Number(x.trim())).filter((n) => Number.isFinite(n) && n >= 0);
}

/** Whether an answer means the message did not leave and the same try may go again soon. */
function transient(r) {
  if (r.status === 0 || r.status === 503 || r.status === 504) return true;
  if (r.status === 502) return /not connected|websocket|reconnect/i.test(r.data.error || "");
  return r.status === 429 && r.data.error === "too fast";
}

async function once(cfg, method, path, body, timeoutMs) {
  let res;
  try {
    res = await fetch(cfg.url + path, {
      method,
      headers: { Authorization: `Bearer ${cfg.token}`, ...(body ? { "Content-Type": "application/json" } : {}) },
      body: body ? JSON.stringify(body) : undefined,
      signal: AbortSignal.timeout(timeoutMs), // an image send uploads first: the gateway allows it 60 s
    });
  } catch (e) {
    return { status: 0, data: { error: `gateway unreachable at ${cfg.url} (${e.cause?.code || e.name})` } };
  }
  let data = {};
  try {
    data = await res.json();
  } catch {}
  return { status: res.status, data };
}

/** One gateway call, tried again on a transient answer (a send carries its key, so a retry never posts twice). */
async function call(cfg, method, path, body, timeoutMs = 30_000) {
  const waits = retryWaits();
  let r;
  for (let i = 0; ; i++) {
    r = await once(cfg, method, path, body, timeoutMs);
    if (!transient(r) || i >= waits.length) break;
    const wait = Math.min(60_000, Math.max(waits[i], Number(r.data.retryAfterMs) || 0));
    process.stderr.write(`siso-wa: ${r.status || "no answer"} ${r.data.error || ""}; trying again in ${Math.ceil(wait / 1000)} s\n`);
    await new Promise((ok) => setTimeout(ok, wait));
  }
  if (r.status === 0) die(`${r.data.error}; not sent, safe to retry`, TEMPFAIL);
  return r;
}

async function health(cfg) {
  const r = await call(cfg, "GET", "/health");
  if (r.status !== 200) die(`health: ${r.status} ${r.data.error || ""}`.trim());
  return r.data;
}

// heldLines: one line per agent chat the gateway will not post to right now, and what opens it (0.7; numbers only).
export function heldLines(h, now = Date.now()) {
  const out = [];
  for (const [chat, s] of Object.entries(h.agentChatState || {})) {
    if (s.paused) out.push(`paused: ${chat} · a person there asked the assistant to stop; only the owner lifts it (POST /chats/<id>/unpause, main token)`);
    if (s.heldBy === "unanswered") {
      out.push(`held: ${chat} · ${s.unanswered} of ${s.unansweredLimit} messages in a row with no answer; nothing goes until a person there writes or the owner reopens it (POST /chats/<id>/reopen with a reason, main token, once a day)`);
    } else if (s.heldBy === "day") {
      const mins = Math.max(1, Math.round(((s.opensAt || 0) * 1000 - now) / 60000));
      const wait = mins >= 90 ? `${Math.round(mins / 60)} h` : `${mins} min`;
      out.push(`held: ${chat} · ${s.day} of ${s.dayLimit} updates in the last 24 h; the next goes in about ${wait}, a reply to what a person wrote still goes`);
    } else if (s.held === "proactive") {
      out.push(`held: ${chat} · ${s.proactive} of ${s.proactiveLimit} updates in a row with no answer; only a reply goes until a person there writes or the owner reopens it`);
    } else if (s.held === "all") {
      out.push(`held: ${chat} · nothing goes until a person there writes`);
    }
  }
  return out;
}

function boundChat(h, want, opts = false) {
  const forReact = opts === true || Boolean(opts?.forReact);
  const onboarding = Boolean(opts?.onboarding);
  const reactOnly = h.reactOnlyChats || [];
  if (want && reactOnly.includes(want)) {
    if (forReact) return want;
    die(`refused: ${want} is a react-only chat: agents may only react there; send text in the group chat`);
  }
  const chats = onboarding ? (h.agentOnboardingChats || []) : (h.agentChats || []);
  if (chats.length === 0) die(onboarding ? "no onboarding chat is bound (set WA_AGENT_ONBOARDING_CHATS on the gateway)" : UNBOUND, 2);
  if (want) {
    if (!chats.includes(want)) die(`${want} is not ${onboarding ? "an onboarding" : "an agent"} chat (bound: ${chats.join(", ")})`);
    return want;
  }
  if (chats.length > 1) die(`more than one ${onboarding ? "onboarding" : "agent"} chat is bound; pick one with --chat (${chats.join(", ")})`);
  return chats[0];
}

function parseArgs(argv) {
  const out = { _: [], json: false, ids: false, limit: 30, chat: "", image: "", caption: undefined, replyTo: "", key: "", kind: "proactive", voice: "", with: "", q: "", out: "" };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--json") out.json = true;
    else if (a === "--ids") out.ids = true;
    else if (a === "--voice") out.voice = argv[++i] || "";
    else if (a.startsWith("--voice=")) out.voice = a.slice(8);
    else if (a === "--limit") out.limit = Number(argv[++i]);
    else if (a.startsWith("--limit=")) out.limit = Number(a.slice(8));
    else if (a === "--chat") out.chat = argv[++i] || "";
    else if (a.startsWith("--chat=")) out.chat = a.slice(7);
    else if (a === "--image") out.image = argv[++i] || "";
    else if (a.startsWith("--image=")) out.image = a.slice(8);
    else if (a === "--caption") out.caption = argv[++i] ?? "";
    else if (a.startsWith("--caption=")) out.caption = a.slice(10);
    else if (a === "--reply-to") out.replyTo = argv[++i] || "";
    else if (a.startsWith("--reply-to=")) out.replyTo = a.slice(11);
    else if (a === "--msg") out.msg = argv[++i] || "";
    else if (a.startsWith("--msg=")) out.msg = a.slice(6);
    else if (a === "--emoji") out.emoji = argv[++i] ?? "";
    else if (a.startsWith("--emoji=")) out.emoji = a.slice(8);
    else if (a === "--kind") out.kind = argv[++i] || "";
    else if (a.startsWith("--kind=")) out.kind = a.slice(7);
    else if (a === "--key") out.key = argv[++i] || "";
    else if (a.startsWith("--key=")) out.key = a.slice(6);
    else if (a === "--with") out.with = argv[++i] || "";
    else if (a.startsWith("--with=")) out.with = a.slice(7);
    else if (a === "--q") out.q = argv[++i] || "";
    else if (a.startsWith("--q=")) out.q = a.slice(4);
    else if (a === "--out") out.out = argv[++i] || "";
    else if (a.startsWith("--out=")) out.out = a.slice(6);
    else if (a === "-h" || a === "--help") out.help = true;
    else out._.push(a);
  }
  const maxLimit = out.with ? READ_WITH_MAX : 500; // read --with pages back; one gateway page is at most 500
  if (!Number.isInteger(out.limit) || out.limit < 1 || out.limit > maxLimit) die(`--limit is a whole number from 1 to ${maxLimit}`, 64);
  if (out.key && !/^[A-Za-z0-9_.:-]{1,80}$/.test(out.key)) die("--key is at most 80 letters, digits, - _ . or :", 64);
  if (out.kind !== "proactive" && out.kind !== "reply" && out.kind !== "onboarding")
    die('--kind is "proactive" (the agent speaks first), "reply" (answers a client message) or "onboarding" (labelled onboarding link)', 64);
  if (out.voice && out.voice !== "card" && out.voice !== "bot") die('--voice is "card" (the assistant\'s label) or "bot" (an automatic answer)', 64);
  return out;
}

/** Exit for a send the gateway did not make: 75 when it is only not yet (safe to retry later), else 1. */
function sendFailed(r) {
  const extra = r.data.retryAfterMs ? ` (retry in ${Math.ceil(r.data.retryAfterMs / 1000)} s)` : "";
  const later = transient(r) || (r.status === 429 && !/runaway/i.test(r.data.error || ""));
  const code = r.data.code ? ` [${r.data.code}]` : "";
  const found = Array.isArray(r.data.found) && r.data.found.length ? `: ${r.data.found.join(", ")}` : ""; // names, never values
  die(`${later ? "not sent yet" : "refused"} ${r.status}${code}: ${r.data.error || "no answer"}${found}${extra}`, later ? TEMPFAIL : 1);
}

/** The gateway's own clock for "queued until": the zone is the chat's, so print the instant and let the reader convert. */
function queuedUntil(ms) {
  return new Date(ms).toISOString().slice(0, 16).replace("T", " ") + "Z";
}

function when(ts) {
  return new Date(ts * 1000).toISOString().slice(0, 16).replace("T", " ") + "Z";
}

const READ_WITH_MAX = 5000;
const READ_ALL_OFF = "the gateway keeps the agent token to its own chats (WA_AGENT_READ_ALL=1 on the mini opens reading every chat)";

/** Every chat on the link (archived too), newest first, as the gateway lists them. */
async function allChats(cfg) {
  const r = await call(cfg, "GET", "/chats?archived=1&limit=2000");
  if (r.status === 403) die(`chats: 403: ${READ_ALL_OFF}`);
  if (r.status !== 200) die(`chats: ${r.status} ${r.data.error || ""}`.trim());
  return r.data.chats || [];
}

/** A chat by id, number or name: an exact id; digits (6 or more, +, spaces, dashes and brackets allowed) match the
 *  number in the id; anything else is a name, exact (any case) first, else the only chat whose name holds it. */
export function resolveChat(chats, want) {
  const w = (want || "").trim();
  if (!w) return { error: "--with needs a name or a number" };
  const exactId = chats.find((c) => c.jid === w);
  if (exactId) return { chat: exactId };
  const digits = w.replace(/\D/g, "");
  let found;
  if (/^[+\d\s().-]+$/.test(w) && digits.length >= 6) {
    found = chats.filter((c) => {
      const user = c.jid.split("@")[0];
      return user === digits || user.endsWith(digits);
    });
  } else {
    const lw = w.toLowerCase();
    const exact = chats.filter((c) => (c.name || "").toLowerCase() === lw);
    found = exact.length ? exact : chats.filter((c) => (c.name || "").toLowerCase().includes(lw));
  }
  if (found.length === 1) return { chat: found[0] };
  if (found.length === 0) return { error: `no chat matches "${w}" (siso-wa chats --q lists them)` };
  return { error: `"${w}" matches ${found.length} chats; use the id:\n` + found.slice(0, 10).map((c) => `  ${c.jid}  ${c.name || ""}`).join("\n") };
}

/** The newest `limit` messages of a chat, oldest first, paging back with before=. A page overlaps the last by one second
 *  (before = oldest ts + 1) so messages sharing a second across a page edge are not lost; ids drop the repeats. */
async function readPages(cfg, jid, limit) {
  const byId = new Map();
  let before = 0, chat;
  for (let n = 0; n < 1000 && byId.size < limit; n++) {
    const page = Math.min(500, limit - byId.size + 5); // + a few for the one-second overlap
    const r = await call(cfg, "GET", `/chats/${encodeURIComponent(jid)}/messages?limit=${page}${before ? `&before=${before}` : ""}`);
    if (r.status === 403) die(`read: 403: ${READ_ALL_OFF}`);
    if (r.status !== 200) die(`read: ${r.status} ${r.data.error || ""}`.trim());
    chat ??= r.data.chat;
    const ms = r.data.messages || [];
    let fresh = 0;
    for (const m of ms) {
      const k = m.id || `${m.ts}:${m.sender || ""}:${m.fromMe}`;
      if (!byId.has(k)) byId.set(k, m), fresh++;
    }
    if (ms.length < page || fresh === 0) break;
    const oldest = ms[0].ts;
    before = ms[ms.length - 1].ts === oldest ? oldest : oldest + 1; // a page all in one second steps strictly back
  }
  const messages = [...byId.values()].sort((a, b) => a.ts - b.ts).slice(-limit);
  return { chat: chat || { jid }, messages };
}

function printMessages(args, jid, data) {
  process.stdout.write(`# ${data.chat?.name || jid} (${jid})\n`);
  for (const m of data.messages || []) {
    const text = m.text || "";
    // The gateway's ledger says who sent it (agent: true); the words are only a fallback for rows from before 0.6.
    const agent = m.agent === true || /^\s*(SISO agent:|✦|🤖)/u.test(text);
    const who = m.fromMe ? (agent ? "agent" : "owner") : m.senderName || m.sender || "?";
    const kind = m.deleted ? "[deleted] " : m.kind && m.kind !== "text" ? `[${m.kind}] ` : "";
    process.stdout.write(`${args.ids ? `${m.id || "?"}  ` : ""}${when(m.ts)}  ${who}: ${kind}${text.replace(/\n/g, "\n    ")}\n`);
  }
}

async function readStdin() {
  const chunks = [];
  for await (const c of process.stdin) chunks.push(c);
  return Buffer.concat(chunks).toString("utf8");
}

const USAGE = `usage: siso-wa health [--json]
       siso-wa post --kind proactive --key KEY "<text>"   (the agent speaks first: a short card, at most 500 characters and
                                 6 lines, no hashes or PR numbers; KEY names what it says (wave-4-shipped:v1) so a re-run
                                 never posts twice; in the chat's quiet hours it is queued until morning)
       siso-wa post --kind reply --reply-to ID "<text>"   (answers a client message of the last 30 min, at any hour; at
                                 most 700 characters; the gateway puts the label on, never type it)
       siso-wa post --image FILE [--caption TEXT] --key KEY   (PNG or JPEG, max 5 MB; "-" reads stdin)
       siso-wa poll --key KEY "<question>" "<option>" "<option>" [...]   (a one-tap WhatsApp poll, 2 to 12 options)
       siso-wa edit ID "<text>"   (an agent's own message, for 15 minutes after it was sent; exit 3 once that has passed)
       siso-wa react ID EMOJI   (off for agents: the gateway refuses, a reaction carries no label)
       siso-wa read [--limit N] [--ids] [--json]
       siso-wa chats [--limit N] [--q TEXT] [--json]   (every chat; needs WA_AGENT_READ_ALL=1 on the gateway)
       siso-wa read --with NAME|NUMBER [--limit N] [--ids] [--json]   (any chat, read only; pages back, up to 5000)
       siso-wa media JID ID --out PATH   (a message's photo, voice note, video or document; read only)
options: --chat JID   which bound agent chat (needed when more than one is bound; health lists them)
         --reply-to ID   quote that message      --voice card|bot   the label it wears (a reply is the bot's)
exit: 0 sent, queued or already sent, 1 refused, 2 no chat bound, 3 edit window closed, 64 usage,
      75 not sent yet, safe to retry`;

async function main() {
  const args = parseArgs(process.argv.slice(2));
  const [cmd, ...rest] = args._;
  if (args.help || !cmd) {
    process.stdout.write(USAGE + "\n");
    process.exit(cmd || args.help ? 0 : 64);
  }
  const cfg = loadEnv();

  if (cmd === "health") {
    const h = await health(cfg);
    if (args.json) return void process.stdout.write(JSON.stringify(h, null, 2) + "\n");
    const l = h.link || {};
    const since = l.since ? ` since ${when(l.since)}` : "";
    const chats = (h.agentChats || []).length ? h.agentChats.join(", ") : "none bound";
    const b = h.agentBreaker;
    const limits = b
      ? `breaker ${b.burst} a chat per ${Math.round(b.burstWindowSec / 60)} min, ${b.unanswered} unanswered` +
        (h.agentSendPerDay ? `, backstop ${h.agentSendPerDay} a day` : "") + (b.react ? ", reactions on" : "") +
        (h.outbox?.queued ? `, ${h.outbox.queued} queued for morning` : "")
      : `cap ${h.agentSendPerDay ?? 20} a day`;
    process.stdout.write(
      `link ${l.state || "unknown"} (${l.loggedIn ? "logged in" : "not logged in"})${since} · gateway ${h.version} · ` +
        `send ${h.sendEnabled ? "on" : "off"} · agent chat: ${chats} · agent sends today ${h.agentSendsDay ?? "?"} · ${limits}\n`,
    );
    for (const line of heldLines(h)) process.stdout.write(line + "\n");
    return;
  }

  if (cmd === "post") {
    let body;
    if (args.image) {
      if (rest.length) die(`with --image the words go in --caption "<text>"\n${USAGE}`, 64);
      const image = readImage(args.image).toString("base64");
      let caption = args.caption ?? "";
      if (caption === "-") caption = await readStdin();
      body = { image, caption };
    } else {
      if (args.caption !== undefined) die(`--caption goes with --image FILE\n${USAGE}`, 64);
      let text = rest.join(" ");
      if (text === "-") text = await readStdin();
      if (!text.trim()) die(USAGE, 64);
      body = { text };
    }
    const isOnboarding = args.kind === "onboarding";
    if (isOnboarding && (body.image || args.replyTo))
      die("--kind onboarding sends labelled text only (no --image or --reply-to)\n" + USAGE, 64);
    const jid = boundChat(await health(cfg), args.chat, { onboarding: isOnboarding });
    if (body.image) checkImageReview(jid, args.key, body);
    const partnerOwned = cfg.partnerOwnedChats.includes(jid);
    const isClient = cfg.clientChats.includes(jid) || partnerOwned;
    const loadedRules = loadRules(cfg.rulesPath, { required: isClient || isOnboarding || cfg.explicitRulesFile });
    if (loadedRules.error) die(loadedRules.error);
    const effectiveHosts = cfg.linkHostsRaw ? cfg.linkHosts : linkHosts((loadedRules.rules.linkHosts || []).join(","));
    if (isClient || isOnboarding) {
      // A fast pre-check on this machine; the gateway runs the same scan on every sender and has the last word.
      const found = unclean(body.text ?? body.caption ?? "", effectiveHosts, { partnerOwned, onboarding: isOnboarding, rules: loadedRules.rules });
      const hint = found.some((f) => f.startsWith("a link"))
        ? isOnboarding
          ? ` (an onboarding link must be https on ${effectiveHosts.join(", ") || "no host: WA_LINK_HOSTS is empty"})`
          : ` (a link goes only to an https page on ${effectiveHosts.join(", ") || "no host: WA_LINK_HOSTS is empty"}, with no sign-in, code or token in it)`
        : "";
      if (found.length)
        die(`refused: ${jid} ${isOnboarding ? "onboarding" : "is a client's chat and the"} post holds ${found.join(", ")}; take it out and post again${hint}`);
    }
    body.kind = args.kind;
    if (args.kind === "reply") {
      if (!args.replyTo) die("--kind reply needs --reply-to ID: the client message it answers\n" + USAGE, 64);
      body.replyTo = args.replyTo;
    } else if (isOnboarding) {
      if (!args.key) die("--kind onboarding needs --key KEY: a stable name for what it delivers (for example owner-link:v1)\n" + USAGE, 64);
    } else {
      // A proactive post carries a key the caller chose, never one made up per run: a new key every run is how a timer
      // posts the same draft again every time it fires.
      if (!args.key) die("--kind proactive needs --key KEY: a stable name for what it says (for example wave-4-shipped:v1)\n" + USAGE, 64);
      if (args.replyTo) body.replyTo = args.replyTo;
    }
    if (args.key) body.key = args.key;
    if (args.voice) body.voice = args.voice;
    if (!isOnboarding) await openLinks(body.text ?? body.caption ?? "");
    const r = await call(cfg, "POST", `/chats/${encodeURIComponent(jid)}/send`, body, body.image ? 90_000 : 30_000);
    if (r.status === 202 && r.data.qid) {
      process.stderr.write(`siso-wa: queued ${r.data.qid} until ${queuedUntil(r.data.notBefore)} (the client's quiet hours); it sends itself\n`);
      process.stdout.write(r.data.qid + "\n");
      return;
    }
    if (r.status === 200 && r.data.deduped && (r.data.id || r.data.qid)) {
      process.stderr.write(`siso-wa: this key was already ${r.data.id ? "sent" : "queued"}; not posted again\n`);
      process.stdout.write((r.data.id || r.data.qid) + "\n");
      return;
    }
    if (r.status === 409 && r.data.duplicateOf) {
      process.stderr.write(`siso-wa: ${r.data.error}; not sent again\n`);
      process.stdout.write(r.data.duplicateOf + "\n");
      return;
    }
    if (r.status !== 200 || !r.data.id) sendFailed(r);
    process.stdout.write(r.data.id + "\n");
    return;
  }

  if (cmd === "poll") {
    const [question, ...options] = rest;
    if (!question || !question.trim() || options.length < 2 || options.length > 12)
      die(`a poll is a question and 2 to 12 options\n${USAGE}`, 64);
    if (!args.key) die("poll needs --key KEY: a stable name for what it asks (for example wave-4-review:poll)\n" + USAGE, 64);
    const jid = boundChat(await health(cfg), args.chat);
    const partnerOwned = cfg.partnerOwnedChats.includes(jid);
    const isClient = cfg.clientChats.includes(jid) || partnerOwned;
    const loadedRules = loadRules(cfg.rulesPath, { required: isClient || cfg.explicitRulesFile });
    if (loadedRules.error) die(loadedRules.error);
    const effectiveHosts = cfg.linkHostsRaw ? cfg.linkHosts : linkHosts((loadedRules.rules.linkHosts || []).join(","));
    if (isClient) {
      const found = unclean([question, ...options].join("\n"), effectiveHosts, { partnerOwned, rules: loadedRules.rules });
      if (found.length) die(`refused: ${jid} is a client's chat and the poll holds ${found.join(", ")}; take it out and post again`);
    }
    const r = await call(cfg, "POST", "/group/poll", { chat: jid, question, options, selectable_count: 1, key: args.key });
    if (r.status === 200 && r.data.deduped && r.data.id) {
      process.stderr.write("siso-wa: this key was already sent; not posted again\n");
      process.stdout.write(r.data.id + "\n");
      return;
    }
    if (r.status === 425) // a poll is never queued: the caller sends it after the chat's quiet hours
      die(`not sent yet 425 [quiet_hours]: ${r.data.error || "the chat's quiet hours"}${r.data.notBefore ? ` (after ${queuedUntil(r.data.notBefore)})` : ""}`, TEMPFAIL);
    if (r.status !== 200 || !r.data.id) sendFailed(r);
    process.stdout.write(r.data.id + "\n");
    return;
  }

  if (cmd === "edit") {
    const [id, ...words] = rest;
    let text = words.join(" ");
    if (text === "-") text = await readStdin();
    if (!id || !text.trim()) die(USAGE, 64);
    const jid = boundChat(await health(cfg), args.chat);
    const partnerOwned = cfg.partnerOwnedChats.includes(jid);
    const isClient = cfg.clientChats.includes(jid) || partnerOwned;
    const loadedRules = loadRules(cfg.rulesPath, { required: isClient || cfg.explicitRulesFile });
    if (loadedRules.error) die(loadedRules.error);
    const effectiveHosts = cfg.linkHostsRaw ? cfg.linkHosts : linkHosts((loadedRules.rules.linkHosts || []).join(","));
    if (isClient) {
      const found = unclean(text, effectiveHosts, { partnerOwned, rules: loadedRules.rules });
      if (found.length) die(`refused: ${jid} is a client's chat and the new words hold ${found.join(", ")}; take it out and edit again`);
    }
    const r = await call(cfg, "POST", `/chats/${encodeURIComponent(jid)}/edit`, { id, text });
    if (r.status === 409 && r.data.code === "edit_window_closed")
      die(`edit window closed [edit_window_closed]: WhatsApp changes a message only for ${r.data.windowMin || 15} minutes after it is sent; post a follow-up with --reply-to instead`, EDIT_CLOSED);
    if (r.status !== 200 || !r.data.id) sendFailed(r);
    if (r.data.unchanged) process.stderr.write("siso-wa: the message already says this; nothing sent\n");
    process.stdout.write(r.data.id + "\n");
    return;
  }

  if (cmd === "react") {
    // react ID EMOJI, or react --msg ID --emoji EMOJI (an emoji given as a flag leaves only the id positional).
    const flags = args.msg !== undefined || args.emoji !== undefined;
    const [id, emoji] = flags ? [args.msg ?? rest[0], args.emoji ?? rest[args.msg !== undefined ? 0 : 1]] : rest;
    const given = flags ? rest.length + (args.msg !== undefined) + (args.emoji !== undefined) : rest.length;
    if (!id || emoji === undefined || given !== 2) die(USAGE, 64);
    const jid = boundChat(await health(cfg), args.chat, true);
    const r = await call(cfg, "POST", `/chats/${encodeURIComponent(jid)}/react`, { id, emoji });
    if (r.status !== 200 || !r.data.id) sendFailed(r);
    process.stdout.write(r.data.id + "\n");
    return;
  }

  if (cmd === "read" && args.with) {
    if (args.chat) die("read takes --with or --chat, not both", 64);
    const found = resolveChat(await allChats(cfg), args.with);
    if (found.error) die(found.error);
    const jid = found.chat.jid;
    const data = await readPages(cfg, jid, args.limit);
    if (args.json) return void process.stdout.write(JSON.stringify(data, null, 2) + "\n");
    printMessages(args, jid, data);
    return;
  }

  if (cmd === "read") {
    const jid = boundChat(await health(cfg), args.chat);
    const r = await call(cfg, "GET", `/chats/${encodeURIComponent(jid)}/messages?limit=${args.limit}`);
    if (r.status !== 200) die(`read: ${r.status} ${r.data.error || ""}`.trim());
    if (args.json) return void process.stdout.write(JSON.stringify(r.data, null, 2) + "\n");
    printMessages(args, jid, r.data);
    return;
  }

  if (cmd === "chats") {
    if (rest.length) die(USAGE, 64);
    const all = await allChats(cfg);
    const q = args.q.trim().toLowerCase();
    const hits = q ? all.filter((c) => (c.name || "").toLowerCase().includes(q) || c.jid.toLowerCase().includes(q)) : all;
    const shown = hits.slice(0, args.limit);
    if (args.json) return void process.stdout.write(JSON.stringify({ chats: shown, matched: hits.length, total: all.length }, null, 2) + "\n");
    for (const c of shown)
      process.stdout.write(`${c.jid}  ${c.isGroup ? "group " : "person"}  ${c.lastTs ? when(c.lastTs) : "-"}  ${c.unread || 0} unread  ${c.name || ""}\n`);
    process.stderr.write(`siso-wa: ${shown.length} of ${hits.length} chats${q ? ` matching (${all.length} in all)` : ""}\n`);
    return;
  }

  if (cmd === "media") {
    const [jid, id] = rest;
    if (!jid || !id || rest.length !== 2 || !args.out) die(USAGE, 64);
    let res;
    try {
      res = await fetch(`${cfg.url}/media/${encodeURIComponent(jid)}/${encodeURIComponent(id)}`, {
        headers: { Authorization: `Bearer ${cfg.token}` }, signal: AbortSignal.timeout(90_000),
      });
    } catch (e) {
      die(`gateway unreachable at ${cfg.url} (${e.cause?.code || e.name}); safe to retry`, TEMPFAIL);
    }
    if (res.status === 403) die(`media: 403: ${READ_ALL_OFF}`);
    if (res.status !== 200) die(`media: ${res.status} ${(await res.text()).trim().slice(0, 200)}`, res.status === 502 ? TEMPFAIL : 1);
    const bytes = Buffer.from(await res.arrayBuffer());
    try {
      writeFileSync(args.out, bytes, { mode: 0o600, flag: "wx" });
    } catch (e) {
      die(`cannot write ${args.out} (${e.code || e.message})`, e.code === "EEXIST" ? 64 : 1);
    }
    process.stdout.write(`${args.out}  ${bytes.length} bytes  ${res.headers.get("content-type") || "?"}\n`);
    return;
  }

  die(`unknown command "${cmd}"\n${USAGE}`, 64);
}

// Run only as a program: the tests import the scan (linkFaults, unclean) and compare it with the gateway's Go port.
if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) main();

export { badLink, linkFaults, linkHosts, unclean, looksRandom, signinValue, compileRules, loadRules, LINK_HOSTS };
