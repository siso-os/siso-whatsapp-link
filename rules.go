package main

// Private, per-installation safety rules (loaded at start and reloaded when the file changes).
// Keeps client names, restricted brand terms, owner impersonation patterns, link allow lists,
// money-talk refusals, live-freeze rules, and locale-specific sign-in/banter/stop terms out of
// the public source tree.
//
// On a machine serving real chats (WA_SEND=1 or any client/partner/freeze chat list set),
// a missing or broken rules file fails closed: the gateway refuses to start and refuses to send.
//
// Discovery order in main.go:
//  1. WA_RULES_FILE (when set, must exist and be valid)
//  2. <DataDir>/whatsapp-rules.json (if present)
//  3. ~/.config/siso-secrets/whatsapp-rules.json (default)

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type policyAlias struct {
	LiveFreeze bool `json:"liveFreeze"`
	NoMoney    bool `json:"noMoney"`
	HideIntro  bool `json:"hideIntro"`
}

type envAliases struct {
	LiveFreezeChats string `json:"liveFreezeChats"`
	LiveFrozen      string `json:"liveFrozen"`
}

type brandTerm struct {
	Name    string `json:"name"`
	Pattern string `json:"pattern"`
}

type patternRule struct {
	Pattern string `json:"pattern"`
	Reason  string `json:"reason"`
}

type ownerRule struct {
	Label                string `json:"label"`
	ImpersonationPattern string `json:"impersonationPattern"`
}

type signinRule struct {
	ExtraSegments          []string `json:"extraSegments"`
	ExtraHardSegments      []string `json:"extraHardSegments"`
	SafeDocPrefix          string   `json:"safeDocPrefix"`
	ExtraCredentialKeys    []string `json:"extraCredentialKeys"`
	ExtraHardLabels        []string `json:"extraHardLabels"`
	ExtraOneTimeCodeLabels []string `json:"extraOneTimeCodeLabels"`
}

type listRule struct {
	Extra []string `json:"extra"`
}

type rulesFile struct {
	Version           int                    `json:"version"`
	Owner             ownerRule              `json:"owner"`
	LinkHosts         []string               `json:"linkHosts"`
	PartnerBrandTerms []brandTerm            `json:"partnerBrandTerms"`
	Money             *patternRule           `json:"money"`
	LiveFreeze        *patternRule           `json:"liveFreeze"`
	Signin            signinRule             `json:"signin"`
	Banter            listRule               `json:"banter"`
	Stop              listRule               `json:"stop"`
	PolicyAliases     map[string]policyAlias `json:"policyAliases"`
	EnvAliases        envAliases             `json:"envAliases"`
}

type compiledTerm struct {
	name string
	re   *regexp.Regexp
}

type compiledRules struct {
	ownerLabel          string
	impersonateRE       *regexp.Regexp
	linkHosts           []string
	partnerBrand        []compiledTerm
	moneyRE             *regexp.Regexp
	moneyReason         string
	liveFreezeRE        *regexp.Regexp
	liveFreezeReason    string
	signinSegmentRE     *regexp.Regexp
	hardSigninSegmentRE *regexp.Regexp
	safeDocPrefixRE     *regexp.Regexp
	credentialKeyRE     *regexp.Regexp
	hardLabelRE         *regexp.Regexp
	oneTimeCodeRE       *regexp.Regexp
	banterRE            *regexp.Regexp
	stopRE              *regexp.Regexp
	policyAliases       map[string]policyAlias
	envAliases          envAliases
}

var (
	baseSigninSegments = []string{
		"invite", "invitation", "join", "login", "log-in", "signin", "sign-in",
		"signup", "sign-up", "auth", "oauth2?", "sso", "magic", "magic-link",
		"reset", "reset-password", "verify", "confirm", "activate", "otp", "token",
		"callback", "cdn-cgi",
	}
	baseHardSigninSegments = []string{"cdn-cgi"}
	baseSafeDocPrefix      = `^/(i|b|cases|updates|docs|guides|huong-dan|library)/`
	baseCredentialKeys     = []string{
		"token", "code", "apikey", "secret", "password", "passwd", "pass", "pwd",
		"sig", "signature", "auth", "authorization", "otp", "session", "sessionid",
		"sid", "jwt", "nonce", "ticket", "hmac", "invite", "magic", "credentials?",
	}
	baseHardLabels        = []string{"password", "passwd", "pwd"}
	baseOneTimeCodeLabels = []string{
		"otp", "verification code", `one[- ]time (?:code|password)`, "security code", "passcode",
	}
	baseBanter = []string{
		`ok+(ay)?`, `k+`, `lol+`, `lmao+`, `rofl`, `ha(ha)+h?`, `he(he)+`,
		`calm`, `banging`, `bang`, `nice`, `cool`, `great`, `sweet`,
		`thx`, `thanks?( you| so much)?`, `ty`, `tysm`,
		`yes`, `yep`, `yeah`, `yup`, `no`, `nah`, `nope`,
		`sure`, `bet`, `word`, `fire`, `gm`, `gn`, `good (morning|night)`,
	}
	baseStop = []string{
		`turn (?:this|it|that)(?: \w+)? off`,
		`stop (?:the |this |that )?bot`,
		`shut up bot`,
		`stop (?:messaging|texting|replying|spamming)`,
		`unsubscribe`,
		`mute (?:this|it|the bot)`,
	}
)

// compileCaseInsensitive compiles a pattern compatible with both Go RE2 and JS RegExp(..., "iu").
// An optional leading "(?i)" is stripped before prepending "(?i)" so neither engine double-flags.
func compileCaseInsensitive(pat string) (*regexp.Regexp, error) {
	pat = strings.TrimPrefix(strings.TrimSpace(pat), "(?i)")
	if pat == "" {
		return nil, errors.New("empty pattern")
	}
	return regexp.Compile("(?i)" + pat)
}

func quoteAll(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, regexp.QuoteMeta(s))
		}
	}
	return out
}

func defaultCompiledRules() *compiledRules {
	cr, err := compileRules(rulesFile{Version: 1})
	if err != nil {
		panic("default rules: " + err.Error())
	}
	return cr
}

func compileRules(rf rulesFile) (*compiledRules, error) {
	if rf.Version != 0 && rf.Version != 1 {
		return nil, fmt.Errorf("unsupported rules version %d (want 1)", rf.Version)
	}
	cr := &compiledRules{
		ownerLabel:    strings.TrimSpace(rf.Owner.Label),
		linkHosts:     append([]string{}, rf.LinkHosts...),
		policyAliases: map[string]policyAlias{},
		envAliases:    rf.EnvAliases,
	}
	if cr.ownerLabel == "" {
		cr.ownerLabel = "the owner"
	}
	for k, v := range rf.PolicyAliases {
		k = strings.TrimSpace(k)
		if k != "" {
			cr.policyAliases[k] = v
		}
	}
	if strings.TrimSpace(rf.Owner.ImpersonationPattern) != "" {
		re, err := compileCaseInsensitive(rf.Owner.ImpersonationPattern)
		if err != nil {
			return nil, fmt.Errorf("owner.impersonationPattern: %w", err)
		}
		cr.impersonateRE = re
	}
	for i, bt := range rf.PartnerBrandTerms {
		if strings.TrimSpace(bt.Name) == "" || strings.TrimSpace(bt.Pattern) == "" {
			return nil, fmt.Errorf("partnerBrandTerms[%d]: name and pattern are required", i)
		}
		re, err := compileCaseInsensitive(bt.Pattern)
		if err != nil {
			return nil, fmt.Errorf("partnerBrandTerms[%d]: %w", i, err)
		}
		cr.partnerBrand = append(cr.partnerBrand, compiledTerm{name: bt.Name, re: re})
	}
	if rf.Money != nil {
		if strings.TrimSpace(rf.Money.Pattern) == "" || strings.TrimSpace(rf.Money.Reason) == "" {
			return nil, errors.New("money: pattern and reason are required")
		}
		re, err := compileCaseInsensitive(rf.Money.Pattern)
		if err != nil {
			return nil, fmt.Errorf("money.pattern: %w", err)
		}
		cr.moneyRE = re
		cr.moneyReason = strings.TrimSpace(rf.Money.Reason)
	}
	if rf.LiveFreeze != nil {
		if strings.TrimSpace(rf.LiveFreeze.Pattern) == "" || strings.TrimSpace(rf.LiveFreeze.Reason) == "" {
			return nil, errors.New("liveFreeze: pattern and reason are required")
		}
		re, err := compileCaseInsensitive(rf.LiveFreeze.Pattern)
		if err != nil {
			return nil, fmt.Errorf("liveFreeze.pattern: %w", err)
		}
		cr.liveFreezeRE = re
		cr.liveFreezeReason = strings.TrimSpace(rf.LiveFreeze.Reason)
	}

	segs := append(append([]string{}, baseSigninSegments...), quoteAll(rf.Signin.ExtraSegments)...)
	hardSegs := append(append([]string{}, baseHardSigninSegments...), quoteAll(rf.Signin.ExtraHardSegments)...)
	credKeys := append(append([]string{}, baseCredentialKeys...), quoteAll(rf.Signin.ExtraCredentialKeys)...)
	hardLabels := append(append([]string{}, baseHardLabels...), quoteAll(rf.Signin.ExtraHardLabels)...)
	otpLabels := append(append([]string{}, baseOneTimeCodeLabels...), quoteAll(rf.Signin.ExtraOneTimeCodeLabels)...)
	banter := append(append([]string{}, baseBanter...), quoteAll(rf.Banter.Extra)...)
	stop := append(append([]string{}, baseStop...), quoteAll(rf.Stop.Extra)...)

	safeDoc := strings.TrimSpace(rf.Signin.SafeDocPrefix)
	if safeDoc == "" {
		safeDoc = baseSafeDocPrefix
	}

	var err error
	if cr.signinSegmentRE, err = regexp.Compile(`(?i)^(?:` + strings.Join(segs, "|") + `)$`); err != nil {
		return nil, fmt.Errorf("signinSegment: %w", err)
	}
	if cr.hardSigninSegmentRE, err = regexp.Compile(`(?i)^(?:` + strings.Join(hardSegs, "|") + `)$`); err != nil {
		return nil, fmt.Errorf("hardSigninSegment: %w", err)
	}
	if cr.safeDocPrefixRE, err = regexp.Compile(safeDoc); err != nil {
		return nil, fmt.Errorf("signin.safeDocPrefix: %w", err)
	}
	if cr.credentialKeyRE, err = regexp.Compile(`(?i)^(?:x-amz-[a-z-]+|x-goog-[a-z-]+|(?:[a-z]+[_-])?(?:` + strings.Join(credKeys, "|") + `)|[a-z]+[_-]key)$`); err != nil {
		return nil, fmt.Errorf("credentialKey: %w", err)
	}
	if cr.hardLabelRE, err = regexp.Compile(`(?i)` + wordEdge + `(?:` + strings.Join(hardLabels, "|") + `)\s*[:=：]`); err != nil {
		return nil, fmt.Errorf("hardLabel: %w", err)
	}
	if cr.oneTimeCodeRE, err = regexp.Compile(`(?i)` + wordEdge + `(?:` + strings.Join(otpLabels, "|") + `)[^\p{L}\p{N}_\n\d][^\n\d]{0,23}?\b\d{4,8}\b`); err != nil {
		return nil, fmt.Errorf("oneTimeCode: %w", err)
	}
	if cr.banterRE, err = regexp.Compile(`^(?:` + strings.Join(banter, "|") + `)$`); err != nil {
		return nil, fmt.Errorf("banter: %w", err)
	}
	if cr.stopRE, err = regexp.Compile(`(?i)` + wordEdge + `(?:` + strings.Join(stop, "|") + `)(?:$|[^\p{L}\p{N}_])`); err != nil {
		return nil, fmt.Errorf("stop: %w", err)
	}
	return cr, nil
}

// RulesStore loads and hot-reloads the private safety rules file.
// When required is true (a machine serving real chats), a missing or broken file sets loadErr
// and fails closed (Ready() returns an error; sends are refused with 503 rules_unavailable).
type RulesStore struct {
	path     string
	required bool
	mu       sync.Mutex
	loaded   bool
	loadErr  error
	mtime    time.Time
	cur      *compiledRules
}

func NewRulesStore(path string, required bool) *RulesStore {
	return &RulesStore{path: path, required: required, cur: defaultCompiledRules()}
}

// Load reads the rules file once; returns an error when required and missing, or whenever the file is corrupt.
func (r *RulesStore) Load() error { return r.reload(true) }

// Ready returns nil when sends may proceed under loaded rules, or an error explaining why sends must be refused.
func (r *RulesStore) Ready() error {
	r.reload(false)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadErr != nil {
		return r.loadErr
	}
	if r.required && !r.loaded {
		return errors.New("safety rules file not loaded; refusing to send")
	}
	return nil
}

// Current reloads when the file's mtime changed and returns the active compiled rules.
func (r *RulesStore) Current() *compiledRules {
	r.reload(false)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

func (r *RulesStore) reload(strict bool) error {
	if r.path == "" {
		if r.required {
			err := errors.New("WA_RULES_FILE is not set; refusing to send without safety rules")
			r.mu.Lock()
			r.loadErr = err
			r.mu.Unlock()
			return err
		}
		return nil
	}
	fi, err := os.Stat(r.path)
	if err != nil {
		if os.IsNotExist(err) {
			if r.required {
				msg := fmt.Errorf("%s: missing rules file; refusing to send without safety rules", r.path)
				r.mu.Lock()
				// If rules were previously loaded, keep last good rules only on non-strict reload?
				// No: deleting the safety rules file on disk must fail closed or keep last good.
				// Keeping loadErr non-nil when never loaded refuses all sends immediately.
				if !r.loaded {
					r.loadErr = msg
				} else if !strict {
					log.Printf("rules: %v (keeping last good rules)", msg)
				}
				r.mu.Unlock()
				if strict {
					return msg
				}
				return nil
			}
			r.mu.Lock()
			r.cur = defaultCompiledRules()
			r.mtime = time.Time{}
			r.loadErr = nil
			r.loaded = false
			r.mu.Unlock()
			return nil
		}
		if strict {
			r.mu.Lock()
			r.loadErr = err
			r.mu.Unlock()
		}
		return err
	}
	r.mu.Lock()
	same := r.loaded && fi.ModTime().Equal(r.mtime)
	r.mu.Unlock()
	if same {
		return nil
	}
	b, err := os.ReadFile(r.path)
	var rf rulesFile
	if err == nil {
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		err = dec.Decode(&rf)
	}
	var cr *compiledRules
	if err == nil {
		cr, err = compileRules(rf)
	}
	if err != nil {
		wrapped := fmt.Errorf("%s: %w", r.path, err)
		if strict {
			r.mu.Lock()
			r.loadErr = wrapped
			r.mu.Unlock()
			return wrapped
		}
		log.Printf("rules: %v (keeping last good rules)", wrapped)
		r.mu.Lock()
		if !r.loaded {
			r.loadErr = wrapped
		}
		r.mtime = fi.ModTime()
		r.mu.Unlock()
		return nil
	}
	r.mu.Lock()
	r.cur = cr
	r.mtime = fi.ModTime()
	r.loaded = true
	r.loadErr = nil
	r.mu.Unlock()
	return nil
}

// resolveRulesPath selects the rules file path:
//  1. explicit WA_RULES_FILE (returned verbatim even if missing, so typos fail closed)
//  2. <dataDir>/whatsapp-rules.json if it exists
//  3. ~/.config/siso-secrets/whatsapp-rules.json (default)
func resolveRulesPath(dataDir, home string) string {
	if explicit := strings.TrimSpace(os.Getenv("WA_RULES_FILE")); explicit != "" {
		return explicit
	}
	inData := ""
	if dataDir != "" {
		inData = dataDir + "/whatsapp-rules.json"
		if _, err := os.Stat(inData); err == nil {
			return inData
		}
	}
	if home != "" {
		return home + "/.config/siso-secrets/whatsapp-rules.json"
	}
	return inData
}
