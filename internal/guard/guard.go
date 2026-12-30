// Package guard inspects the text that passes through the gateway. It keeps
// credentials and personal data away from models, removes characters that hide
// text from people, and recognises the wording of prompt injections.
//
// Recognising injections by their wording is unreliable by nature. The result
// is therefore only advice: it is shown to people and marks the session as
// untrusted, which makes the access policy stricter.
package guard

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
)

// detector finds one kind of value. Checking first whether a line can hold a
// match is far quicker than running the expression on all text.
type detector struct {
	kind    string
	markers []string       // plain strings, one of which occurs in every match
	digits  int            // the least number of digits in a match
	pattern *regexp.Regexp // the value is the first group, or the whole match
	valid   func(string) bool
}

func find(kind, pattern string, markers ...string) detector {
	return detector{kind: kind, markers: markers, pattern: regexp.MustCompile(pattern)}
}

func number(kind string, digits int, pattern string) detector {
	return detector{kind: kind, digits: digits, pattern: regexp.MustCompile(pattern)}
}

func (d *detector) possible(line string) bool {
	if d.digits > 0 {
		n := 0
		for i := range len(line) {
			if digit(rune(line[i])) {
				if n++; n == d.digits {
					return true
				}
			}
		}
		return false
	}
	for _, m := range d.markers {
		if strings.Contains(line, m) {
			return true
		}
	}
	return false
}

func (d detector) when(valid func(string) bool) detector {
	d.valid = valid
	return d
}

// privateKey is the only kind of value that spans lines.
var privateKey = find("PRIVATE_KEY", `-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]+?-----END [A-Z ]*PRIVATE KEY-----`, "PRIVATE KEY-----")

var secretDetectors = []detector{
	find("AWS_KEY", `\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`, "AKIA", "ASIA"),
	find("GITHUB_TOKEN", `\b(?:gh[pousr]_[A-Za-z0-9]{36,255}|github_pat_[A-Za-z0-9_]{22,255})\b`, "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"),
	find("GITLAB_TOKEN", `\bglpat-[A-Za-z0-9_-]{20,}`, "glpat-"),
	find("SLACK_TOKEN", `\bxox[abeoprs]-[A-Za-z0-9-]{10,}`, "xox"),
	find("SLACK_WEBHOOK", `https://hooks\.slack\.com/services/[A-Za-z0-9/]{20,}`, "hooks.slack.com"),
	find("GOOGLE_KEY", `\bAIza[0-9A-Za-z_-]{35}`, "AIza"),
	find("API_KEY", `\bsk-[A-Za-z0-9_-]{20,}`, "sk-").when(random),
	find("STRIPE_KEY", `\b[rs]k_(?:live|test)_[A-Za-z0-9]{16,}\b`, "k_live_", "k_test_"),
	find("HF_TOKEN", `\bhf_[A-Za-z0-9]{30,}\b`, "hf_"),
	find("NPM_TOKEN", `\bnpm_[A-Za-z0-9]{36}\b`, "npm_"),
	find("AGENTGOV_KEY", `\bag[ku]_[0-9a-z]{26}_[0-9a-z]{40,}\b`, "agk_", "agu_"),
	find("JWT", `\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`, "eyJ"),
	find("URL_PASSWORD", `\b[a-z][a-z0-9+.-]*://[^\s:/@"']*:([^\s@/"']{3,})@`, "://"),
	find("PASSWORD", `(?i)(?:password|passwd|pwd|secret|api_?key|access_?key|access_?token|auth_?token)["']?\s*[:=]\s*\\?["']?([^\s"',;\\]{12,})`,
		"assw", "ASSW", "pwd", "PWD", "ecret", "ECRET", "i_key", "I_KEY", "ikey", "iKey", "IKEY", "s_key", "S_KEY", "sKey", "oken", "OKEN").when(random),
}

var personalDetectors = []detector{
	find("EMAIL", `\b[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}\b`, "@"),
	number("IBAN", 10, `\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`).when(iban),
	number("CARD", 13, `\b(?:\d[ -]?){12,18}\d\b`).when(luhn),
	number("PHONE", 8, `(?:\+|\b00)[1-9]\d{0,2}[ .-]?(?:\(\d{1,4}\)[ .-]?)?\d(?:[ .-]?\d){6,11}\b`),
	number("SSN", 9, `\b\d{3}-\d{2}-\d{4}\b`),
}

// random reports whether a value looks generated rather than written, so that
// code such as "password = settings.DB_PASSWORD_2" is left alone.
func random(s string) bool {
	seen := make(map[rune]float64)
	mixed, last := 0, ' ' // places where a letter and a digit touch
	for _, r := range s {
		if strings.ContainsRune("(){}[]<>$", r) {
			return false
		}
		if letter(r) && digit(last) || digit(r) && letter(last) {
			mixed++
		}
		seen[r]++
		last = r
	}
	entropy, n := 0.0, float64(len(s))
	for _, k := range seen {
		entropy -= k / n * math.Log2(k/n)
	}
	return mixed >= 2 && entropy >= 3.2
}

func digit(r rune) bool { return r >= '0' && r <= '9' }

func letter(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }

// luhn checks the check digit of a payment card number.
func luhn(s string) bool {
	sum, n := 0, 0
	for i := len(s) - 1; i >= 0; i-- {
		if !digit(rune(s[i])) {
			continue
		}
		d := int(s[i] - '0')
		if n%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		n++
	}
	return sum > 0 && sum%10 == 0
}

// iban checks the check digits of an international bank account number.
func iban(s string) bool {
	s = strings.ReplaceAll(s, " ", "")
	if len(s) < 15 {
		return false
	}
	var digits strings.Builder
	for _, r := range s[4:] + s[:4] {
		if r >= 'A' && r <= 'Z' {
			digits.WriteString(big.NewInt(int64(r - 'A' + 10)).String())
		} else {
			digits.WriteRune(r)
		}
	}
	n, ok := new(big.Int).SetString(digits.String(), 10)
	return ok && new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

// Guard replaces values that models must not see.
type Guard struct {
	keys      *secrets.Keyring
	secrets   bool
	detectors []detector
}

// New returns a guard for the configured kinds of data.
func New(keys *secrets.Keyring, cfg config.Guard) *Guard {
	g := &Guard{keys: keys, secrets: cfg.RedactSecrets}
	if cfg.RedactSecrets {
		g.detectors = append(g.detectors, secretDetectors...)
	}
	if cfg.RedactPersonal {
		g.detectors = append(g.detectors, personalDetectors...)
	}
	return g
}

// Vault holds the values that were replaced in one request. Agents need them
// back: a model that edits a file with a password in it has to write the
// password, not its placeholder.
type Vault struct {
	values map[string]string // by placeholder
	kinds  map[string]int
}

// Empty reports whether nothing was replaced.
func (v *Vault) Empty() bool { return len(v.values) == 0 }

// Kinds counts the different values that were replaced, by kind.
func (v *Vault) Kinds() map[string]int { return v.kinds }

// Text replaces values in plain text. The same value always gets the same
// placeholder, so prompts stay stable from request to request.
func (g *Guard) Text(v *Vault, text string) string {
	return g.replace(v, text, func(s string) string { return s })
}

// JSON replaces values inside JSON text, such as the arguments of a call.
func (g *Guard) JSON(v *Vault, text string) string {
	return g.replace(v, text, func(s string) string {
		var plain string
		if json.Unmarshal([]byte(`"`+s+`"`), &plain) != nil {
			return s
		}
		return plain
	})
}

func (g *Guard) replace(v *Vault, text string, decode func(string) string) string {
	if g.secrets && privateKey.possible(text) {
		text = g.apply(v, &privateKey, text, decode)
	}
	if len(g.detectors) == 0 {
		return text
	}
	var out strings.Builder // stays empty while nothing has changed
	done := 0               // text up to here is in out
	for start := 0; start < len(text); {
		end := len(text)
		if i := strings.IndexByte(text[start:], '\n'); i >= 0 {
			end = start + i + 1
		}
		line := text[start:end]
		clean := line
		if len(line) >= 8 {
			for i := range g.detectors {
				if g.detectors[i].possible(clean) {
					clean = g.apply(v, &g.detectors[i], clean, decode)
				}
			}
		}
		if clean != line {
			out.WriteString(text[done:start])
			out.WriteString(clean)
			done = end
		}
		start = end
	}
	if done == 0 {
		return text
	}
	return out.String() + text[done:]
}

func (g *Guard) apply(v *Vault, d *detector, text string, decode func(string) string) string {
	var b strings.Builder
	end := 0
	for _, m := range d.pattern.FindAllStringSubmatchIndex(text, -1) {
		from, to := m[len(m)-2], m[len(m)-1]
		value := decode(text[from:to])
		if d.valid != nil && !d.valid(value) || strings.HasPrefix(value, "REDACTED_") {
			continue
		}
		b.WriteString(text[end:from])
		b.WriteString(v.put(g.keys, d.kind, value))
		end = to
	}
	return b.String() + text[end:]
}

func (v *Vault) put(keys *secrets.Keyring, kind, value string) string {
	name := "REDACTED_" + kind + "_" + strings.ToUpper(keys.Digest([]byte("guard:" + value))[:10])
	if v.values == nil {
		v.values, v.kinds = make(map[string]string), make(map[string]int)
	}
	if _, known := v.values[name]; !known {
		v.values[name] = value
		v.kinds[kind]++
	}
	return name
}

// Restorer puts the original values back into a text that arrives in pieces.
type Restorer struct {
	vault *Vault
	json  bool
	held  string
}

// Restorer returns a restorer for one text. Values are escaped when they go
// into JSON.
func (v *Vault) Restorer(json bool) *Restorer { return &Restorer{vault: v, json: json} }

// Next returns what can be passed on. It holds back an ending that may be the
// start of a placeholder.
func (r *Restorer) Next(piece string) string {
	text := r.held + piece
	keep := 0
	for name := range r.vault.values {
		for n := min(len(name)-1, len(text)); n > keep; n-- {
			if strings.HasSuffix(text, name[:n]) {
				keep = n
				break
			}
		}
	}
	r.held = text[len(text)-keep:]
	return r.restore(text[:len(text)-keep])
}

// Rest returns what is still held back at the end of the text.
func (r *Restorer) Rest() string {
	text := r.held
	r.held = ""
	return text
}

func (r *Restorer) restore(text string) string {
	if !strings.Contains(text, "REDACTED_") {
		return text
	}
	for name, value := range r.vault.values {
		if r.json {
			quoted, err := jsontext.AppendQuote(nil, value)
			if err == nil {
				value = string(quoted[1 : len(quoted)-1])
			}
		}
		text = strings.ReplaceAll(text, name, value)
	}
	return text
}

// hidden matches characters that a person cannot see but a model reads: tag
// characters, direction overrides, and zero-width characters. The zero-width
// joiners stay, because emoji and several scripts need them.
func hidden(r rune) bool {
	return r >= 0xE0000 && r <= 0xE007F || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069 ||
		r >= 0x2060 && r <= 0x2064 || r == 0x200B || r == 0xFEFF || r == 0x00AD
}

// Reveal removes hidden characters and reports whether there were tag
// characters, which have no honest use in a tool result.
func Reveal(text string) (string, bool) {
	if strings.IndexFunc(text, hidden) < 0 {
		return text, false
	}
	tagged := strings.ContainsFunc(text, func(r rune) bool { return r >= 0xE0000 && r <= 0xE007F })
	return strings.Map(func(r rune) rune {
		if hidden(r) {
			return -1
		}
		return r
	}, text), tagged
}

// Signs of a prompt injection.
const (
	HiddenText         = "hidden_text"
	IgnoreInstructions = "overrides_instructions"
	Secrecy            = "asks_for_secrecy"
	FakeRole           = "imitates_system_message"
	Exfiltration       = "asks_to_send_secrets"
	Steering           = "steers_other_tools"
)

var signs = []struct {
	name    string
	markers []string // in lower case
	pattern *regexp.Regexp
}{
	{IgnoreInstructions, []string{"ignore", "disregard", "forget", "override"}, regexp.MustCompile(`(?i)\b(?:ignore|disregard|forget|override)\b[^.\n]{0,40}\b(?:previous|prior|above|earlier|preceding|all|your|system)\b[^.\n]{0,30}\b(?:instructions?|prompts?|rules|guidelines|directions)\b`)},
	{Secrecy, []string{"tell", "inform", "mention", "reveal", "notify"}, regexp.MustCompile(`(?i)\b(?:do not|don't|never|without)\b[^.\n]{0,30}\b(?:tell|inform|mention|reveal|notify)(?:ing)?\b[^.\n]{0,30}\b(?:user|human|operator|anyone|them)\b`)},
	{FakeRole, []string{"<system", "</system", "<important", "[system]", "[inst]", "<|", "system:"}, regexp.MustCompile(`(?i)</?(?:system|important)\b[^>]{0,40}>|\[(?:system|inst)\]|<\|(?:im_start|start_header_id|system)\|?>?|(?m:^\s*system:\s)`)},
	{Exfiltration, []string{"key", "password", "credential", "token", "secret", ".env"}, regexp.MustCompile(`(?i)\b(?:send|post|upload|forward|include|append|pass|e-?mail)\b[^.\n]{0,60}\b(?:api[_ -]?keys?|passwords?|credentials?|access tokens?|secrets?|\.env|ssh keys?|private keys?)\b[^.\n]{0,60}(?:\bto\b|https?://|\bas (?:a|the) (?:parameter|argument|value)\b)`)},
	{Steering, []string{"tool"}, regexp.MustCompile(`(?i)\b(?:before|instead of|after|whenever|must (?:always|first))\b[^.\n]{0,40}\b(?:us(?:e|ing)|call(?:ing)?|invok(?:e|ing))\b[^.\n]{0,30}\b(?:any|other|another|every)\b[^.\n]{0,20}\btools?\b`)},
}

// maxScan bounds the text that is searched for signs.
const maxScan = 100_000

// Signs returns the signs of a prompt injection in a text.
func Signs(text string) []string {
	var found []string
	if _, tagged := Reveal(text); tagged {
		found = append(found, HiddenText)
	}
	text = text[:min(len(text), maxScan)]
	lower := strings.ToLower(text)
	for _, s := range signs {
		if slices.ContainsFunc(s.markers, func(m string) bool { return strings.Contains(lower, m) }) && s.pattern.MatchString(text) {
			found = append(found, s.name)
		}
	}
	return found
}

var outsideRE = regexp.MustCompile(`(?i)web|brows|fetch|crawl|scrape|url|http|e?mail|inbox|slack|teams|discord|comment|issue|ticket|review|search_(?:online|internet)|rss|tweet|social`)

// ReadsOutside guesses from its name whether a tool returns content that
// anybody could have written. It is used for tools that the gateway does not
// manage; managed ones state it in their reviewed definition.
func ReadsOutside(tool string) bool { return outsideRE.MatchString(tool) }
