// deploy/install-cli.sh: siso-wa runs from an installed copy outside every git lane (9 Dec 2026: the lane it ran from
// was removed and every siso-wa read and post on the laptop failed). Real sh and node; each test has its own HOME.
//   node --test deploy/install-cli.test.mjs
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
const SCRIPT = join(HERE, "install-cli.sh");
const CLI = join(HERE, "..", "cli", "siso-wa.mjs");

function withHome(fn) {
  const h = mkdtempSync(join(tmpdir(), "install-cli-"));
  try {
    return fn(h);
  } finally {
    rmSync(h, { recursive: true, force: true });
  }
}
const env = (h) => ({ HOME: h, PATH: `${dirname(process.execPath)}:/usr/bin:/bin` });
const install = (h, args = [], opts = {}) => spawnSync("sh", [SCRIPT, ...args], { encoding: "utf8", env: env(h), ...opts });
const sisoWa = (h, args = ["--help"]) => spawnSync(join(h, ".local/bin/siso-wa"), args, { encoding: "utf8", env: env(h) });
const read = (f) => readFileSync(f, "utf8");
const sha256 = (f) => createHash("sha256").update(readFileSync(f)).digest("hex");

test("siso-wa keeps working after the lane it was installed from is removed", () => withHome((h) => {
  const lane = join(h, "worktrees/siso/siso-wa/apps/whatsapp-link/cli");
  mkdirSync(lane, { recursive: true });
  copyFileSync(CLI, join(lane, "siso-wa.mjs"));
  const r = install(h, ["--file", join(lane, "siso-wa.mjs")]);
  assert.equal(r.status, 0, r.stderr);
  const copy = join(h, ".local/lib/siso-wa/siso-wa.mjs");
  assert.equal(read(copy), read(CLI));
  const launcher = read(join(h, ".local/bin/siso-wa"));
  assert.match(launcher, /exec "\$NODE" "\$HOME\/\.local\/lib\/siso-wa\/siso-wa\.mjs" "\$@"/);
  assert.doesNotMatch(launcher, /worktrees/);
  rmSync(join(h, "worktrees"), { recursive: true });               // a cleanup removes the lane
  const s = sisoWa(h);
  assert.equal(s.status, 0, s.stderr);
  assert.match(s.stdout, /^usage: siso-wa/);
  const source = read(join(h, ".local/lib/siso-wa/SOURCE")).trim();
  assert.match(source, /^sha256=[0-9a-f]{64} commit=\S+ from=\S+\/siso-wa\.mjs installed=\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/);
  assert.equal(source.slice(7, 71), sha256(CLI));
  const c = install(h, ["--check"]);
  assert.equal(c.status, 0, c.stdout);
  assert.match(c.stdout, /launcher: runs the installed copy/);
}));

test("a copy that does not parse, or does not answer --help, is refused and the installed one stays", () => withHome((h) => {
  assert.equal(install(h, ["--file", CLI]).status, 0);
  const copy = join(h, ".local/lib/siso-wa/siso-wa.mjs");
  const bin = join(h, ".local/bin/siso-wa");
  const before = [read(copy), read(bin)];
  for (const [body, said] of [["import { x from './y.mjs';\n", /does not parse; nothing changed/],
    ["console.log('hello');\n", /does not answer --help; nothing changed/]]) {
    const bad = join(h, "bad.mjs");
    writeFileSync(bad, body);
    const r = install(h, ["--file", bad]);
    assert.equal(r.status, 1, r.stdout);
    assert.match(r.stderr, said);
    assert.deepEqual([read(copy), read(bin)], before);
    assert.ok(!existsSync(join(h, ".local/lib/siso-wa/siso-wa.new.mjs")), "nothing half-installed is left");
  }
  assert.equal(sisoWa(h).status, 0);
  assert.equal(install(h, ["--file", join(h, "no-such.mjs")]).status, 1);
}));

test("--check says when the launcher still runs a lane, and an install keeps that launcher as launcher.prev", () => withHome((h) => {
  mkdirSync(join(h, ".local/bin"), { recursive: true });
  const old = '#!/bin/sh\nexec "$HOME/.local/bin/node" "$HOME/worktrees/siso/siso-wa/apps/whatsapp-link/cli/siso-wa.mjs" "$@"\n';
  writeFileSync(join(h, ".local/bin/siso-wa"), old);
  chmodSync(join(h, ".local/bin/siso-wa"), 0o755);
  const c = install(h, ["--check"]);
  assert.equal(c.status, 1, c.stdout);
  assert.match(c.stdout, /^installed: nothing in /m);
  assert.match(c.stdout, /launcher: runs \$HOME\/worktrees\/siso\/siso-wa\/apps\/whatsapp-link\/cli\/siso-wa\.mjs, not the installed copy/);
  assert.equal(install(h, ["--file", CLI]).status, 0);
  assert.equal(read(join(h, ".local/lib/siso-wa/launcher.prev")), old);
  assert.equal(install(h, ["--check"]).status, 0);
  // installed, and then something puts a lane launcher back: --check still says so
  writeFileSync(join(h, ".local/bin/siso-wa"), old);
  const again = install(h, ["--check"]);
  assert.equal(again.status, 1, again.stdout);
  assert.match(again.stdout, /^installed: sha256=/m);
  assert.match(again.stdout, /not the installed copy/);
}));

test("with no --file it installs the copy next to it; read from a pipe it needs --file", () => withHome((h) => {
  const r = install(h);
  assert.equal(r.status, 0, r.stderr);
  assert.match(read(join(h, ".local/lib/siso-wa/SOURCE")), / from=\S+\/apps\/whatsapp-link\/cli\/siso-wa\.mjs /);
  const piped = spawnSync("sh", ["-s"], { input: read(SCRIPT), encoding: "utf8", env: env(h), cwd: h });
  assert.equal(piped.status, 1);
  assert.match(piped.stderr, /give --file <path>/);
  const pipedFile = spawnSync("sh", ["-s", "--", "--file", CLI], { input: read(SCRIPT), encoding: "utf8", env: env(h), cwd: h });
  assert.equal(pipedFile.status, 0, pipedFile.stderr);
}));

test("~/.local/bin/node is used when there is one (the Mac mini), by the install and by the launcher", () => withHome((h) => {
  mkdirSync(join(h, ".local/bin"), { recursive: true });
  const used = join(h, "node-used");
  writeFileSync(join(h, ".local/bin/node"), `#!/bin/sh\necho x >> "${used}"\nexec "${process.execPath}" "$@"\n`);
  chmodSync(join(h, ".local/bin/node"), 0o755);
  assert.equal(install(h, ["--file", CLI]).status, 0);
  const n = read(used).length;
  assert.ok(n > 0, "the install checked the copy with it");
  assert.equal(sisoWa(h).status, 0);
  assert.ok(read(used).length > n, "and the launcher runs it");
}));
