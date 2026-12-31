// node --test apps/whatsapp-link/cli/siso-wa.test.mjs  (a fake gateway on loopback; fixture data only, nothing reaches WhatsApp)
import { test } from "node:test";
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { execFile } from "node:child_process";
import { mkdirSync, mkdtempSync, statSync, utimesSync, writeFileSync } from "node:fs";
import { createHash } from "node:crypto";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { readFileSync } from "node:fs";
import { build as buildScanVectors } from "./scan-vectors.mjs";
import { badLink, heldLines, linkHosts, loadRules, resolveChat } from "./siso-wa.mjs";

const CLI = join(dirname(fileURLToPath(import.meta.url)), "siso-wa.mjs");
const FIXTURE_RULES_PATH = join(dirname(fileURLToPath(import.meta.url)), "..", "testdata", "fixture-rules.json");
const FIXTURE_RULES = loadRules(FIXTURE_RULES_PATH, { required: true }).rules;
const TOKEN = "f".repeat(64);
const GROUP = "120000000000000002@g.us";
const CLIENT = "120000000000000003@g.us";
const DM = "100000000009@s.whatsapp.net";

function gateway(agentChats, onboardingChats = []) {
  const seen = [];
  const srv = createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      seen.push({ method: req.method, url: req.url, auth: req.headers.authorization, body });
      const send = (code, v) => {
        res.writeHead(code, { "Content-Type": "application/json" });
        res.end(JSON.stringify(v));
      };
      if (req.headers.authorization !== `Bearer ${TOKEN}`) return send(401, { error: "unauthorized" });
      if (req.url === "/health")
        return send(200, {
          link: { state: "connected", loggedIn: true, connected: true, since: 1763290000 },
          version: "0.3.0", sendEnabled: true, agentChats, agentOnboardingChats: onboardingChats, agentSendsDay: 1, agentSendPerDay: 20,
        });
      if (req.method === "POST" && [GROUP, CLIENT, PARTNER, ...onboardingChats].some((c) => req.url === `/chats/${encodeURIComponent(c)}/send`))
        return send(200, { id: JSON.parse(body).image ? "IMGID1" : "MSGID1" });
      if (req.url.startsWith(`/chats/${encodeURIComponent(GROUP)}/messages`))
        return send(200, {
          chat: { jid: GROUP, name: "Fixture Agent Group" },
          messages: [
            { ts: 1763290100, fromMe: true, kind: "text", text: "SISO agent: build is green" },
            { ts: 1763290200, fromMe: false, sender: "100000000002@s.whatsapp.net", senderName: "Fixture Bob", kind: "text", text: "thanks" },
          ],
        });
      send(403, { error: "forbidden" });
    });
  });
  return new Promise((ok) => srv.listen(0, "127.0.0.1", () => ok({ srv, seen, url: `http://127.0.0.1:${srv.address().port}` })));
}

/** A send's body without its idempotency key, after checking the CLI made one (a uuid unless --key set it). */
function sentBody(r, key = /^fixture-key:v1$/) {
  const { key: k, kind, ...rest } = JSON.parse(r.body);
  assert.match(k, key);
  assert.equal(kind, "proactive", "a post names its kind: the agent speaks first unless it answers a client");
  return rest;
}

function run(url, ...args) {
  return runEnv(url, "", ...args);
}

const FIXTURE_KEY = "fixture-key:v1";

// runEnv posts as the CLI is meant to be used: a proactive post names its --key. runRaw leaves the arguments as given.
function runEnv(url, extra, ...args) {
  if (args[0] === "post" && !args.some((a) => a === "--key" || a.startsWith("--key=") || a === "--kind" || a.startsWith("--kind=")))
    args = [...args, "--key", FIXTURE_KEY];
  return runRaw(url, extra, ...args);
}

// The web as the tests see it: every page answers 200 unless its host starts with a status (404.example.test) or "dead.".
// Loopback goes through, so the fake gateway still gets its calls. Nothing here reaches the internet.
const FAKE_WEB = "data:text/javascript," + encodeURIComponent(`
  const real = globalThis.fetch;
  globalThis.fetch = async (url, init) => {
    const host = new URL(url).hostname;
    if (host === "127.0.0.1") return real(url, init);
    if (host.startsWith("dead.")) throw Object.assign(new TypeError("fetch failed"), { cause: { code: "ECONNREFUSED" } });
    const status = parseInt(host, 10);
    return new Response("page", { status: status >= 200 ? status : 200 });
  };`);

function runRaw(url, extra, ...args) {
  const dir = mkdtempSync(join(tmpdir(), "siso-wa-"));
  const env = join(dir, "agent.env");
  writeFileSync(env, `# test\nWA_URL=${url}\nWA_AGENT_TOKEN=${TOKEN}\n${extra}`, { mode: 0o600 });
  return new Promise((ok) =>
    execFile("node", ["--import", FAKE_WEB, CLI, ...args], { env: { ...process.env, SISO_WA_ENV: env } }, (err, stdout, stderr) =>
      ok({ code: err ? err.code : 0, stdout, stderr }),
    ),
  );
}

test("no agent chat bound: post and read exit 2 and send nothing", async () => {
  const g = await gateway([]);
  try {
    const p = await run(g.url, "post", "x");
    assert.equal(p.code, 2);
    assert.match(p.stderr, /no agent chat bound yet: run deploy\/bind-agent-chat\.sh/);
    assert.equal((await run(g.url, "read")).code, 2);
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
    const h = await run(g.url, "health");
    assert.equal(h.code, 0);
    assert.match(h.stdout, /link connected \(logged in\).*agent chat: none bound/);
  } finally {
    g.srv.close();
  }
});

test("bound: post sends the text with the agent token and prints the id; read prints the chat", async () => {
  const g = await gateway([GROUP]);
  try {
    const p = await run(g.url, "post", "build", "is", "green");
    assert.equal(p.code, 0, p.stderr);
    assert.equal(p.stdout.trim(), "MSGID1");
    const sent = g.seen.find((r) => r.method === "POST");
    assert.equal(sent.auth, `Bearer ${TOKEN}`);
    assert.deepEqual(sentBody(sent), { text: "build is green" });
    const r = await run(g.url, "read", "--limit", "5");
    assert.equal(r.code, 0, r.stderr);
    assert.match(r.stdout, /agent: SISO agent: build is green/);
    assert.match(r.stdout, /Fixture Bob: thanks/);
    assert.ok(g.seen.some((q) => q.url.endsWith("/messages?limit=5")));
    assert.equal((await run(g.url, "post", "x", "--chat", "999@g.us")).code, 1, "an unbound chat is refused locally");
  } finally {
    g.srv.close();
  }
});

// A real 1x1 PNG and JPEG (the smallest valid files), so the CLI's own type check sees true signatures.
const PNG_1PX = Buffer.from(
  "89504e470d0a1a0a0000000d4948445200000001000000010806000000" + "1f15c4890000000d49444154789c636060606000000005000165a2c6a50000000049454e44ae426082",
  "hex",
);

function fixtureFile(name, bytes) {
  const dir = mkdtempSync(join(tmpdir(), "siso-wa-img-"));
  const p = join(dir, name);
  writeFileSync(p, bytes);
  return p;
}

test("post --image sends the picture base64 with its caption and prints the id", async () => {
  const g = await gateway([GROUP]);
  try {
    const file = fixtureFile("shot.png", PNG_1PX);
    const p = await run(g.url, "post", "--image", file, "--caption", "*6. Watch*\nthree shops");
    assert.equal(p.code, 0, p.stderr);
    assert.equal(p.stdout.trim(), "IMGID1");
    const sent = g.seen.find((r) => r.method === "POST");
    assert.equal(sent.auth, `Bearer ${TOKEN}`);
    assert.deepEqual(sentBody(sent), { image: PNG_1PX.toString("base64"), caption: "*6. Watch*\nthree shops" });
    const q = await run(g.url, "post", `--image=${file}`);
    assert.equal(q.code, 0, q.stderr);
    assert.deepEqual(sentBody(g.seen.filter((r) => r.method === "POST")[1]), { image: PNG_1PX.toString("base64"), caption: "" });
  } finally {
    g.srv.close();
  }
});

test("a group can require a reviewed image without quieting messages or other groups", async () => {
  const g = await gateway([GROUP, CLIENT]);
  const home = mkdtempSync(join(tmpdir(), "image-review-"));
  const env = join(home, "fixture.env");
  writeFileSync(env, "WA_URL=" + g.url + "\nWA_AGENT_TOKEN=" + TOKEN + "\n", { mode: 0o600 });
  const run = (chat, ...args) => new Promise(ok =>
    execFile("node", [CLI, "post", "--chat", chat, ...args],
      { env: { ...process.env, HOME: home, SISO_WA_ENV: env } }, (err, stdout, stderr) => ok({ code: err?.code ?? 0, stdout, stderr })));
  const file = fixtureFile("one.png", PNG_1PX);
  const hash = v => createHash("sha256").update(v).digest("hex");
  const room = join(home, ".local/share/siso-concierge/reviewed-images", hash(GROUP));
  const image = (key, text, path = file) => run(GROUP, "--image", path, "--key", key, "--caption", text);
  const posted = () => g.seen.filter(x => x.method === "POST").length;
  try {
    mkdirSync(room, { recursive: true, mode: 0o700 });
    const r = await image("one", "");
    assert.equal(r.code, 1);
    assert.match(r.stderr, /reviewed image publisher/);
    assert.ok(!r.stderr.includes(GROUP));
    assert.equal((await image("one", "sample")).code, 1);
    assert.equal(posted(), 0);
    mkdirSync(join(room, "publisher"), { mode: 0o700 });
    const marker = join(room, "publisher", hash(JSON.stringify(["one", hash(PNG_1PX), hash("sample")])));
    writeFileSync(marker, "", { mode: 0o600 });
    assert.equal((await image("two", "sample")).code, 1);
    assert.equal((await image("one", "different")).code, 1);
    assert.equal((await image("one", "sample", fixtureFile("two.png", Buffer.concat([PNG_1PX, Buffer.from("x")])))).code, 1);
    assert.equal(posted(), 0);
    assert.equal((await image("one", "sample")).code, 0);
    utimesSync(marker, 1, 1);
    assert.equal((await image("one", "sample")).code, 1);
    assert.equal((await run(GROUP, "--key", "two", "fixture")).code, 0);
    assert.equal((await run(CLIENT, "--image", file, "--key", "three")).code, 0);
    assert.equal(posted(), 3);
  } finally { g.srv.close(); }
});

test("post --image refuses a wrong type, a missing file, an oversize file or text beside it, sending nothing", async () => {
  const g = await gateway([GROUP]);
  try {
    const gif = fixtureFile("a.png", Buffer.from("GIF89a" + "x".repeat(20)));
    const r1 = await run(g.url, "post", "--image", gif, "--caption", "x");
    assert.equal(r1.code, 64);
    assert.match(r1.stderr, /only PNG or JPEG/);
    const r2 = await run(g.url, "post", "--image", "/nonexistent/shot.png");
    assert.equal(r2.code, 64);
    assert.match(r2.stderr, /cannot read/);
    const big = fixtureFile("big.png", Buffer.concat([PNG_1PX, Buffer.alloc(5 * 1024 * 1024)]));
    const r3 = await run(g.url, "post", "--image", big);
    assert.equal(r3.code, 64);
    assert.match(r3.stderr, /max 5 MB/);
    const ok = fixtureFile("ok.png", PNG_1PX);
    const r4 = await run(g.url, "post", "--image", ok, "loose", "text");
    assert.equal(r4.code, 64);
    assert.match(r4.stderr, /--caption/);
    const r5 = await run(g.url, "post", "--caption", "no image");
    assert.equal(r5.code, 64);
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
  } finally {
    g.srv.close();
  }
});

// Partner-owned client rules: a post to a client's chat holds no IP, key, sign-in or restricted brand term, and a
// link only to configured hosts (https, nothing that looks like a sign-in). Each seeded draft below is made up.
const CLIENT_ENV = `WA_CLIENT_CHATS=${CLIENT}\nWA_RULES_FILE=${FIXTURE_RULES_PATH}\n`;
const UNCLEAN_DRAFTS = [
  ["a link to a host off the allow list", "Henrik, update: see the demo at https://demo.example.test/stock"],
  ["a link without https://", "Henrik, update: new page at os-demo.northbeam.space"],
  ["a link without https://", "Henrik, update: open www.example please"],
  ["an IP address", "Henrik, update: server at 100.64.12.7 is back up"],
  ["an email address", "Henrik, update: send file to staff@example.test"],
  ["a key", "Henrik, update: new key " + "sk-proj-" + "A1b2C3d4E5f6G7h8I9j0K1l2"], // gitleaks:allow (made up)
  ["a key", "Henrik, update: token " + "Zq7".repeat(12)], // gitleaks:allow (made up)
  ["a sign-in", "Henrik, update: adgangskode: changeme"],
];

test("a client's chat: a post holding a bad link, IP, email, key, sign-in or brand term is refused and nothing is sent", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const [what, text] of UNCLEAN_DRAFTS) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, text);
      assert.equal(p.code, 1, `${what}: ${text}`);
      assert.match(p.stderr, new RegExp(`refused: .*client's chat and the post holds .*${what}`), text);
      for (const word of text.split(/\s+/).filter((w) => /[.@:\d]/.test(w) && w.length > 5))
        assert.ok(!p.stderr.includes(word), `the refusal never prints the value (${what})`);
    }
    const img = fixtureFile("c.png", PNG_1PX);
    const c = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, "--image", img, "--caption", "send to henrik@example.test");
    assert.equal(c.code, 1, "a caption is held too");
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
  } finally {
    g.srv.close();
  }
});

// Non-partner client chats allow their own portal hosts and brand words; partner-owned chats refuse them.
const PARTNER = "120000000000000004@g.us";
const BRAND_ENV = `WA_CLIENT_CHATS=${CLIENT},${PARTNER}\nWA_PARTNER_OWNED_CHATS=${PARTNER}\nWA_RULES_FILE=${FIXTURE_RULES_PATH}\n`;

test("restricted brand terms are refused only in a partner-owned client's chat, never in the brand's own", async () => {
  const g = await gateway([GROUP, CLIENT, PARTNER]);
  try {
    // Client's own ZEST chat (not partner-owned): ZEST is its product.
    const own = await runEnv(g.url, BRAND_ENV, "post", "--chat", CLIENT, "Marek, the new ZEST build is ready at https://hub.zestapp.org/status");
    assert.equal(own.code, 0, own.stderr);
    // Partner-owned (Øresund Bakery): restricted brand terms never show.
    for (const text of ["Henrik, this came from ZEST", "new zest release", "built with acme-kit", "Acme Kit v2"]) {
      const p = await runEnv(g.url, BRAND_ENV, "post", "--chat", PARTNER, text);
      assert.equal(p.code, 1, text);
      assert.match(p.stderr, /the word ZEST|acme-kit/, text);
    }
    assert.equal((await runEnv(g.url, BRAND_ENV, "post", "--chat", PARTNER, "Henrik, Øresund Bakery stock updated")).code, 0);
    assert.equal(g.seen.filter((r) => r.method === "POST").length, 2, "only the two clean posts went");
  } finally {
    g.srv.close();
  }
});

test("links to configured hosts go to a client's chat; a look-alike host does not", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const ok of ["see https://hub.zestapp.org/status", "see https://hq.zestapp.org/b/map-1", "see https://zestapp.org/", "see https://bakery.northbeam.space/stock", "see https://app.northbeam.space/stock"]) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, ok);
      assert.equal(p.code, 0, `${ok}: ${p.stderr}`);
    }
    for (const bad of ["see https://zestapp.org.evil.test/x", "see https://evil-zestapp.org/x", "see https://zestapp.org:8443/x"]) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, bad);
      assert.equal(p.code, 1, bad);
    }
    // WA_LINK_HOSTS still replaces the rules file list outright.
    const only = await runEnv(g.url, CLIENT_ENV + "WA_LINK_HOSTS=shop.example.test\n", "post", "--chat", CLIENT, "see https://hub.zestapp.org/x");
    assert.equal(only.code, 1);
  } finally {
    g.srv.close();
  }
});

test("the fixture allow list covers hq. and hub.zestapp.org, *.northbeam.space, and nothing that only looks like them", () => {
  const hosts = linkHosts(FIXTURE_RULES.linkHosts.join(","));
  for (const h of ["hq.zestapp.org", "hub.zestapp.org", "zestapp.org", "os-demo.northbeam.space", "app.northbeam.space"]) {
    assert.equal(badLink(`https://${h}/b/x`, hosts, FIXTURE_RULES), "", h);
  }
  for (const h of ["zestapp.org.evil.test", "evil-zestapp.org", "northbeam.space.evil.test", "notnorthbeam.space"]) {
    assert.notEqual(badLink(`https://${h}/b/x`, hosts, FIXTURE_RULES), "", h);
  }
});

test("--kind and --key: a proactive post must name its key; a reply must name the message; nothing is invented per run", async () => {
  const g = await gateway([GROUP]);
  try {
    const a = await runRaw(g.url, "", "post", "no key here");
    assert.equal(a.code, 64, a.stderr);
    assert.match(a.stderr, /--kind proactive needs --key/);
    const b = await runRaw(g.url, "", "post", "--kind", "reply", "no id here");
    assert.equal(b.code, 64, b.stderr);
    assert.match(b.stderr, /--reply-to/);
    const c = await runRaw(g.url, "", "post", "--kind", "shout", "--key", "k", "x");
    assert.equal(c.code, 64, c.stderr);
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
    const d = await runRaw(g.url, "", "post", "--kind", "reply", "--reply-to", "ASK1", "on it");
    assert.equal(d.code, 0, d.stderr);
    assert.deepEqual(JSON.parse(g.seen.find((r) => r.method === "POST").body), { text: "on it", kind: "reply", replyTo: "ASK1" });
    const e = await runRaw(g.url, "", "post", "--key", "wave-4:v1", "--kind", "proactive", "card");
    assert.equal(e.code, 0, e.stderr);
    assert.deepEqual(JSON.parse(g.seen.filter((r) => r.method === "POST")[1].body), { text: "card", kind: "proactive", key: "wave-4:v1" });
  } finally {
    g.srv.close();
  }
});

test("the gateway's answers: 202 queued for quiet hours exits 0 and prints the queue id; 423, 422 and 403 exit 1 with their code", async () => {
  const g = await scripted([
    [202, { code: "quiet_hours", qid: "q1abc", notBefore: Date.UTC(2026, 11, 9, 0, 30) }],
    [200, { id: "MSGID1", deduped: true }],
    [423, { code: "chat_paused", error: "the client asked us to stop", stop: true }],
    [422, { code: "jargon", error: "say it the way the client would", class: "commit-hash" }],
    [422, { code: "unclean", error: "scan refused", found: ["an IP address"] }],
    [403, { code: "reply_window_closed", error: "that message is older than the reply window" }],
  ]);
  try {
    const a = await runRetry(g.url, "", "post", "--key", "k1", "card");
    assert.equal(a.code, 0, a.stderr);
    assert.equal(a.stdout.trim(), "q1abc");
    assert.match(a.stderr, /queued q1abc until 2026-12-09 00:30Z/);
    const b = await runRetry(g.url, "", "post", "--key", "k1", "card");
    assert.equal(b.code, 0);
    assert.match(b.stderr, /already sent/);
    for (const [want] of [["chat_paused"], ["jargon"], ["unclean"], ["reply_window_closed"]]) {
      const r = await runRetry(g.url, "", "post", "--key", "k2", "card");
      assert.equal(r.code, 1, r.stderr);
      assert.match(r.stderr, new RegExp(`\\[${want}\\]`));
    }
  } finally {
    g.srv.close();
  }
});

test("read marks a message the gateway tagged agent:true, with either label, and not a line the owner typed", async () => {
  const srv = await new Promise((ok) => {
    const s = createServer((req, res) => {
      res.writeHead(200, { "Content-Type": "application/json" });
      if (req.url === "/health") return res.end(JSON.stringify({ link: { state: "connected" }, version: "0.6.0", agentChats: [GROUP] }));
      res.end(JSON.stringify({ chat: { jid: GROUP, name: "G" }, messages: [
        { ts: 1763290100, fromMe: true, agent: true, kind: "text", text: "a new label nobody sniffs" },
        { ts: 1763290110, fromMe: true, kind: "text", text: "✦ an older row, legacy fallback" },
        { ts: 1763290120, fromMe: true, kind: "text", text: "SISO agent: an even older row" },
        { ts: 1763290130, fromMe: true, kind: "text", text: "Owner typed this on phone" },
      ] }));
    }).listen(0, "127.0.0.1", () => ok(s));
  });
  try {
    const r = await run(`http://127.0.0.1:${srv.address().port}`, "read");
    assert.equal(r.code, 0, r.stderr);
    const lines = r.stdout.trim().split("\n").slice(1);
    assert.deepEqual(lines.map((l) => l.split("  ")[1].split(":")[0]), ["agent", "agent", "agent", "owner"]);
  } finally {
    srv.close();
  }
});

test("a client's chat: a clean post with numbers, dates and times goes; other chats are not scanned", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    const clean = "Henrik from Øresund Bakery, update: 1,130 items checked, 98.5% pass. Price 2,450 DKK. At 08:30 on 02/12 v1.2 ran.";
    const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, clean);
    assert.equal(p.code, 0, p.stderr);
    const q = await runEnv(g.url, CLIENT_ENV, "post", "--chat", GROUP, "build at https://example.test is green");
    assert.equal(q.code, 0, "the agent group is not a client's chat");
    const r = await run(g.url, "post", "--chat", CLIENT, "see https://example.test/x");
    assert.equal(r.code, 0, "without WA_CLIENT_CHATS no chat is scanned");
    assert.equal(g.seen.filter((x) => x.method === "POST").length, 3);
  } finally {
    g.srv.close();
  }
});

// Words and menu paths go; a real credential still does not. Every credential below is made up.
const REAL_SIGNINS = [
  ["a sign-in", "Henrik, adgangskode: changeme"],
  ["a sign-in", "Henrik, adgangskode = changeme"],
  ["a sign-in", "Henrik, password: hunter2"],
  ["a sign-in", "Henrik, Adgangskode：changeme"],
  ["a sign-in", "Henrik, brugernavn: henrik.o"],
  ["a sign-in", "Henrik, token: abc123def456"], // gitleaks:allow (made up)
  ["a sign-in", "Henrik, API key: Ab3dE5gH7"], // gitleaks:allow (made up)
  ["a sign-in", "Henrik, API_KEY=mysecretvalue"], // gitleaks:allow (made up)
  ["a sign-in", "Henrik, secret: `supersecret`"], // gitleaks:allow (made up)
  ["a sign-in", "Henrik, engangs-kode: 482913"],
  ["a sign-in", "Henrik, OTP 482913"],
  ["a sign-in", "Henrik, bekræftelseskode: 482913"],
  ["a sign-in", "Henrik, your verification code is 482913"],
  ["a key", "Henrik, -----BEGIN OPENSSH PRIVATE KEY----- b3BlbnNzaC1rZXk"],
  ["a key", "Henrik, key " + "sk-" + "ant-api03-" + "Ab1Cd2Ef3Gh4Ij5Kl6"], // gitleaks:allow (made up)
  ["a link that looks like a sign-in", "Henrik, open https://app.northbeam.space/adgang/" + "Zq7Xk2Lm9Pa4Rt8W"], // /adgang/<token>
  ["a link that looks like a sign-in", "Henrik, open https://app.northbeam.space/adgang#abc"],
  ["a link that looks like a sign-in", "Henrik, open https://app.northbeam.space/m/bruger-link?token=abc"],
  ["a link that looks like a sign-in", "Henrik, open https://app.northbeam.space/m/bruger-link/abc"],
  ["a link that looks like a sign-in", "Henrik, open https://app.northbeam.space/api/port/ind?kode=482913"],
  ["a link that looks like a sign-in", "Henrik, open https://app.northbeam.space/logind?code=abc"],
];
const CLEAN_DRAFTS = [
  "Henrik, the admin menu has https://app.northbeam.space/m/bruger-link to issue links for staff.",
  "Henrik, open https://app.northbeam.space/m/bruger-link.",
  "Henrik, open (https://app.northbeam.space/m/bruger-link), new button added",
  "Henrik, added an API key field and an invite staff button in settings.",
  "Henrik, API key: created in Settings, and invite staff: click Invite.",
  "Henrik, token: handled automatically by the system.",
  "Henrik, secret: just explaining how it works.",
  "Henrik, tests pass: 12/12, with 2 waiting.",
  "Henrik, new login codes are sent separately to each person.",
  "Henrik, sent 4821 messages, 98.5% delivered.", // a number is not a code
];

test("a client's chat: a real sign-in, token, magic link, OTP or key is still refused, by name, never echoed", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const [what, text] of REAL_SIGNINS) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, text);
      assert.equal(p.code, 1, `${what}: ${text}`);
      assert.match(p.stderr, new RegExp(`refused: .*client's chat and the post holds .*${what}`), text);
    }
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
  } finally {
    g.srv.close();
  }
});

test("a client's chat: the menu path /m/bruger-link and plain words like API key go", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const text of CLEAN_DRAFTS) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, text);
      assert.equal(p.code, 0, `${text}\n${p.stderr}`);
    }
    const img = fixtureFile("clean.png", PNG_1PX);
    const c = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, "--image", img, "--caption", CLEAN_DRAFTS[0]);
    assert.equal(c.code, 0, `a caption with the menu path goes: ${c.stderr}`);
    assert.equal(g.seen.filter((x) => x.method === "POST").length, CLEAN_DRAFTS.length + 1);
  } finally {
    g.srv.close();
  }
});

// Links in a client's chat: a link to allowed pages goes; anything that could carry a sign-in or private address does not.
const OWN_LINKS = [
  "Henrik, new guide: https://guide.northbeam.space/",
  "Henrik, video 2 at https://guide.northbeam.space/video-2#intro.",
  "Henrik, stock page: https://app.northbeam.space/stock/inventory?tab=today (click it)",
  "Henrik, login page: https://app.northbeam.space/login",
  "Henrik, two pages: https://northbeam.space/bakery and https://guide.northbeam.space/da/lesson-1.",
  "Henrik, staging: https://bakery.northbeam.space/stock/receiving",
  "Henrik, status: https://board.northbeam.space",
  "Henrik, status: https://board.northbeam.space/#today",
  "Henrik, catalogue: https://app.northbeam.space/m/cat",
  "Henrik, order 12: https://app.northbeam.space/orders/12?tab=details",
];
const TOKEN_43 = "Qm9" + "x7Kp2" + "Lw8Zr5Tn3Vb6Yc1Hd4Jf0Gs9Ue7Ia2Ok5"; // made up, the shape of a 32-byte base64url token
const BAD_LINKS = [
  ["a link without https://", "http://guide.northbeam.space/"],
  ["a link without https://", "ftp://guide.northbeam.space/file"],
  ["a link without https://", "guide.northbeam.space/video-2"],
  ["a link to an IP address", "https://100.64.12.7/stock"],
  ["a link to an IP address", "https://[fd7a:115c:a1e0::1]/stock"],
  ["a link to localhost", "https://localhost/stock"],
  ["a link to a tailnet name", "https://box.tail1234.ts.net/stock"],
  ["a link to a host off the allow list", "https://mac-mini/stock"],
  ["a link to a host off the allow list", "https://northbeam.space.example.test/"],
  ["a link to a host off the allow list", "https://evilnorthbeam.space/"],
  ["a link with a port", "https://guide.northbeam.space:8443/"],
  ["a link with a sign-in in it", "https://staff:changeme@guide.northbeam.space/"],
  ["a link that looks like a sign-in (path /adgang)", "https://app.northbeam.space/adgang#abc123"],
  ["a link that looks like a sign-in (path /adgang)", `https://app.northbeam.space/adgang#${TOKEN_43}`],
  ["a link that looks like a sign-in (path /invite)", "https://app.northbeam.space/invite/x7k2p9"],
  ["a link that looks like a sign-in (path /login)", "https://app.northbeam.space/login?next=/stock"],
  ["a link that looks like a sign-in (path /port)", "https://app.northbeam.space/api/port/ind?kode=x7k2p9"],
  ["a link that looks like a sign-in (path /ind)", "https://app.northbeam.space/b/sso-app/ind?kode=x7k2p9"],
  ["a link that looks like a sign-in (query token)", "https://guide.northbeam.space/?token=x7k2p9"],
  ["a link that looks like a sign-in (query kode)", "https://app.northbeam.space/stock?kode=4821"],
  ["a link that looks like a sign-in (query X-Amz-Signature)", "https://guide.northbeam.space/v.mp4?X-Amz-Signature=ab12"],
  ["a link that looks like a sign-in (query sig)", "https://guide.northbeam.space/v.mp4?sig=ab12&exp=99"],
  ["a link that looks like a sign-in (#fragment code)", "https://guide.northbeam.space/#code=x7k2p9"],
  ["a link that looks like a sign-in (#fragment holds a random string)", `https://guide.northbeam.space/#${TOKEN_43}`],
  ["a link that looks like a sign-in (query holds a random string)", "https://guide.northbeam.space/?v=7f3a9c2e1b4d8a6f"],
  ["a link that looks like a sign-in (path holds a random string)", "https://guide.northbeam.space/s/k8Jw2xQ9pL4mZ7vR"],
  ["a link inside a link", "https://guide.northbeam.space/go?next=https%3A%2F%2Fexample.test"],
  ["a link inside a link", "https://guide.northbeam.space/go?next=%2F%2Fexample.test"],
  ["a link with an @ or \\", "https://guide.northbeam.space\\@example.test/"],
  ["a link that looks like a sign-in (path /auth)", "https://bakery.northbeam.space/auth/callback?code=x7k2p9"],
  ["a link that looks like a sign-in (query access_token)", "https://board.northbeam.space/?access_token=x7k2p9"],
  ["a link that looks like a sign-in (#fragment holds a random string)", `https://bakery.northbeam.space/m/cat#${TOKEN_43}`],
  ["a link to an IP address", "https://127.0.0.1/m/cat"],
  ["a link to a tailnet name", "https://bakery.tail1234.ts.net/m/cat"],
  ["a link to a host off the allow list", "https://bakery.northbeam.space.evil.test/m/cat"],
];

test("a client's chat: https links to allowed pages go, in a post and a caption", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const text of OWN_LINKS) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, text);
      assert.equal(p.code, 0, `${text}: ${p.stderr}`);
    }
    const img = fixtureFile("g.png", PNG_1PX);
    const c = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, "--image", img, "--caption", OWN_LINKS[0]);
    assert.equal(c.code, 0, c.stderr);
    assert.equal(g.seen.filter((x) => x.method === "POST").length, OWN_LINKS.length + 1);
  } finally {
    g.srv.close();
  }
});

test("a client's chat: a link that could carry a sign-in or a private address is refused by name, never echoed", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const [what, link] of BAD_LINKS) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, `Henrik, see ${link} please`);
      assert.equal(p.code, 1, `${what}: ${link}`);
      assert.ok(p.stderr.includes(what), `${link}\nwant: ${what}\ngot: ${p.stderr}`);
      assert.ok(!p.stderr.includes(link), `the refusal never prints the link (${link})`);
      for (const secret of [TOKEN_43, "x7k2p9", "changeme", "4821", "7f3a9c2e1b4d8a6f", "k8Jw2xQ9pL4mZ7vR", "100.64.12.7", "tail1234"])
        assert.ok(!p.stderr.includes(secret), `the refusal never prints a value (${secret})`);
    }
    const img = fixtureFile("b.png", PNG_1PX);
    const c = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, "--image", img, "--caption", `see ${BAD_LINKS[12][1]}`);
    assert.equal(c.code, 1, "a caption's link is held too");
    assert.match(c.stderr, /path \/adgang/);
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
  } finally {
    g.srv.close();
  }
});

test("a client's chat: WA_LINK_HOSTS replaces the allow list; a tailnet, IP, localhost or one-word entry never opens", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    const env = `${CLIENT_ENV}WA_LINK_HOSTS=example.test, ts.net,localhost,100.64.12.7,mybox\n`;
    const ok = await runEnv(g.url, env, "post", "--chat", CLIENT, "see https://shop.example.test/a");
    assert.equal(ok.code, 0, ok.stderr);
    const off = await runEnv(g.url, env, "post", "--chat", CLIENT, "see https://guide.northbeam.space/");
    assert.match(off.stderr, /a link to a host off the allow list/);
    for (const [what, link] of [["a link to a tailnet name", "https://x.tail1234.ts.net/"], ["a link to localhost", "https://localhost/"], ["a link to an IP address", "https://100.64.12.7/"], ["a link to a host off the allow list", "https://mybox/stock"]]) {
      const p = await runEnv(g.url, env, "post", "--chat", CLIENT, `see ${link}`);
      assert.equal(p.code, 1, link);
      assert.ok(p.stderr.includes(what), `${link}: ${p.stderr}`);
    }
    assert.equal(g.seen.filter((x) => x.method === "POST").length, 1);
  } finally {
    g.srv.close();
  }
});

// A gateway whose send (or react) answers come from a script, one per try; health always answers, bound to GROUP.
function scripted(answers) {
  const seen = [];
  const srv = createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      const send = (code, v) => {
        res.writeHead(code, { "Content-Type": "application/json" });
        res.end(JSON.stringify(v));
      };
      if (req.url === "/health")
        return send(200, {
          link: { state: "connected", loggedIn: true, connected: true }, version: "0.5.0", sendEnabled: true,
          agentChats: [GROUP], reactOnlyChats: [DM], agentSendsDay: 3, agentSendPerDay: 0,
          agentBreaker: { burst: 8, burstWindowSec: 600, unanswered: 6, dedupeSec: 60, react: true },
        });
      seen.push({ method: req.method, url: req.url, body });
      const [code, v] = answers.shift() ?? [500, { error: "script ran out" }];
      if (code === "hang") return; // no answer: the CLI's timeout or the server closing ends it
      send(code, v);
    });
  });
  return new Promise((ok) => srv.listen(0, "127.0.0.1", () => ok({ srv, seen, url: `http://127.0.0.1:${srv.address().port}` })));
}

function runRetry(url, waits, ...args) {
  if (args[0] === "post" && !args.some((a) => a === "--key" || a.startsWith("--key=") || a === "--kind" || a.startsWith("--kind=")))
    args = [...args, "--key", FIXTURE_KEY];
  const dir = mkdtempSync(join(tmpdir(), "siso-wa-"));
  const env = join(dir, "agent.env");
  writeFileSync(env, `WA_URL=${url}\nWA_AGENT_TOKEN=${TOKEN}\n`, { mode: 0o600 });
  return new Promise((ok) =>
    execFile("node", ["--import", FAKE_WEB, CLI, ...args], { env: { ...process.env, SISO_WA_ENV: env, SISO_WA_RETRY_MS: waits } }, (err, stdout, stderr) =>
      ok({ code: err ? err.code : 0, stdout, stderr }),
    ),
  );
}

test("health shows the breaker, not a daily cap", async () => {
  const g = await scripted([]);
  try {
    const h = await runRetry(g.url, "", "health");
    assert.equal(h.code, 0, h.stderr);
    assert.match(h.stdout, /agent sends today 3 · breaker 8 a chat per 10 min, 6 unanswered, reactions on/);
    assert.doesNotMatch(h.stdout, /\/20/);
  } finally {
    g.srv.close();
  }
});

test("a link that is reconnecting (503, 502 websocket not connected, 504) is retried with the same key until it goes", async () => {
  const g = await scripted([
    [503, { error: "link not connected (reconnecting)", retryAfterMs: 15 }],
    [502, { error: "link not connected (reconnecting): websocket not connected" }],
    [504, {}],
    [200, { id: "MSGID9" }],
  ]);
  try {
    const p = await runRetry(g.url, "10,10,10", "post", "build is green");
    assert.equal(p.code, 0, p.stderr);
    assert.equal(p.stdout.trim(), "MSGID9");
    assert.equal(g.seen.length, 4);
    const keys = new Set(g.seen.map((r) => JSON.parse(r.body).key));
    assert.equal(keys.size, 1, "every try carries the same idempotency key");
    assert.match(p.stderr, /trying again/);
  } finally {
    g.srv.close();
  }
});

test("retries run out: exit 75 (not sent yet, safe to retry), never a permanent failure", async () => {
  const g = await scripted([[503, { error: "link not connected (reconnecting)" }], [503, { error: "link not connected (reconnecting)" }]]);
  try {
    const p = await runRetry(g.url, "10", "post", "--key", "draft-42", "x");
    assert.equal(p.code, 75, p.stderr);
    assert.match(p.stderr, /not sent yet 503/);
    assert.equal(g.seen.length, 2);
    assert.equal(JSON.parse(g.seen[0].body).key, "draft-42", "--key is passed through");
  } finally {
    g.srv.close();
  }
});

test("a gateway that cannot be reached exits 75", async () => {
  const g = await scripted([]);
  const url = g.url;
  await new Promise((ok) => g.srv.close(ok));
  const p = await runRetry(url, "10", "health");
  assert.equal(p.code, 75, p.stderr);
  assert.match(p.stderr, /gateway unreachable.*safe to retry/);
});

test("a 502 that may have gone is not retried (no double post); the burst breaker exits 75; the runaway breaker exits 1", async () => {
  const g = await scripted([
    [502, { error: "context deadline exceeded" }],
    [429, { error: "burst breaker: 8 agent sends to this chat in 10m0s", retryAfterMs: 120000 }],
    [429, { error: "runaway breaker: 6 agent sends in a row with no answer from this chat" }],
  ]);
  try {
    const a = await runRetry(g.url, "10,10", "post", "one");
    assert.equal(a.code, 1, a.stderr);
    const b = await runRetry(g.url, "10,10", "post", "two");
    assert.equal(b.code, 75, b.stderr);
    assert.match(b.stderr, /retry in 120 s/);
    const c = await runRetry(g.url, "10,10", "post", "three");
    assert.equal(c.code, 1, c.stderr);
    assert.match(c.stderr, /refused 429: runaway breaker/);
    assert.equal(g.seen.length, 3, "none of them was retried in place");
  } finally {
    g.srv.close();
  }
});

test("429 too fast waits and goes; a duplicate prints the id already sent and exits 0", async () => {
  const g = await scripted([
    [429, { error: "too fast", retryAfterMs: 20 }],
    [200, { id: "MSGID2" }],
    [409, { error: "duplicate: the same message went to this chat 3 s ago", duplicateOf: "MSGID2" }],
  ]);
  try {
    const a = await runRetry(g.url, "10", "post", "same");
    assert.equal(a.code, 0, a.stderr);
    const b = await runRetry(g.url, "10", "post", "same");
    assert.equal(b.code, 0, b.stderr);
    assert.equal(b.stdout.trim(), "MSGID2");
    assert.match(b.stderr, /not sent again/);
  } finally {
    g.srv.close();
  }
});

test("a react-only chat takes a reaction (positional or --msg/--emoji) and never a post", async () => {
  const g = await scripted([[200, { id: "R1" }], [200, { id: "R2" }]]);
  try {
    const a = await runRetry(g.url, "", "react", "--chat", DM, "MSG1", "👀");
    assert.equal(a.code, 0, a.stderr);
    const b = await runRetry(g.url, "", "react", "--chat", DM, "--msg", "MSG1", "--emoji", "✅");
    assert.equal(b.code, 0, b.stderr);
    assert.equal(g.seen[0].url, `/chats/${encodeURIComponent(DM)}/react`);
    assert.deepEqual(JSON.parse(g.seen[0].body), { id: "MSG1", emoji: "👀" });
    assert.deepEqual(JSON.parse(g.seen[1].body), { id: "MSG1", emoji: "✅" });
    const p = await runRetry(g.url, "", "post", "--chat", DM, "hej");
    assert.equal(p.code, 1);
    assert.match(p.stderr, /react-only chat: agents may only react there; send text in the group chat/);
    assert.equal(g.seen.length, 2, "the post never reached the gateway");
    assert.equal((await runRetry(g.url, "", "react", "--chat", DM, "--msg", "MSG1")).code, 64, "an emoji is needed");
  } finally {
    g.srv.close();
  }
});

test("--reply-to quotes a message; react sends one emoji to it", async () => {
  const g = await scripted([[200, { id: "MSGID3" }], [200, { id: "REACT1" }]]);
  try {
    const p = await runRetry(g.url, "", "post", "--reply-to", "ASK1", "færdig");
    assert.equal(p.code, 0, p.stderr);
    assert.equal(JSON.parse(g.seen[0].body).replyTo, "ASK1");
    const r = await runRetry(g.url, "", "react", "ASK1", "👀");
    assert.equal(r.code, 0, r.stderr);
    assert.equal(g.seen[1].url, `/chats/${encodeURIComponent(GROUP)}/react`);
    assert.deepEqual(JSON.parse(g.seen[1].body), { id: "ASK1", emoji: "👀" });
    assert.equal((await runRetry(g.url, "", "react", "ASK1")).code, 64, "react needs an emoji");
  } finally {
    g.srv.close();
  }
});

test("poll sends a one-tap poll to the agent group with its key; quiet hours exit 75 and nothing is queued", async () => {
  const g = await scripted([
    [200, { id: "POLL1" }],
    [200, { id: "POLL1", deduped: true }],
    [425, { code: "quiet_hours", error: "a poll is not sent in the client's quiet hours", notBefore: Date.UTC(2026, 11, 9, 0, 30) }],
    [429, { error: "too fast", retryAfterMs: 20 }],
    [200, { id: "POLL2" }],
  ]);
  try {
    const a = await runRetry(g.url, "", "poll", "--key", "wave-4:poll", "Is the new schedule page right?", "Yes", "Not yet");
    assert.equal(a.code, 0, a.stderr);
    assert.equal(a.stdout.trim(), "POLL1");
    assert.equal(g.seen[0].url, "/group/poll");
    assert.deepEqual(JSON.parse(g.seen[0].body), {
      chat: GROUP, question: "Is the new schedule page right?", options: ["Yes", "Not yet"], selectable_count: 1, key: "wave-4:poll",
    });
    const b = await runRetry(g.url, "", "poll", "--key", "wave-4:poll", "Is the new schedule page right?", "Yes", "Not yet");
    assert.equal(b.code, 0, b.stderr);
    assert.match(b.stderr, /already sent/);
    const c = await runRetry(g.url, "", "poll", "--key", "wave-5:poll", "Ready?", "Yes", "No");
    assert.equal(c.code, 75, c.stderr);
    assert.match(c.stderr, /\[quiet_hours\].*after 2026-12-09 00:30Z/);
    // right after an image send the gateway says "too fast": the poll waits and goes, it is never dropped
    const d = await runRetry(g.url, "10", "poll", "--key", "wave-6:poll", "Ready?", "Yes", "No");
    assert.equal(d.code, 0, d.stderr);
    assert.equal(d.stdout.trim(), "POLL2");
    for (const bad of [["poll", "Ready?", "Yes", "No"], ["poll", "--key", "k", "Ready?", "Yes"], ["poll", "--key", "k"]])
      assert.equal((await runRetry(g.url, "", ...bad)).code, 64, bad.join(" "));
    assert.equal(g.seen.length, 5, "a poll with no key, one option or no question never reaches the gateway");
  } finally {
    g.srv.close();
  }
});

test("edit changes an agent's own message; past WhatsApp's window it exits 3 so the caller posts a follow-up", async () => {
  const g = await scripted([
    [200, { id: "MSGID1", edited: true }],
    [200, { id: "MSGID1", unchanged: true }],
    [409, { code: "edit_window_closed", error: "WhatsApp changes a message's words only for a short while", windowMin: 15, ageSec: 4000 }],
    [404, { code: "not_agent_message", error: "no message the assistant sent to this chat has that id" }],
  ]);
  try {
    const a = await runRetry(g.url, "", "edit", "MSGID1", "✅ Task done ·", "the schedule page");
    assert.equal(a.code, 0, a.stderr);
    assert.equal(a.stdout.trim(), "MSGID1");
    assert.equal(g.seen[0].url, `/chats/${encodeURIComponent(GROUP)}/edit`);
    assert.deepEqual(JSON.parse(g.seen[0].body), { id: "MSGID1", text: "✅ Task done · the schedule page" });
    const b = await runRetry(g.url, "", "edit", "MSGID1", "✅ Task done · the schedule page");
    assert.equal(b.code, 0, b.stderr);
    assert.match(b.stderr, /already says this/);
    const c = await runRetry(g.url, "", "edit", "MSGID0", "✅ Task done");
    assert.equal(c.code, 3, c.stderr);
    assert.match(c.stderr, /\[edit_window_closed\].*15 minutes.*--reply-to/);
    const d = await runRetry(g.url, "", "edit", "OWNERS", "changed");
    assert.equal(d.code, 1, d.stderr);
    assert.match(d.stderr, /\[not_agent_message\]/);
    assert.equal((await runRetry(g.url, "", "edit", "MSGID1")).code, 64, "edit needs the new words");
    assert.equal(g.seen.length, 4);
  } finally {
    g.srv.close();
  }
});

test("--voice names the label; --chat picks the group; read --ids prints each message's id; the help names them all", async () => {
  const g = await scripted([[200, { id: "MSGID4" }], [200, { chat: { jid: GROUP, name: "G" }, messages: [
    { id: "ASK7", ts: 1763290200, fromMe: false, senderName: "Fixture Bob", kind: "text", text: "can you check the page?" },
    { id: "BOT8", ts: 1763290260, fromMe: true, agent: true, kind: "text", text: "🤖 Task set · check the page" },
  ] }]]);
  try {
    const p = await runRetry(g.url, "", "post", "--chat", GROUP, "--voice", "bot", "--key", "task:7:done", "--reply-to", "ASK7", "✅ Task done · the page");
    assert.equal(p.code, 0, p.stderr);
    assert.deepEqual(JSON.parse(g.seen[0].body), { text: "✅ Task done · the page", kind: "proactive", replyTo: "ASK7", key: "task:7:done", voice: "bot" });
    const r = await runRetry(g.url, "", "read", "--ids");
    assert.equal(r.code, 0, r.stderr);
    assert.match(r.stdout, /^ASK7  \S+ \S+  Fixture Bob: can you check the page\?$/m);
    assert.match(r.stdout, /^BOT8  \S+ \S+  agent: 🤖 Task set/m);
    assert.equal((await runRetry(g.url, "", "post", "--voice", "owen", "x")).code, 64, "an unknown voice is a usage error");
    const h = await runRetry(g.url, "", "--help");
    assert.equal(h.code, 0);
    for (const word of ["--chat JID", "siso-wa poll", "siso-wa edit", "--voice card|bot", "--ids"])
      assert.ok(h.stdout.includes(word), `the help names ${word}`);
  } finally {
    g.srv.close();
  }
});

// The gateway's Go scan (scan.go) is tested against this same file, so the two copies of the rule cannot drift apart.
test("testdata/scan-vectors.json is what the CLI's own scan answers (regenerate: node cli/scan-vectors.mjs > testdata/scan-vectors.json)", () => {
  const file = JSON.parse(readFileSync(join(dirname(fileURLToPath(import.meta.url)), "..", "testdata", "scan-vectors.json"), "utf8"));
  assert.deepEqual(file, buildScanVectors());
  assert.ok(file.cases.length >= 80);
});

test("health says which chats are held or paused, and what opens each", () => {
  const now = 1_800_000_000_000;
  const lines = heldLines(
    {
      agentChatState: {
        [GROUP]: { unanswered: 4, unansweredLimit: 15, day: 4, dayLimit: 4, held: "proactive", heldBy: "day", opensAt: now / 1000 + 5 * 3600 },
        [CLIENT]: { unanswered: 15, unansweredLimit: 15, day: 1, dayLimit: 4, held: "all", heldBy: "unanswered", paused: true },
        "120000000000000009@g.us": { unanswered: 1, unansweredLimit: 15, day: 1, dayLimit: 0 },
        "120000000000000010@g.us": { proactive: 3, proactiveLimit: 3, held: "proactive", heldBy: "proactive_unanswered" },
      },
    },
    now,
  );
  assert.equal(lines.length, 4);
  assert.match(lines[0], new RegExp(`^held: ${GROUP} · 4 of 4 updates in the last 24 h; the next goes in about 5 h, a reply .* still goes`));
  assert.match(lines[1], new RegExp(`^paused: ${CLIENT} · .*only the owner lifts it`));
  assert.match(lines[2], new RegExp(`^held: ${CLIENT} · 15 of 15 messages in a row with no answer; nothing goes until a person there writes or the owner reopens it`));
  assert.match(lines[3], /^held: 120000000000000010@g\.us · 3 of 3 updates in a row with no answer; only a reply goes/);
  assert.deepEqual(heldLines({}), [], "an older gateway names no state: no lines, no crash");
});

// 0.8 reading every chat (WA_AGENT_READ_ALL=1 on the gateway): chats, read --with, media. Fixture chats and words only.
const DM2 = "100000000010@s.whatsapp.net";
const LID = "100000000011@lid";
const FIX_CHATS = [
  { jid: DM, name: "Fixture Carol", isGroup: false, lastTs: 1763290900, unread: 2 },
  { jid: DM2, name: "Fixture Carolyn", isGroup: false, lastTs: 1763290800, unread: 0 },
  { jid: LID, name: "Fixture Dave", isGroup: false, lastTs: 1763290700, unread: 0 },
  { jid: GROUP, name: "Fixture Agent Group", isGroup: true, lastTs: 1763290600, unread: 0 },
];
// 700 fixture messages in DM, two seconds apart, and p1, which shares its second with m200: the edge of the first 500-page.
const FIX_MSGS = Array.from({ length: 700 }, (_, i) => ({ id: `m${i}`, ts: 1000 + i * 2, fromMe: false, sender: DM, kind: "text", text: `fixture ${i}` }));
FIX_MSGS.push({ id: "p1", ts: 1400, fromMe: false, sender: DM, kind: "text", text: "fixture pair one" });
FIX_MSGS.sort((a, b) => a.ts - b.ts);

function readAllGateway({ readAll = true } = {}) {
  const seen = [];
  const srv = createServer((req, res) => {
    seen.push({ method: req.method, url: req.url });
    const send = (code, v) => (res.writeHead(code, { "Content-Type": "application/json" }), res.end(JSON.stringify(v)));
    if (req.headers.authorization !== `Bearer ${TOKEN}`) return send(401, { error: "unauthorized" });
    if (req.method !== "GET") return send(403, { error: "forbidden" });
    const u = new URL(req.url, "http://x");
    if (!readAll && (u.pathname === "/chats" || u.pathname.startsWith("/media/") || !u.pathname.includes(encodeURIComponent(GROUP))))
      return send(403, { error: "forbidden: the agent token reaches only /health and the agent chat" });
    if (u.pathname === "/chats") return send(200, { chats: FIX_CHATS });
    if (u.pathname === `/chats/${encodeURIComponent(DM)}/messages`) {
      const before = Number(u.searchParams.get("before")) || Infinity;
      const limit = Math.min(500, Number(u.searchParams.get("limit")) || 60);
      return send(200, { chat: FIX_CHATS[0], messages: FIX_MSGS.filter((m) => m.ts < before).slice(-limit) });
    }
    if (u.pathname === `/media/${encodeURIComponent(DM)}/m3`) {
      res.writeHead(200, { "Content-Type": "audio/ogg; codecs=opus" });
      return res.end("OggS fixture audio");
    }
    send(404, { error: "not found" });
  });
  return new Promise((ok) => srv.listen(0, "127.0.0.1", () => ok({ srv, seen, url: `http://127.0.0.1:${srv.address().port}` })));
}

test("chats lists every chat, --q filters by name or id, --limit cuts; only GETs", async () => {
  const g = await readAllGateway();
  try {
    const all = await run(g.url, "chats");
    assert.equal(all.code, 0, all.stderr);
    assert.equal(all.stdout.trim().split("\n").length, 4);
    assert.match(all.stdout, new RegExp(`^${DM}  person  \\S+ \\S+  2 unread  Fixture Carol$`, "m"));
    assert.match(all.stdout, new RegExp(`^${GROUP}  group   `, "m"));
    const q = await run(g.url, "chats", "--q", "carol", "--limit", "1");
    assert.equal(q.code, 0, q.stderr);
    assert.equal(q.stdout.trim().split("\n").length, 1);
    assert.match(q.stderr, /1 of 2 chats matching \(4 in all\)/);
    assert.ok(g.seen.every((r) => r.method === "GET") && g.seen.every((r) => r.url.startsWith("/chats?archived=1")));
  } finally {
    g.srv.close();
  }
});

test("read --with finds a chat by name or number and pages back with before= to --limit, oldest first", async () => {
  const g = await readAllGateway();
  try {
    const r = await run(g.url, "read", "--with", "fixture carol", "--limit", "650", "--ids");
    assert.equal(r.code, 0, r.stderr);
    const lines = r.stdout.trim().split("\n");
    assert.equal(lines[0], `# Fixture Carol (${DM})`);
    assert.equal(lines.length, 651, "650 messages");
    assert.match(lines[1], /^m51  /, "the newest 650 of 701, oldest first");
    assert.match(lines[650], /^m699  /);
    const pages = g.seen.filter((x) => x.url.includes("/messages"));
    assert.equal(pages.length, 2);
    assert.ok(!pages[0].url.includes("before=") && /before=\d+/.test(pages[1].url), "the second page names before=");
    // by number, with a + and spaces: every message once, the one that shares a second with another included
    const n = await run(g.url, "read", "--with", "+1000 0000 0009", "--limit", "5000", "--json");
    assert.equal(n.code, 0, n.stderr);
    const ids = JSON.parse(n.stdout).messages.map((m) => m.id);
    assert.equal(ids.length, 701);
    assert.equal(new Set(ids).size, 701, "no message twice");
    assert.ok(ids.includes("p1") && ids.includes("m200"), "both halves of the shared second, across the page edge");
    assert.ok(g.seen.every((x) => x.method === "GET"), "reading never posts");
  } finally {
    g.srv.close();
  }
});

test("read --with: an ambiguous or unknown name exits 1 and names the choices; a bad --limit is usage", async () => {
  const g = await readAllGateway();
  try {
    const amb = await run(g.url, "read", "--with", "FIXTURE CAROL");
    assert.equal(amb.code, 0, "an exact name wins over the ones that hold it");
    const two = await run(g.url, "read", "--with", "carol");
    assert.equal(two.code, 1);
    assert.match(two.stderr, /matches 2 chats; use the id/);
    assert.equal((await run(g.url, "read", "--with", "nobody")).code, 1);
    assert.equal((await run(g.url, "read", "--with", "carol", "--chat", GROUP)).code, 64);
    assert.equal((await run(g.url, "read", "--with", "carol", "--limit", "5001")).code, 64);
    assert.equal((await run(g.url, "read", "--limit", "501")).code, 64, "plain read keeps its 500");
  } finally {
    g.srv.close();
  }
  assert.equal(resolveChat(FIX_CHATS, LID).chat.jid, LID, "an exact id");
  assert.equal(resolveChat(FIX_CHATS, "dave").chat.jid, LID);
  assert.ok(resolveChat(FIX_CHATS, "").error);
});

test("media writes the bytes to --out (0600) and never over a file; READ_ALL off says so and exits 1", async () => {
  const g = await readAllGateway();
  const dir = mkdtempSync(join(tmpdir(), "siso-wa-media-"));
  const out = join(dir, "note.ogg");
  try {
    const m = await run(g.url, "media", DM, "m3", "--out", out);
    assert.equal(m.code, 0, m.stderr);
    assert.equal(readFileSync(out, "utf8"), "OggS fixture audio");
    assert.equal(statSync(out).mode & 0o777, 0o600);
    assert.match(m.stdout, /18 bytes  audio\/ogg/);
    assert.equal((await run(g.url, "media", DM, "m3", "--out", out)).code, 64, "an existing file is kept");
    assert.equal((await run(g.url, "media", DM, "m3")).code, 64, "--out is required");
    assert.equal((await run(g.url, "media", DM, "nope", "--out", join(dir, "x"))).code, 1);
  } finally {
    g.srv.close();
  }
  const off = await readAllGateway({ readAll: false });
  try {
    for (const args of [["chats"], ["read", "--with", "carol"], ["media", DM, "m3", "--out", join(dir, "y")]]) {
      const r = await run(off.url, ...args);
      assert.equal(r.code, 1, args.join(" "));
      assert.match(r.stderr, /WA_AGENT_READ_ALL=1/);
    }
  } finally {
    off.srv.close();
  }
});

test("v3 scan: 35-char readable slug URL and /i/login/safari-fix pass; ZWSP bypasses still refuse", async () => {
  const g = await gateway([GROUP, CLIENT]);
  try {
    for (const clean of [
      "Fix details: https://hq.zestapp.org/i/2026-12-20-stock-export-sync-fix",
      "Safari login fix: https://hq.zestapp.org/i/login/safari-fix",
      "Age check: https://hq.zestapp.org/i/verify-update",
      "Env filter: https://hq.zestapp.org/i/order-export?state=dev",
    ]) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, clean);
      assert.equal(p.code, 0, `${clean}\n${p.stderr}`);
    }
    for (const [what, bad] of [
      ["a key", "sk-\u200blive-abcdefghijklmnop1234"],
      ["a sign-in", "pass\u200bword: hunter2"],
      ["a link to a host off the allow list", "see https://ev\u200bil.example.com/x"],
      ["a link that looks like a sign-in (path holds a random string)", "https://hq.zestapp.org/i/login/a3f9c2d8e1b74a06"],
      ["a link that looks like a sign-in (query token)", "https://hq.zestapp.org/i/login/safari-fix?token=abc"],
    ]) {
      const p = await runEnv(g.url, CLIENT_ENV, "post", "--chat", CLIENT, bad);
      assert.equal(p.code, 1, `should refuse ${what}: ${bad}`);
      assert.ok(p.stderr.includes(what), `expected ${what} in: ${p.stderr}`);
    }
  } finally {
    g.srv.close();
  }
});

test("fail closed: missing or broken WA_RULES_FILE refuses client sends and sends nothing", async () => {
  const g = await gateway([GROUP, CLIENT]);
  const dir = mkdtempSync(join(tmpdir(), "wa-rules-bad-"));
  const missing = join(dir, "missing.json");
  const broken = join(dir, "broken.json");
  writeFileSync(broken, "{not json", { mode: 0o600 });
  const badRegex = join(dir, "bad-regex.json");
  writeFileSync(badRegex, JSON.stringify({ version: 1, partnerBrandTerms: [{ name: "ZEST", pattern: "[unclosed" }] }), { mode: 0o600 });
  try {
    for (const [label, path] of [["missing", missing], ["broken json", broken], ["bad regex", badRegex]]) {
      const p = await runEnv(g.url, `WA_CLIENT_CHATS=${CLIENT}\nWA_RULES_FILE=${path}\n`, "post", "--chat", CLIENT, "Hello");
      assert.equal(p.code, 1, `${label}: expected exit 1`);
      assert.match(p.stderr, /safety rules|invalid rule regex/, `${label}: ${p.stderr}`);
    }
    assert.ok(!g.seen.some((r) => r.method === "POST"), "nothing was posted");
  } finally {
    g.srv.close();
  }
});

// Catches: a page sent as ready whose address refuses.
test("post opens every https link first: a dead one refuses the whole post and is named, a login page passes", async () => {
  const g = await gateway([GROUP]);
  const posts = () => g.seen.filter((r) => r.method === "POST").length;
  try {
    for (const [link, why] of [
      ["https://dead.example.test/show", /https:\/\/dead\.example\.test\/show: no answer \(ECONNREFUSED\)/],
      ["https://404.example.test/show", /https:\/\/404\.example\.test\/show: it answers 404/],
      ["https://503.example.test/show", /it answers 503/],
    ]) {
      const p = await run(g.url, "post", `ready: https://ok.example.test/a and ${link}.`);
      assert.equal(p.code, 1, link);
      assert.match(p.stderr, why);
      assert.doesNotMatch(p.stderr, /ok\.example/);
    }
    const png = fixtureFile("a.png", PNG_1PX);
    assert.equal((await run(g.url, "post", "--image", png, "--caption", "see https://dead.example.test/x")).code, 1, "a caption too");
    assert.equal(posts(), 0, "nothing was posted");
    for (const link of ["https://ok.example.test/a", "https://401.example.test/a", "https://403.example.test/a"])
      assert.equal((await run(g.url, "post", `ready: ${link}`)).code, 0, link);
    const once = await run(g.url, "post", "your sign-in: https://dead.example.test/invite/abc");
    assert.equal(once.code, 0, "a sign-in link is never opened: that could use it up");
    assert.equal(posts(), 4);
  } finally {
    g.srv.close();
  }
});

test("post --kind onboarding delivers an allowlisted one-time link without fetching it", async () => {
  const OWNER_DM = "447700900123@s.whatsapp.net";
  const g = await gateway([GROUP], [OWNER_DM]);
  const dir = mkdtempSync(join(tmpdir(), "wa-onboard-rules-"));
  const rulesPath = join(dir, "rules.json");
  writeFileSync(rulesPath, JSON.stringify({ version: 1, linkHosts: ["example.test"] }), { mode: 0o600 });
  try {
    const ok = await runEnv(
      g.url,
      `WA_RULES_FILE=${rulesPath}\n`,
      "post", "--kind", "onboarding", "--chat", OWNER_DM, "--key", "owner-link:v1",
      "Open your workspace: https://dead.example.test/#/door/AbCd1234EfGh5678IjKl9012",
    );
    assert.equal(ok.code, 0, ok.stderr);
    const sent = g.seen.filter((r) => r.method === "POST");
    assert.equal(sent.length, 1);
    const payload = JSON.parse(sent[0].body);
    assert.equal(payload.kind, "onboarding");
    assert.equal(payload.key, "owner-link:v1");

    const badHost = await runEnv(
      g.url,
      `WA_RULES_FILE=${rulesPath}\n`,
      "post", "--kind", "onboarding", "--chat", OWNER_DM, "--key", "owner-link:v2",
      "Open: https://other.test/#/door/AbCd1234EfGh5678",
    );
    assert.equal(badHost.code, 1);
    assert.match(badHost.stderr, /host off the allow list/);
    assert.equal(g.seen.filter((r) => r.method === "POST").length, 1);
  } finally {
    g.srv.close();
  }
});

test("custom doc prefixes (docs, guides, huong-dan, library) allow moi slugs while blocking signin/invite/token and off-list hosts", () => {
  const dir = mkdtempSync(join(tmpdir(), "wa-custom-doc-"));
  const rulesPath = join(dir, "rules.json");
  writeFileSync(
    rulesPath,
    JSON.stringify({
      version: 1,
      linkHosts: ["os.zestapp.org"],
      signin: { extraSegments: ["moi"] },
    }),
    { mode: 0o600 },
  );
  const { rules, error } = loadRules(rulesPath, { required: true });
  assert.equal(error, undefined);
  const hosts = rules.linkHosts;

  for (const clean of [
    "https://os.zestapp.org/docs/huong-dan-moi",
    "https://os.zestapp.org/huong-dan/moi-nhan-vien",
    "https://os.zestapp.org/docs/moi/nhan-vien",
    "https://os.zestapp.org/guides/moi/onboarding",
    "https://os.zestapp.org/library/login/setup-guide",
  ]) {
    assert.equal(badLink(clean, hosts, rules), "", `expected clean doc URL to pass: ${clean}`);
  }

  for (const bad of [
    "https://os.zestapp.org/invite/abc",
    "https://os.zestapp.org/login/staff",
    "https://os.zestapp.org/signin/staff",
    "https://os.zestapp.org/docs/x?token=abc",
    "https://os.zestapp.org/docs/x?code=123",
    "https://evil.example.com/docs/huong-dan-moi",
  ]) {
    assert.notEqual(badLink(bad, hosts, rules), "", `expected unsafe URL to fail: ${bad}`);
  }
});
