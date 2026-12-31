// Tests for the two deploy scripts that decide what the running gateway may post: no gateway, no mini, no network.
//   go test ./deploy/        (this folder builds nothing of the gateway: it runs in a second or two)
// install-mini.sh: a switch the installer writes must also be one it reads back from the running job and from the
// installed plist, or the next deploy drops it and the gateway falls back to its default without a word (0.7's two
// unprompted-post limits were lost that way). reopen-agent-chat.sh: its half that runs on the mini is run here against
// a stand-in for the gateway, with made-up group ids.
package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func set(keys []string) map[string]bool {
	m := map[string]bool{}
	for _, k := range keys {
		m[k] = true
	}
	return m
}

func names(m map[string]bool) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// forList returns the words of the `for k in A B C; do` line that is followed by a line holding `next`.
func forList(t *testing.T, script, next string) []string {
	t.Helper()
	lines := strings.Split(script, "\n")
	re := regexp.MustCompile(`^\s*for k in ([A-Z_ ]+); do$`)
	for i, l := range lines {
		if m := re.FindStringSubmatch(l); m != nil && i+1 < len(lines) && strings.Contains(lines[i+1], next) {
			return strings.Fields(m[1])
		}
	}
	t.Fatalf("install-mini.sh: no `for k in ...; do` line followed by %q", next)
	return nil
}

// launchd gives a Background job the scraps of a busy Mac, and clients' messages wait on this one.
func TestTheGatewayRunsAtNormalPriority(t *testing.T) {
	m := regexp.MustCompile(`<key>ProcessType</key>\s*<string>(\w+)</string>`).FindStringSubmatch(read(t, "com.siso.whatsapp-link.plist"))
	if m == nil || m[1] != "Standard" {
		t.Fatalf("ProcessType is %v, want Standard", m)
	}
}

func TestInstallerCarriesEverySwitchItWrites(t *testing.T) {
	script := read(t, "install-mini.sh")
	plist := read(t, "com.siso.whatsapp-link.plist")

	running := map[string]bool{} // read back from the running job (the awk line)
	for _, m := range regexp.MustCompile(`\$1 == "([A-Z_]+)"`).FindAllStringSubmatch(script, -1) {
		running[m[1]] = true
	}
	installed := set(forList(t, script, "PlistBuddy")) // read back from the plist on disk
	written := set(forList(t, script, "v=${!k-$(live"))  // written only when set
	for _, m := range regexp.MustCompile(`<key>([A-Z_]+)</key><string>__[A-Z_]+__</string>`).FindAllStringSubmatch(plist, -1) {
		written[m[1]] = true // always written: the template's own placeholders
	}

	if len(written) < 16 {
		t.Fatalf("read only %d written switches out of the installer; the test no longer understands the script", len(written))
	}
	if names(running) != names(written) {
		t.Errorf("the installer writes\n  %s\nbut reads back from the running job\n  %s\na switch in one list only is lost or frozen on the next deploy", names(written), names(running))
	}
	if names(installed) != names(written) {
		t.Errorf("the installer writes\n  %s\nbut reads back from the installed plist\n  %s\na switch in one list only is lost or frozen on the next deploy", names(written), names(installed))
	}
	for _, k := range []string{"WA_PROACTIVE_PER_DAY", "WA_PROACTIVE_UNANSWERED", "WA_CHAT_POLICY", "WA_RULES_FILE", "WA_LIVE_FROZEN", "WA_AGENT_READ_ALL", "WA_AGENT_ONBOARDING_CHATS"} {
		if !written[k] {
			t.Errorf("the installer does not carry %s across a deploy", k)
		}
	}
	// The two limits are numbers: the gateway reads anything else as unset, so the installer must refuse it.
	if !regexp.MustCompile(`WA_PROACTIVE_\*\)[^\n]*\n\s*\[\[ "\$v" =~ \^\[0-9\]\{1,3\}\$ \]\] \|\| \{[^\n]*exit 1`).MatchString(script) {
		t.Error("the installer no longer refuses a WA_PROACTIVE_* value that is not a whole number")
	}
}

// The gateway's stand-in: three groups, two of them with the same name.
const (
	jidBound  = "120363990000000001@g.us" // made up
	jidTwin   = "120363990000000002@g.us"
	jidOther  = "120363990000000003@g.us"
	groupName = "HOUSE · Ø × Test"
)

type reopenRun struct {
	out, err string
	code     int
	posted   string // the url of the reopen call, when one was made
}

// runReopen runs the script's mini half (the heredoc) with curl and base64 replaced. agent lists the jids the gateway
// reports as agent chats.
func runReopen(t *testing.T, name string, dry bool, agent ...string) reopenRun {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash on this machine")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq on this machine (the script needs it on the mini)")
	}
	script := read(t, "reopen-agent-chat.sh")
	start := strings.Index(script, "<<'REMOTE'\n")
	end := strings.LastIndex(script, "\nREMOTE")
	if start < 0 || end < start {
		t.Fatal("reopen-agent-chat.sh: no REMOTE heredoc")
	}
	remote := script[start+len("<<'REMOTE'\n") : end+1]

	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	bin := filepath.Join(dir, "bin")
	tokenDir := filepath.Join(home, "Library", "Application Support", "siso-whatsapp-link")
	for _, d := range []string{bin, tokenDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(tokenDir, "api-token"), "not-a-real-token\n", 0o600)
	write(filepath.Join(dir, "chats.json"), `{"chats":[`+
		`{"jid":"`+jidBound+`","isGroup":true,"name":"`+groupName+`"},`+
		`{"jid":"`+jidTwin+`","isGroup":true,"name":"`+groupName+`"},`+
		`{"jid":"`+jidOther+`","isGroup":true,"name":"Another group"},`+
		`{"jid":"990000000004@s.whatsapp.net","isGroup":false,"name":"`+groupName+`"}]}`, 0o600)
	state := []string{}
	for _, j := range agent {
		state = append(state, `"`+j+`":{"unanswered":3,"unansweredLimit":60,"day":1,"dayLimit":12}`)
	}
	write(filepath.Join(dir, "health.json"), `{"version":"0.7.0","agentChatState":{`+strings.Join(state, ",")+`}}`, 0o600)
	// curl: the last argument is the url. /chats and /health answer from the files; a reopen is written down.
	write(filepath.Join(bin, "curl"), "#!/bin/bash\nurl=\"${@: -1}\"\ncase \"$url\" in\n"+
		"  */reopen) printf '%s' \"$url\" > '"+dir+"/posted'; printf '{\"ok\":true}\\n200' ;;\n"+
		"  */chats\\?*) cat '"+dir+"/chats.json' ;;\n"+
		"  */health) cat '"+dir+"/health.json' ;;\n"+
		"  *) exit 22 ;;\nesac\n", 0o700)
	// base64 -D is the mac spelling; elsewhere the same tool spells it -d.
	real, err := exec.LookPath("base64")
	if err != nil {
		t.Skip("no base64 on this machine")
	}
	write(filepath.Join(bin, "base64"), "#!/bin/bash\nif [ \"${1:-}\" = \"-D\" ]; then exec '"+real+"' -d; fi\nexec '"+real+"' \"$@\"\n", 0o700)

	enc := func(s string) string {
		c := exec.Command(real)
		c.Stdin = strings.NewReader(s)
		b, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", "")
	}
	d := "0"
	if dry {
		d = "1"
	}
	cmd := exec.Command(bash, "-s", "--", enc(name), d, enc("a test reason, long enough"))
	cmd.Stdin = strings.NewReader(remote)
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	r := reopenRun{}
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		r.code = ee.ExitCode()
	}
	r.out, r.err = out.String(), errb.String()
	if b, err := os.ReadFile(filepath.Join(dir, "posted")); err == nil {
		r.posted = string(b)
	}
	return r
}

func TestReopenPicksTheAgentsOwnChatWhenTwoGroupsShareAName(t *testing.T) {
	r := runReopen(t, groupName, true, jidBound, jidOther)
	if r.code != 0 || !strings.Contains(r.out, groupName+": unanswered 3 of 60 · today 1 of 12 · held: no") {
		t.Fatalf("dry run: exit %d\nout: %s\nerr: %s", r.code, r.out, r.err)
	}
	if r.posted != "" {
		t.Fatalf("a dry run reopened a chat: %s", r.posted)
	}
	r = runReopen(t, groupName, false, jidBound, jidOther)
	if r.code != 0 || !strings.HasSuffix(r.posted, "/chats/"+jidBound+"/reopen") || !strings.Contains(r.out, "reopened: ") {
		t.Fatalf("reopen: exit %d, posted %q\nout: %s\nerr: %s", r.code, r.posted, r.out, r.err)
	}
	for _, s := range []string{r.out, r.err} {
		if strings.Contains(s, "@g.us") || strings.Contains(s, "not-a-real-token") {
			t.Fatalf("the script printed a chat id or the token: %s", s)
		}
	}
}

func TestReopenRefusesWhatItCannotPin(t *testing.T) {
	cases := []struct {
		what, name string
		agent      []string
		want       string
	}{
		{"neither twin is an agent chat", groupName, []string{jidOther}, "is not an agent chat on this gateway"},
		{"both twins are agent chats", groupName, []string{jidBound, jidTwin}, "found 2 agent chats named exactly"},
		{"no group has the name", "Nobody's group", []string{jidBound}, "found no group named exactly"},
		{"a direct chat with the name is not a group", "Another group ", []string{jidOther}, "found no group named exactly"},
	}
	for _, c := range cases {
		r := runReopen(t, c.name, false, c.agent...)
		if r.code == 0 || !strings.Contains(r.err, c.want) || r.posted != "" {
			t.Errorf("%s: exit %d, posted %q, want an error holding %q\nout: %s\nerr: %s", c.what, r.code, r.posted, c.want, r.out, r.err)
		}
	}
}

func runInstallDry(t *testing.T, launchctlEnv string, rulesJSON string) (int, string, string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	bin := filepath.Join(dir, "bin")
	os.MkdirAll(filepath.Join(home, ".config/siso-secrets"), 0o700)
	os.MkdirAll(bin, 0o755)
	if rulesJSON != "" {
		os.WriteFile(filepath.Join(home, ".config/siso-secrets/whatsapp-rules.json"), []byte(rulesJSON), 0o600)
	}
	// Fake ssh runs the remote script locally with stubbed launchctl and Tailscale.
	sshStub := `#!/bin/bash
while [ "$1" = "-o" ]; do shift 2; done
shift # host
if [ "$1" = "/Applications/Tailscale.app/Contents/MacOS/Tailscale ip -4 2>/dev/null | head -1" ]; then
  echo "100.64.0.99"
  exit 0
fi
if [ "$1" = "bash" ] && [ "$2" = "-s" ] && [ "$3" = "--" ]; then
  shift 3
  exec bash -s -- "$@"
fi
exit 9
`
	lcStub := `#!/bin/bash
if [ "$1" = "print" ]; then
  printf 'com.siso.whatsapp-link = {\n\tenvironment = {\n%s\n\t}\n}\n' "$FAKE_LC_ENV"
  exit 0
fi
exit 1
`
	goStub := `#!/bin/bash
echo "ERROR: go build must not run in dry-run or refused deploy" >&2
exit 99
`
	os.WriteFile(filepath.Join(bin, "ssh"), []byte(sshStub), 0o755)
	os.WriteFile(filepath.Join(bin, "launchctl"), []byte(lcStub), 0o755)
	os.WriteFile(filepath.Join(bin, "go"), []byte(goStub), 0o755)
	cmd := exec.Command(bash, "install-mini.sh", "--dry-run")
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_LC_ENV=" + launchctlEnv,
		"WA_HOST=stub",
	}
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	code := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return code, out.String(), errb.String()
}

func TestInstallerSafetySwitchesAndFailClosed(t *testing.T) {
	baseEnv := "\t\tWA_SEND => 1\n\t\tWA_READ_RECEIPTS => 0\n\t\tWA_AGENT_CHATS => 120363990000000001@g.us\n\t\tGOMEMLIMIT => 200MiB\n\t\tXPC_SERVICE_NAME => com.siso.whatsapp-link\n"
	rules := `{"version":1,"envAliases":{"liveFrozen":"LEGACY_HOLD_FLAG","liveFreezeChats":"LEGACY_HOLD_CHATS"}}`

	// 1. Legacy alias names carry into WA_LIVE_FROZEN / WA_LIVE_FREEZE_CHATS.
	code, out, errb := runInstallDry(t, baseEnv+"\t\tLEGACY_HOLD_FLAG => 1\n\t\tLEGACY_HOLD_CHATS => 120363990000000002@g.us\n", rules)
	if code != 0 {
		t.Fatalf("alias carry failed (%d): out=%s err=%s", code, out, errb)
	}
	if !strings.Contains(out, "WA_LIVE_FROZEN=1(from-alias)") || !strings.Contains(out, "WA_LIVE_FREEZE_CHATS=<1>(from-alias)") {
		t.Fatalf("expected alias carry in output, got:\n%s", out)
	}
	if !strings.Contains(out, "extra switches carried: WA_LIVE_FREEZE_CHATS WA_LIVE_FROZEN") {
		t.Fatalf("expected canonical switches to be carried, got:\n%s", out)
	}

	// 2. Unknown live env key is refused BEFORE building, naming the key.
	code, out, errb = runInstallDry(t, baseEnv+"\t\tWA_FORGOTTEN_FLAG => 1\n", rules)
	if code == 0 || !strings.Contains(errb, "WA_FORGOTTEN_FLAG") {
		t.Fatalf("unknown key should refuse naming it: code=%d out=%s err=%s", code, out, errb)
	}

	// 3. Missing rules file on host is refused BEFORE building.
	code, out, errb = runInstallDry(t, baseEnv, "")
	if code == 0 || !strings.Contains(errb, "missing private rules file") {
		t.Fatalf("missing rules file should refuse: code=%d out=%s err=%s", code, out, errb)
	}
}
