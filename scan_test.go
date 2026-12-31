package main

// The gateway scan must answer exactly as cli/siso-wa.mjs does: testdata/scan-vectors.json is made from the JS
// (node cli/scan-vectors.mjs) and the CLI's own test fails when the file and the JS drift apart.
// All names, domains and terms come from testdata/fixture-rules.json (made up, zero client data).

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func loadFixtureRules(t *testing.T) *compiledRules {
	t.Helper()
	rs := NewRulesStore("testdata/fixture-rules.json", true)
	if err := rs.Load(); err != nil {
		t.Fatalf("load fixture rules: %v", err)
	}
	return rs.Current()
}

func TestScanMatchesTheCLIVectors(t *testing.T) {
	cr := loadFixtureRules(t)
	raw, err := os.ReadFile("testdata/scan-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Hosts []string
		Cases []struct {
			Text         string
			Hosts        []string
			PartnerOwned bool
			Want         []string
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Cases) < 80 {
		t.Fatalf("only %d vectors", len(v.Cases))
	}
	bad := 0
	for _, c := range v.Cases {
		got := uncleanTextWithRules(c.Text, c.Hosts, c.PartnerOwned, cr)
		if len(got) == 0 && len(c.Want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.Want) {
			bad++
			t.Errorf("partnerOwned=%v %q: Go %q, JS %q", c.PartnerOwned, c.Text, got, c.Want)
		}
	}
	if bad == 0 && !reflect.DeepEqual(v.Hosts, cr.linkHosts) {
		t.Errorf("the CLI's fixture hosts %q differ from the gateway's %q", v.Hosts, cr.linkHosts)
	}
}

func TestAgentFaultsByChatKind(t *testing.T) {
	cr := loadFixtureRules(t)
	cfg := Config{LiveFrozen: true}
	hosts := cr.linkHosts
	own := ChatPolicy{Hosts: hosts}
	client := ChatPolicy{Client: true, Hosts: hosts}
	frozen := ChatPolicy{Client: true, LiveFreeze: true, NoMoney: true, Hosts: hosts}
	ops := ChatPolicy{InternalOps: true, LiveFreeze: true, NoMoney: true, Hosts: hosts}
	cases := []struct {
		name string
		pol  ChatPolicy
		text string
		want int // number of faults, 0 = clean
	}{
		{"internal chat: links and IPs are not scanned", own, "see https://example.com at 10.0.0.1", 0},
		{"internal chat: still never speaks as Owen", own, "Owen here, done", 1},
		{"client chat: link off the list", client, "see https://example.com/x", 1},
		{"client chat: ZEST is a word", client, "the ZEST page", 0},
		{"partner-owned: ZEST is the restricted brand", ChatPolicy{Client: true, PartnerOwned: true, Hosts: hosts}, "the ZEST page", 1},
		{"release-hold chat while held: a LIVE promotion claim", frozen, "it is on LIVE now", 1},
		{"release-hold chat while held: deployed to live refused", frozen, "we deployed to live today", 1},
		{"release-hold chat while held: pushed to prod refused", frozen, "pushed to prod earlier", 1},
		{"release-hold chat while held: Danish live claim refused", frozen, "udrullet til live nu", 1},
		{"release-hold chat while held: DEV is fine", frozen, "it is ready on DEV", 0},
		{"release-hold chat while held: Go Live button passes", frozen, "The Go Live button fix is verified on DEV", 0},
		{"release-hold chat while held: live status passes", frozen, "live stock sync is fixed on DEV", 0},
		{"release-hold chat while held: when a shop is open passes", frozen, "when a shop is open, brief dips auto-resume", 0},
		{"no-money chat: a priced deal is refused", frozen, "It would be €12 a loaf from January, and ZEST hosts the bakery app", 1},
		{"no-money chat: a percentage deal is refused", frozen, "Owen suggested 15 percent share for the supplier and 5% cut for the courier", 1},
		{"no-money chat: asking for pay numbers is refused", frozen, "Could you send last week's wage bill, with what everyone was paid?", 1},
		{"no-money chat: what something costs is refused", frozen, "Hosting costs went up, can we talk about the bill", 1},
		{"no-money chat: a hidden character does not help", frozen, "can we talk mo\u200bney", 1},
		{"ops no-money chat: money is refused there too", ops, "the invoice is late", 1},
		{"no-money chat: orders, deliveries and daily targets are its product", frozen, "The orders screen now shows deliveries and totals by shop, and the daily target bar reaches 100%", 0},
		{"no-money chat: a deal is not dealing with", frozen, "Two shops had trouble syncing stock and we are dealing with it", 0},
		{"a drill group only the owner is in: not a client reader", ChatPolicy{Client: true, LiveFreeze: true, NoMoney: true, Sandbox: true, Hosts: hosts}, "the page shows prices", 0},
		{"another client's chat: a price is fine", client, "the menu page shows each price again", 0},
		{"client chat: 35-char readable slug URL passes", client, "Fix details: https://hq.zestapp.org/i/2026-12-20-stock-export-sync-fix", 0},
		{"client chat: /i/login/safari-fix passes", client, "Fix details: https://hq.zestapp.org/i/login/safari-fix", 0},
		{"client chat: /i/verify-update passes", client, "Fix details: https://hq.zestapp.org/i/verify-update", 0},
		{"client chat: /i/login with random hex refused", client, "see https://hq.zestapp.org/i/login/a3f9c2d8e1b74a06", 1},
		{"client chat: /i/login with token query refused", client, "see https://hq.zestapp.org/i/login/safari-fix?token=abc", 2},
		{"client chat: Øresund Bakery /b/sso-app/ind?kode= still refused", client, "see https://app.northbeam.space/b/sso-app/ind?kode=x7k2p9", 1},
		{"ZWSP bypass: sk- key refused", client, "key sk-\u200blive-abcdefghijklmnop1234", 1},
		{"ZWSP bypass: password refused", client, "pass\u200bword: hunter2", 1},
		{"ZWSP bypass: impersonation refused", own, "Ow\u200ben here, all done", 1},
		{"ZWSP bypass: LIVE claim refused", frozen, "de\u200bployed to li\u200dve now", 1},
		{"ZWSP bypass: RLO and soft hyphen refused", frozen, "push\u00aded to pr\u202eod", 1},
		{"ZWSP bypass: partner ZEST brand refused", ChatPolicy{Client: true, PartnerOwned: true, Hosts: hosts}, "Built with Z\u200cEST", 1},
		{"internalOps: allows LIVE claims, PR links and IPs", ops, "P0 box 10.0.0.1 deployed to live https://github.com/org/repo/pull/412", 0},
		{"internalOps: still refuses sk- keys", ops, "leaked sk-live-abcdefghijklmnop1234", 1},
		{"internalOps: still refuses ZWSP sk- keys", ops, "leaked sk-\u200blive-abcdefghijklmnop1234", 1},
		{"internalOps: still refuses sign-in passwords", ops, "password: hunter2", 1},
		{"internalOps: still refuses speaking as Owen", ops, "Owen here, restart box", 1},
	}
	for _, c := range cases {
		if got := agentFaultsWithRules(c.text, c.pol, cfg, cr); len(got) != c.want {
			t.Errorf("%s: got %d (%q), want %d", c.name, len(got), got, c.want)
		}
	}
}

func TestCustomDocPrefixAndMoiSlug(t *testing.T) {
	cr, err := compileRules(rulesFile{
		Version:   1,
		LinkHosts: []string{"os.zestapp.org"},
		Signin: signinRule{
			ExtraSegments: []string{"moi"},
		},
	})
	if err != nil {
		t.Fatalf("compileRules: %v", err)
	}
	hosts := cr.linkHosts

	for _, clean := range []string{
		"https://os.zestapp.org/docs/huong-dan-moi",
		"https://os.zestapp.org/huong-dan/moi-nhan-vien",
		"https://os.zestapp.org/docs/moi/nhan-vien",
		"https://os.zestapp.org/guides/moi/onboarding",
		"https://os.zestapp.org/library/login/setup-guide",
	} {
		if why := badLinkWithRules(clean, hosts, cr); why != "" {
			t.Errorf("clean doc URL %q refused: %s", clean, why)
		}
	}

	for _, bad := range []string{
		"https://os.zestapp.org/invite/abc",
		"https://os.zestapp.org/login/staff",
		"https://os.zestapp.org/signin/staff",
		"https://os.zestapp.org/docs/x?token=abc",
		"https://os.zestapp.org/docs/x?code=123",
		"https://evil.example.com/docs/huong-dan-moi",
	} {
		if why := badLinkWithRules(bad, hosts, cr); why == "" {
			t.Errorf("unsafe URL %q should be refused", bad)
		}
	}
}
