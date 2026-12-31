package main

// The server-side content scan (0.6). A Go port of unclean/linkFaults in cli/siso-wa.mjs, run in the gateway on EVERY
// agent send, so a client-desk responder, a relay or a curl with the agent token is held to the same rule as the CLI.
// The CLI keeps its copy as a fast pre-check; testdata/scan-vectors.json (made from the JS) is loaded by both test
// suites, so the two cannot drift apart unnoticed.
//
// What it refuses, by chat (it names the kind of thing found, never the value):
//   - every agent chat: a message matching the configured owner impersonation pattern (rules.go);
//   - a client's chat (policy.Client): a link off the allow list or with a sign-in in it, an IP, an email, a key, a
//     sign-in;
//   - a partner-owned client's chat (policy.PartnerOwned): restricted agency brand terms from the private rules file;
//   - a chat with policy.NoMoney (not sandbox): money-talk terms from the private rules file;
//   - a chat with policy.LiveFreeze while WA_LIVE_FROZEN=1: any release claim refused during a release hold.

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// stripFormat removes Unicode format characters (category Cf: ZWSP \u200b, ZWNJ \u200c, ZWJ \u200d, RLO \u202e, soft
// hyphen \u00ad, BOM \ufeff, etc.) so invisible chars cannot split words, URLs or secrets past any scan rule.
func stripFormat(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

func privateHost(host string) string {
	switch {
	case strings.HasPrefix(host, "[") || strings.Contains(host, ":") || regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`).MatchString(host):
		return "a link to an IP address"
	case host == "localhost" || strings.HasSuffix(host, ".localhost"):
		return "a link to localhost"
	case strings.HasSuffix(host, ".ts.net") || host == "ts.net" || strings.HasSuffix(host, ".tailscale.net") || host == "tailscale.net":
		return "a link to a tailnet name"
	}
	return ""
}

var (
	allHex      = regexp.MustCompile(`(?i)^[0-9a-f]+$`)
	scheme      = regexp.MustCompile(`:\/\/`)
	schemeOrRel = regexp.MustCompile(`:\/\/|^\/\/`)
)

// looksRandom: a long string with the look of a token: hex, or letters and digits changing class often (not a slug).
func looksRandom(value string) bool {
	s := strings.Map(func(r rune) rune {
		if strings.ContainsRune("-_.~=+/%", r) {
			return -1
		}
		return r
	}, value)
	rs := []rune(s)
	if len(rs) < 16 {
		return false
	}
	if allHex.MatchString(s) {
		return true
	}
	kind := func(r rune) byte {
		switch {
		case r >= 'a' && r <= 'z':
			return 'l'
		case r >= 'A' && r <= 'Z':
			return 'U'
		case r >= '0' && r <= '9':
			return 'd'
		}
		return 'o'
	}
	changes := 0
	for i := 1; i < len(rs); i++ {
		a, b := kind(rs[i-1]), kind(rs[i])
		if a != b && !(a == 'U' && b == 'l') { // CamelCase is words, not noise
			changes++
		}
	}
	return float64(changes)/float64(len(rs)) >= 0.3
}

func decodeURI(s string) string {
	if d, err := url.PathUnescape(s); err == nil {
		return d
	}
	return s
}

// badLink: why one link must not reach a client's chat, or "". Names the part, never its value.
func badLink(raw string, hosts []string) string {
	return badLinkWithRules(raw, hosts, defaultCompiledRules())
}

func badLinkWithRules(raw string, hosts []string, cr *compiledRules) string {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	raw = stripFormat(raw)
	if !strings.HasPrefix(strings.ToLower(raw), "https://") {
		return "a link without https://"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "a link that cannot be read"
	}
	if u.User != nil {
		return "a link with a sign-in in it"
	}
	if strings.ContainsAny(raw, `@\`) {
		return `a link with an @ or \`
	}
	host := strings.ToLower(u.Hostname())
	if p := privateHost(host); p != "" {
		return p
	}
	if u.Port() != "" {
		return "a link with a port"
	}
	allowed := false
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			allowed = true
		}
	}
	if !allowed {
		return "a link to a host off the allow list"
	}
	signin := func(where string) string { return "a link that looks like a sign-in (" + where + ")" }
	var segments []string
	for _, s := range strings.Split(u.EscapedPath(), "/") {
		if s != "" {
			segments = append(segments, s)
		}
	}
	isDocPath := cr.safeDocPrefixRE.MatchString(u.EscapedPath())
	for i, seg := range segments {
		word := decodeURI(seg)
		if cr.signinSegmentRE.MatchString(word) && (!isDocPath || cr.hardSigninSegmentRE.MatchString(word)) &&
			(i < len(segments)-1 || len(u.RawQuery) > 0 || u.Fragment != "") {
			return signin("path /" + strings.ToLower(word))
		}
		if looksRandom(word) && !isReadableSlug(word) {
			return signin("path holds a random string")
		}
	}
	if scheme.MatchString(decodeURI(u.EscapedPath())) {
		return "a link inside a link"
	}
	pairs := func(label string, vals url.Values) string {
		for k, vs := range vals {
			for _, v := range vs {
				if looksRandom(k) || looksRandom(v) {
					return signin(label + " holds a random string")
				}
				if cr.credentialKeyRE.MatchString(k) {
					if len(k) > 24 {
						k = k[:24]
					}
					return signin(label + " " + k)
				}
				if schemeOrRel.MatchString(v) {
					return "a link inside a link"
				}
			}
		}
		return ""
	}
	if q := pairs("query", u.Query()); q != "" {
		return q
	}
	if frag := decodeURI(u.Fragment); frag != "" {
		if scheme.MatchString(frag) {
			return "a link inside a link"
		}
		if strings.ContainsAny(frag, "=&") {
			vals, _ := url.ParseQuery(frag)
			return pairs("#fragment", vals)
		}
		if looksRandom(frag) {
			return signin("#fragment holds a random string")
		}
	}
	return ""
}

var (
	urlInText = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s<>"'` + "`" + `]+`)
	bareLink  = regexp.MustCompile(`(?i)\bwww\.|\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:com|net|org|io|dev|app|ai|co|vn|space|site|cloud|me|xyz|sh|so|gg|ly|tech|info|online|page|link|to)\b(?:[^.\w]|$)|\blocalhost\b`)
	emailRE   = regexp.MustCompile(`\b[\w.+-]+@[\w-]+(?:\.[\w-]+)+\b`)
	trimTail  = regexp.MustCompile(`[.,;:!?)\]}'"”’»]+$`)
)

// linkFaults: why the links in text must not reach a client's chat (empty when every link is one of our own pages).
func linkFaults(text string, hosts []string) []string {
	return linkFaultsWithRules(text, hosts, defaultCompiledRules())
}

func linkFaultsWithRules(text string, hosts []string, cr *compiledRules) []string {
	text = stripFormat(text)
	var faults []string
	for _, m := range urlInText.FindAllString(text, -1) {
		if why := badLinkWithRules(trimTail.ReplaceAllString(m, ""), hosts, cr); why != "" {
			faults = append(faults, why)
		}
	}
	rest := emailRE.ReplaceAllString(urlInText.ReplaceAllString(text, " "), " ")
	for _, m := range bareLink.FindAllString(rest, -1) {
		m = strings.TrimRightFunc(m, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		lm := strings.ToLower(m)
		switch {
		case lm == "localhost":
			faults = append(faults, "a link to localhost")
		case strings.HasSuffix(lm, "ts.net"):
			faults = append(faults, "a link to a tailnet name")
		default:
			faults = append(faults, "a link without https://")
		}
	}
	return faults
}

const wordEdge = `(?:^|[^\p{L}\p{N}_])`

var (
	softLabel = regexp.MustCompile(`(?i)` + wordEdge + "(pass|token|secret|api[_ -]?key)\\s*([:=：])\\s*([\"'`“‘]?)([^\\s\"'`”’,;)]*)")
	passCount = regexp.MustCompile(`^[\d.,]*[/%][\d.,%]*$`)
	passWord  = regexp.MustCompile(`(?i)^pass$`)
)

// signinValue: whether text holds a sign-in: a labelled password, a labelled token-like value, or a one-time code.
func signinValue(text string) bool {
	return signinValueWithRules(text, defaultCompiledRules())
}

func signinValueWithRules(text string, cr *compiledRules) bool {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	text = stripFormat(text)
	if cr.hardLabelRE.MatchString(text) || cr.oneTimeCodeRE.MatchString(text) {
		return true
	}
	for _, m := range softLabel.FindAllStringSubmatch(text, -1) {
		label, sep, quote, value := m[1], m[2], m[3], m[4]
		if passWord.MatchString(label) && passCount.MatchString(value) {
			continue // "pass: 12/12", "pass: 98%": a test count
		}
		if sep != ":" && sep != "：" {
			return true // KEY=value
		}
		if quote != "" {
			return true
		}
		if regexp.MustCompile(`\d`).MatchString(value) || hasInnerCapital(value) ||
			(len([]rune(value)) >= 8 && strings.ContainsAny(value, "-_.+/")) {
			return true
		}
	}
	return false
}

func hasInnerCapital(s string) bool {
	for i, r := range []rune(s) {
		if i > 0 && r >= 'A' && r <= 'Z' {
			return true
		}
	}
	return false
}

var (
	ipRE         = regexp.MustCompile(`(?i)\b(?:\d{1,3}\.){3}\d{1,3}\b|\b(?:[0-9a-f]{1,4}:){4,7}[0-9a-f]{1,4}\b|\b(?:[0-9a-f]{1,4}:){1,6}:(?:[0-9a-f]{1,4})?\b`)
	keyRE        = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY|\b(?:sk|pk|rk)[-_](?:live|test|ant|proj)?[-_]?[A-Za-z0-9_-]{16,}|\b(?:ghp|gho|ghs|ghu|github_pat|xox[abprs]|glpat|AKIA|AIza|eyJ)[A-Za-z0-9_\-.]{12,}`)
	longRun      = regexp.MustCompile(`[A-Za-z0-9_-]{32,}`)
	readableSlug = regexp.MustCompile(`^(?:\d{4}-\d{2}-\d{2}-)?[a-z][a-z0-9]*(?:-[a-z0-9]+){2,}$`)
)

// isReadableSlug recognizes kebab-case doc slugs (e.g. 2026-12-20-stock-export-sync-fix), never random tokens.
func isReadableSlug(s string) bool {
	return readableSlug.MatchString(s) && !allHex.MatchString(strings.ReplaceAll(s, "-", ""))
}

// hasKey: the key shapes above, or a run of 32+ letters, digits, - and _ holding a digit and a letter (a token).
func hasKey(text string) bool {
	text = stripFormat(text)
	if keyRE.MatchString(text) {
		return true
	}
	// Strip URLs before checking 32+ char dash-containing runs so readable URL slugs never trip as keys.
	stripped := urlInText.ReplaceAllString(text, " ")
	for _, run := range longRun.FindAllString(stripped, -1) {
		if isReadableSlug(run) {
			continue
		}
		if strings.IndexFunc(run, unicode.IsDigit) >= 0 && strings.IndexFunc(run, unicode.IsLetter) >= 0 {
			return true
		}
	}
	return false
}

// uncleanText is the client-chat scan: the kinds of thing in text a client's chat must never get.
func uncleanText(text string, hosts []string, partnerOwned bool) []string {
	return uncleanTextWithRules(text, hosts, partnerOwned, defaultCompiledRules())
}

func uncleanTextWithRules(text string, hosts []string, partnerOwned bool, cr *compiledRules) []string {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	text = stripFormat(text)
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, f := range linkFaultsWithRules(text, hosts, cr) {
		add(f)
	}
	if ipRE.MatchString(text) {
		add("an IP address")
	}
	if emailRE.MatchString(text) {
		add("an email address")
	}
	if hasKey(text) {
		add("a key")
	}
	if signinValueWithRules(text, cr) {
		add("a sign-in")
	}
	if partnerOwned {
		for _, bt := range cr.partnerBrand {
			if bt.re.MatchString(text) {
				add(bt.name)
			}
		}
	}
	return out
}

// agentFaults is everything the gateway's scan refuses in one agent send to a chat with this policy (names only).
func agentFaults(bare string, pol ChatPolicy, cfg Config) []string {
	return agentFaultsWithRules(bare, pol, cfg, defaultCompiledRules())
}

// badOnboardingLinkWithRules validates one link in a kind:"onboarding" delivery: strictly https:// on an allowlisted host,
// no private/IP/port/userinfo/nested-link, while permitting one-time sign-in paths and tokens on that allowlisted host.
func badOnboardingLinkWithRules(raw string, hosts []string, cr *compiledRules) string {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	raw = stripFormat(raw)
	if !strings.HasPrefix(strings.ToLower(raw), "https://") {
		return "a link without https://"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "a link that cannot be read"
	}
	if u.User != nil {
		return "a link with a sign-in in it"
	}
	if strings.ContainsAny(raw, `@\`) {
		return `a link with an @ or \`
	}
	host := strings.ToLower(u.Hostname())
	if p := privateHost(host); p != "" {
		return p
	}
	if u.Port() != "" {
		return "a link with a port"
	}
	allowed := false
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			allowed = true
		}
	}
	if !allowed {
		return "a link to a host off the allow list"
	}
	if scheme.MatchString(decodeURI(u.EscapedPath())) {
		return "a link inside a link"
	}
	for _, vs := range u.Query() {
		for _, v := range vs {
			if schemeOrRel.MatchString(v) {
				return "a link inside a link"
			}
		}
	}
	if frag := decodeURI(u.Fragment); frag != "" && scheme.MatchString(frag) {
		return "a link inside a link"
	}
	return ""
}

func onboardingLinkFaultsWithRules(text string, hosts []string, cr *compiledRules) []string {
	text = stripFormat(text)
	var faults []string
	matches := urlInText.FindAllString(text, -1)
	if len(matches) > 1 {
		faults = append(faults, "more than one link in an onboarding message")
	}
	for _, m := range matches {
		if why := badOnboardingLinkWithRules(trimTail.ReplaceAllString(m, ""), hosts, cr); why != "" {
			faults = append(faults, why)
		}
	}
	rest := emailRE.ReplaceAllString(urlInText.ReplaceAllString(text, " "), " ")
	for _, m := range bareLink.FindAllString(rest, -1) {
		m = strings.TrimRightFunc(m, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		lm := strings.ToLower(m)
		switch {
		case lm == "localhost":
			faults = append(faults, "a link to localhost")
		case strings.HasSuffix(lm, "ts.net"):
			faults = append(faults, "a link to a tailnet name")
		default:
			faults = append(faults, "a link without https://")
		}
	}
	return faults
}

func uncleanOnboardingTextWithRules(text string, hosts []string, partnerOwned bool, cr *compiledRules) []string {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	text = stripFormat(text)
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, f := range onboardingLinkFaultsWithRules(text, hosts, cr) {
		add(f)
	}
	if ipRE.MatchString(text) {
		add("an IP address")
	}
	if emailRE.MatchString(text) {
		add("an email address")
	}
	if hasKey(text) {
		add("a key")
	}
	if signinValueWithRules(text, cr) {
		add("a sign-in")
	}
	if partnerOwned {
		for _, bt := range cr.partnerBrand {
			if bt.re.MatchString(text) {
				add(bt.name)
			}
		}
	}
	return out
}

func agentFaultsForKindWithRules(bare string, kind Kind, pol ChatPolicy, cfg Config, cr *compiledRules) []string {
	if kind != KindOnboarding {
		return agentFaultsWithRules(bare, pol, cfg, cr)
	}
	if cr == nil {
		cr = defaultCompiledRules()
	}
	bare = stripFormat(bare)
	var out []string
	if cr.impersonateRE != nil && cr.impersonateRE.MatchString(bare) {
		out = append(out, "words that speak as "+cr.ownerLabel)
	}
	out = append(out, uncleanOnboardingTextWithRules(bare, pol.Hosts, pol.PartnerOwned, cr)...)
	if pol.NoMoney && !pol.Sandbox && cr.moneyRE != nil && cr.moneyRE.MatchString(bare) {
		out = append(out, cr.moneyReason)
	}
	if cfg.LiveFrozen && pol.LiveFreeze && !pol.InternalOps && cr.liveFreezeRE != nil && cr.liveFreezeRE.MatchString(bare) {
		out = append(out, cr.liveFreezeReason)
	}
	return out
}

func agentFaultsWithRules(bare string, pol ChatPolicy, cfg Config, cr *compiledRules) []string {
	if cr == nil {
		cr = defaultCompiledRules()
	}
	bare = stripFormat(bare)
	var out []string
	if cr.impersonateRE != nil && cr.impersonateRE.MatchString(bare) {
		out = append(out, "words that speak as "+cr.ownerLabel)
	}
	if pol.Client || pol.PartnerOwned {
		out = append(out, uncleanTextWithRules(bare, pol.Hosts, pol.PartnerOwned, cr)...)
	} else if pol.InternalOps {
		// Internal ops chats allow arbitrary links, IPs, PRs and LIVE outage wording,
		// but still never leak keys or sign-ins.
		if hasKey(bare) {
			out = append(out, "a key")
		}
		if signinValueWithRules(bare, cr) {
			out = append(out, "a sign-in")
		}
	}
	if pol.NoMoney && !pol.Sandbox && cr.moneyRE != nil && cr.moneyRE.MatchString(bare) {
		out = append(out, cr.moneyReason)
	}
	if cfg.LiveFrozen && pol.LiveFreeze && !pol.InternalOps && cr.liveFreezeRE != nil && cr.liveFreezeRE.MatchString(bare) {
		out = append(out, cr.liveFreezeReason)
	}
	return out
}
