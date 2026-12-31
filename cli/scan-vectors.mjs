// The corpus behind testdata/scan-vectors.json: the answers of siso-wa.mjs `unclean`, which gateway scan.go must give too.
//   node cli/scan-vectors.mjs > testdata/scan-vectors.json     (regenerate after changing the scan, in BOTH languages)
// Fixture words only, loaded from testdata/fixture-rules.json: no real names, numbers or hosts.
import { existsSync, realpathSync } from "node:fs";
import { unclean, linkHosts, loadRules } from "./siso-wa.mjs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

const here = dirname(fileURLToPath(import.meta.url));
const FIXTURE_RULES_PATH = join(here, "../testdata/fixture-rules.json");
const loaded = loadRules(FIXTURE_RULES_PATH, { required: true });
if (loaded.error) throw new Error(loaded.error);
const RULES = loaded.rules;
const HOSTS = linkHosts((RULES.linkHosts || []).join(","));

const TEXTS = [
  "Henrik from Øresund Bakery, update: 1,130 items checked, 98.5% pass. Price 2,450 DKK. At 08:30 on 02/12 v1.2 ran.",
  "the server is at 10.0.0.12", "reach it on 2001:db8:0:0:0:0:0:1", "write to someone@example.test",
  "sk-live-abcdefghijklmnop1234", "ghp_abcdefghijklmnopqrstuvwxyz", "-----BEGIN RSA PRIVATE KEY-----",
  "token 9f8e7d6c5b4a39281706f5e4d3c2b1a0", "password: hunter2", "adgangskode: abc", "API key: created in Settings menu", "pass: 12/12 test",
  "pass: 98%", "token: aB3dE9", "API_KEY=abc", "OTP 123456", "bekræftelseskode: 482913", "invite staff via the login link",
  "see https://bakery.northbeam.space/stock", "see https://hub.zestapp.org/status", "see https://zestapp.org/",
  "see https://example.com/page", "see http://bakery.northbeam.space/stock", "see https://bakery.northbeam.space:8443/x",
  "see https://user:pw@bakery.northbeam.space/x", "see https://bakery.northbeam.space/adgang#abc", "see https://bakery.northbeam.space/adgang",
  "see https://bakery.northbeam.space/m/bruger-link", "see https://bakery.northbeam.space/x?token=abc",
  "see https://bakery.northbeam.space/x?code=1", "see https://bakery.northbeam.space/x#access_token=zz",
  "see https://bakery.northbeam.space/a3f9c2d8e1b74a06", "see https://100.64.0.1/x", "see https://localhost/x", "see https://box.tail1234.ts.net/x",
  "see https://bakery.northbeam.space/https://evil.test", "go to dev.example.com now", "open www.example.test", "localhost:3000 is up",
  "the zestful review is ready", "a zestful morning", "Built with ZEST", "new ZEST release", "acme-kit v2", "Acme Kit",
  "plain words with a price 2,450 DKK and a date 02/12/2026", "see https://bakery.northbeam.space/stock.", "(https://bakery.northbeam.space/stock)",
  "https://zestapp.org.evil.test/x", "https://evil-zestapp.org/x",
  "see https://hq.zestapp.org/i/2026-12-20-stock-export-sync-fix",
  "see https://hq.zestapp.org/i/login/safari-fix",
  "see https://hq.zestapp.org/i/verify-update",
  "see https://hq.zestapp.org/i/login/a3f9c2d8e1b74a06",
  "see https://hq.zestapp.org/i/login/safari-fix?token=abc",
  "see https://app.northbeam.space/b/sso-app/ind?kode=x7k2p9",
  "see https://hq.zestapp.org/i/order-export?state=dev",
  "see https://hq.zestapp.org/docs/huong-dan-moi",
  "see https://hq.zestapp.org/huong-dan/moi-nhan-vien",
  "see https://hq.zestapp.org/guides/login/safari-fix",
  "see https://hq.zestapp.org/library/verify/setup-guide",
  "see https://hq.zestapp.org/invite/abc",
  "see https://hq.zestapp.org/docs/x?token=abc",
  "sk-\u200blive-abcdefghijklmnop1234",
  "pass\u200bword: hunter2",
  "Built with Z\u200bEST",
  "see https://ev\u200bil.example.com/x",
  "tok a1b2c3d4-e5f6-7890-abcd-ef1234567890",
];

export function build() {
  const cases = [];
  for (const text of TEXTS)
    for (const partnerOwned of [false, true])
      cases.push({ text, hosts: HOSTS, partnerOwned, want: unclean(text, HOSTS, { partnerOwned, rules: RULES }) });
  return { hosts: HOSTS, cases };
}

if (process.argv[1] && existsSync(process.argv[1]) && realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url)))
  process.stdout.write(JSON.stringify(build(), null, 1) + "\n");
