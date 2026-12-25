package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRulesMissingFileFailsClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.json")
	rs := NewRulesStore(missing, true)
	if err := rs.Load(); err == nil {
		t.Fatal("expected missing rules file to fail Load when required")
	}
	if err := rs.Ready(); err == nil {
		t.Fatal("expected Ready() to return an error when rules file is missing")
	}

	e := newGateEnv(t, func(c *Config) {
		c.Quiet = ""
		c.RulesPath = missing
		c.RequireRules = true
	})
	code, out := e.proactive("Hello from agent", "missing:1")
	if code != 503 || out["code"] != "rules_unavailable" {
		t.Fatalf("send with missing rules file: got %d %v, want 503 rules_unavailable", code, out)
	}
	if len(e.fl.sent) != 0 {
		t.Fatalf("message left gateway despite missing rules file: %v", e.fl.sent)
	}
	// Poll and edit also fail closed when rules are missing.
	e.agentSaid(grp2, "E1", "proactive", "✦ old", time.Minute)
	if code, out := e.edit(atok, grp2, "E1", "updated"); code != 503 || out["code"] != "rules_unavailable" {
		t.Fatalf("edit with missing rules file: got %d %v, want 503 rules_unavailable", code, out)
	}
	w := do(e.h, "POST", "/group/poll", atok, `{"chat":"`+grp2+`","question":"Pick one?","options":["A","B"],"key":"p:1"}`)
	if w.Code != 503 || !strings.Contains(w.Body.String(), "rules_unavailable") {
		t.Fatalf("poll with missing rules file: got %d %s, want 503 rules_unavailable", w.Code, w.Body.String())
	}
}

func TestRulesBrokenFileFailsClosed(t *testing.T) {
	cases := map[string]string{
		"invalid json":         `{not valid json`,
		"unsupported version":  `{"version": 99}`,
		"unknown field":        `{"version": 1, "bogus": true}`,
		"bad owner regex":      `{"version": 1, "owner": {"label": "Owen", "impersonationPattern": "[unclosed"}}`,
		"missing brand name":   `{"version": 1, "partnerBrandTerms": [{"name": "", "pattern": "zest"}]}`,
		"bad brand regex":      `{"version": 1, "partnerBrandTerms": [{"name": "ZEST", "pattern": "[bad"}]}`,
		"money missing reason": `{"version": 1, "money": {"pattern": "price", "reason": ""}}`,
		"bad money regex":      `{"version": 1, "money": {"pattern": "[bad", "reason": "no money"}}`,
		"bad freeze regex":     `{"version": 1, "liveFreeze": {"pattern": "[bad", "reason": "frozen"}}`,
		"bad safeDocPrefix":    `{"version": 1, "signin": {"safeDocPrefix": "[bad"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "rules.json")
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			rs := NewRulesStore(p, true)
			if err := rs.Load(); err == nil {
				t.Fatalf("%s: expected Load() error, got nil", name)
			}
			e := newGateEnv(t, func(c *Config) {
				c.Quiet = ""
				c.RulesPath = p
				c.RequireRules = true
			})
			code, out := e.proactive("Hello from agent", "broken:1")
			if code != 503 || out["code"] != "rules_unavailable" {
				t.Fatalf("%s: got %d %v, want 503 rules_unavailable", name, code, out)
			}
			if len(e.fl.sent) != 0 {
				t.Fatalf("%s: message left gateway despite broken rules file", name)
			}
		})
	}
}

func TestRulesBadReloadKeepsLastGoodRules(t *testing.T) {
	p := filepath.Join(t.TempDir(), "rules.json")
	raw, err := os.ReadFile("testdata/fixture-rules.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	rs := NewRulesStore(p, true)
	if err := rs.Load(); err != nil {
		t.Fatal(err)
	}
	if !rs.Current().impersonateRE.MatchString("Owen here") {
		t.Fatal("expected initial rules to match owner impersonation")
	}
	if err := os.WriteFile(p, []byte(`{corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p, later, later)
	if err := rs.Ready(); err != nil {
		t.Fatalf("bad reload after good load should keep last good rules, got err: %v", err)
	}
	if !rs.Current().impersonateRE.MatchString("Owen here") {
		t.Fatal("last good owner impersonation rule was lost after bad reload")
	}
}

func TestPolicyAliasesMapLegacyFlags(t *testing.T) {
	dir := t.TempDir()
	pf := filepath.Join(dir, "chat-policy.json")
	if err := os.WriteFile(pf, []byte(`{"chats":{"`+grp2+`":{"client":true,"acme_legacy":true,"quiet":null}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rs := NewRulesStore("testdata/fixture-rules.json", true)
	if err := rs.Load(); err != nil {
		t.Fatal(err)
	}
	pol := NewPolicy(Config{PolicyPath: pf})
	pol.rules = rs
	if err := pol.Load(); err != nil {
		t.Fatal(err)
	}
	got := pol.For(grp2)
	if !got.LiveFreeze || !got.NoMoney || !got.HideIntro || got.Intro != "" {
		t.Fatalf("expected legacy alias to enable LiveFreeze, NoMoney, HideIntro and clear Intro; got %+v", got)
	}
}

func TestEachMovedRuleIsCaughtByRulesFile(t *testing.T) {
	cr := loadFixtureRules(t)
	cfg := Config{LiveFrozen: true}
	partner := ChatPolicy{Client: true, PartnerOwned: true, Hosts: cr.linkHosts}
	frozen := ChatPolicy{Client: true, LiveFreeze: true, NoMoney: true, Hosts: cr.linkHosts}

	checks := []struct {
		name string
		fn   func() bool
	}{
		{"owner impersonation", func() bool { return len(agentFaultsWithRules("Owen here, sorted", partner, cfg, cr)) > 0 }},
		{"partner brand term ZEST", func() bool { return len(agentFaultsWithRules("built with ZEST", partner, cfg, cr)) > 0 }},
		{"partner brand term acme-kit", func() bool { return len(agentFaultsWithRules("uses acme-kit", partner, cfg, cr)) > 0 }},
		{"link host allowlist", func() bool { return len(linkFaultsWithRules("https://bakery.northbeam.space/ok", cr.linkHosts, cr)) == 0 && len(linkFaultsWithRules("https://evil.example.com/no", cr.linkHosts, cr)) > 0 }},
		{"money refusal", func() bool { return len(agentFaultsWithRules("the invoice is €18", frozen, cfg, cr)) > 0 }},
		{"release hold", func() bool { return len(agentFaultsWithRules("pushed to prod today", frozen, cfg, cr)) > 0 }},
		{"extra signin segment", func() bool { return badLinkWithRules("https://app.northbeam.space/adgang#abc", cr.linkHosts, cr) != "" }},
		{"extra credential key", func() bool { return badLinkWithRules("https://app.northbeam.space/b/app/ind?kode=abc", cr.linkHosts, cr) != "" }},
		{"extra hard label", func() bool { return signinValueWithRules("adgangskode: hunter", cr) }},
		{"extra OTP label", func() bool { return signinValueWithRules("bekræftelseskode: 482913", cr) }},
		{"extra banter", func() bool { return isBanterWithRules(inText{"text", "tak"}, cr) }},
		{"extra stop phrase", func() bool { return anyStopWithRules([]inText{{"text", "stop robotten"}}, cr) }},
		{"policy alias", func() bool { _, ok := cr.policyAliases["acme_legacy"]; return ok }},
		{"env aliases", func() bool { return cr.envAliases.LiveFreezeChats != "" && cr.envAliases.LiveFrozen != "" }},
	}
	for _, c := range checks {
		if !c.fn() {
			t.Errorf("rule check failed: %s", c.name)
		}
	}
}
