package gtfo

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf8"
)

const (
	envProfiles  = `([._-](local|dev(elopment)?|prod(uction)?|preprod|prd|stage|staging|test(ing)?|qa|uat|live|ci|docker|compose|server|aws|mail|openai|anthropic))*`
	backupSuffix = `([._-](bak|back|backup[0-9]*|copy|old|orig|save(\.[0-9]+)?|swp|tmp)|~)`
	configSuffix = `\.(json|ya?ml)`
	// Go regex has no negative lookahead, so match every path component except "types".
	pathComponentExceptTypes = `(?:[^/]{1,4}|[^t/][^/]*|t[^y/][^/]*|ty[^p/][^/]*|typ[^e/][^/]*|type[^s/][^/]*|types[^/][^/]*)`
)

var builtinScanRules = map[string]string{
	// Only .env dotfiles accept profile and backup suffixes.
	".env":             `(?:\.env(` + configSuffix + `)?|\.env\.config|\.flaskenv|/\.env` + envProfiles + `((\.php)?` + backupSuffix + `)?)$`,
	".env.vault":       `\.env\.vault$`,
	"git-metadata":     `/\.git/(HEAD|config|index|logs/HEAD|packed-refs|COMMIT_EDITMSG)$`,
	"credential-files": `/\.(aws/credentials|aws/cli/cache|ssh/id_(dsa|ecdsa|ed25519|rsa)|git-credentials|gitconfig|netrc|pgpass|htpasswd|s3cfg)` + backupSuffix + `?$`,
	"config-backup":    `/web\.config` + backupSuffix + `$`,
	"shell-files":      `/\.(bash_history|bashrc|profile|zsh_history|zshrc)$`,
	// Not backupSuffix: adds .txt, rejects ~, copy, and orig forms.
	"php-backups": `/(index|database|settings|configuration|config\.inc)\.php[._-](bak|old|save|txt)$`,
	"cloud-credentials": `(?:/(bedrock/credentials|bedrock-credentials)|/(` +
		`firebase-adminsdk|google-services|serviceAccountKey|service-account|sa|` +
		`apikeys|gcp-sa|gcp-key|google-key|firebase-key|secrets|[a-z0-9_-]+credentials)` +
		configSuffix +
		`|/credentials\.ya?ml|^/(?:(?:[^/]+/)*(?:` +
		pathComponentExceptTypes +
		`/|/+))?credentials\.json|/secrets\.txt)$`,
	"cloud-config": `/(\.aws/config|s3\.(key|secret)|` +
		`(\.azure-pipelines|aws-bedrock|amplify|serverless|sam-template)\.ya?ml|` +
		`(aws|azure|vertex(-ai)?|google-ai|azure-openai|sendgrid|hubspot|vercel)` +
		configSuffix +
		`)$`,
	"agent-config":    `/(\.claude/settings|\.?mcp|opencode)` + configSuffix + `$`,
	"terraform":       `/(secrets\.tfvars|terraform\.(tfstate|tfvars))` + backupSuffix + `?$`,
	"spring-actuator": `/actuator/(configprops|env|heapdump|mappings)$`,
	"svn-metadata":    `/\.svn/entries$`,
}

type builtinRule struct {
	slot        int
	pattern     *regexp.Regexp // nil when the literal suffix is a complete match
	requiresDot bool
}

type candidate struct {
	suffix string
	rule   *builtinRule
}

type ruleIndex struct {
	slots      map[string]int
	byLastByte [256][]candidate
	fallback   []*builtinRule
}

var builtinIndex = indexRules(builtinScanRules)

// Build one index for all routers. Only built-ins have a bounded, trusted
// set of alternatives. Custom expressions always go through regexp.Compile.
func indexRules(patterns map[string]string) *ruleIndex {
	index := &ruleIndex{slots: make(map[string]int, len(patterns))}
	for id, pattern := range patterns {
		parsed, err := syntax.Parse(pattern, syntax.Perl)
		if err != nil {
			panic(fmt.Sprintf("gtfo: invalid built-in rule %q: %v", id, err))
		}
		slot := len(index.slots)
		index.slots[id] = slot
		rule := &builtinRule{slot: slot, requiresDot: requiresDot(parsed)}
		if parsed.Op != syntax.OpConcat || parsed.Sub[len(parsed.Sub)-1].Op != syntax.OpEndText {
			rule.pattern = regexp.MustCompile(pattern)
			index.fallback = append(index.fallback, rule)
			continue
		}

		// Remove only the final $; internal anchors still require a regex.
		parsed.Sub = parsed.Sub[:len(parsed.Sub)-1]
		partial := make(suffixSet)
		literals := partial.expand(parsed, []string{""})
		for _, suffix := range literals {
			index.add(suffix, rule)
		}
		if len(partial) > 0 {
			check := &builtinRule{slot: slot, requiresDot: rule.requiresDot, pattern: regexp.MustCompile(pattern)}
			for suffix := range partial {
				index.add(suffix, check)
			}
		}
	}
	return index
}

func (index *ruleIndex) add(suffix string, rule *builtinRule) {
	if suffix == "" {
		index.fallback = append(index.fallback, rule)
		return
	}
	last := suffix[len(suffix)-1]
	index.byLastByte[last] = append(index.byLastByte[last], candidate{suffix, rule})
}

type suffixSet map[string]bool

func (s suffixSet) add(tails []string) {
	for _, tail := range tails {
		s[tail] = true
	}
}

// expand walks backwards from $. Returned strings are exact alternatives.
// When a prefix varies, record its known endings in s for regex verification.
func (s suffixSet) expand(re *syntax.Regexp, tails []string) []string {
	switch re.Op {
	case syntax.OpEmptyMatch:
		return tails
	case syntax.OpLiteral:
		literal := string(re.Rune)
		// Go regexes also match RuneError against invalid UTF-8 bytes.
		if re.Flags&syntax.FoldCase != 0 || strings.ContainsRune(literal, utf8.RuneError) {
			break
		}
		out := make([]string, len(tails))
		for i, tail := range tails {
			out[i] = literal + tail
		}
		return out
	case syntax.OpConcat:
		for i := len(re.Sub) - 1; i >= 0 && len(tails) > 0; i-- {
			tails = s.expand(re.Sub[i], tails)
		}
		return tails
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			out = append(out, s.expand(sub, tails)...)
		}
		return out
	case syntax.OpCapture:
		return s.expand(re.Sub[0], tails)
	case syntax.OpQuest:
		out := append([]string(nil), tails...)
		return append(out, s.expand(re.Sub[0], tails)...)
	case syntax.OpStar, syntax.OpPlus, syntax.OpRepeat:
		// If there is no fixed text after a repeat, use its last occurrence.
		for _, tail := range tails {
			if tail == "" {
				s.add(s.expand(re.Sub[0], []string{""}))
			} else {
				s[tail] = true
			}
		}
		if re.Op == syntax.OpStar || re.Op == syntax.OpRepeat && re.Min == 0 {
			return tails
		}
		return nil
	case syntax.OpCharClass:
		return s.expandTrailingASCIIClass(re, tails)
	}
	s.add(tails)
	return nil
}

func (s suffixSet) expandTrailingASCIIClass(re *syntax.Regexp, tails []string) []string {
	// Index trailing ASCII classes such as backup numbers by byte.
	if len(re.Rune) == 0 {
		return nil
	}

	if re.Rune[len(re.Rune)-1] >= utf8.RuneSelf {
		s.add(tails)
		return nil
	}
	for _, tail := range tails {
		if tail != "" {
			s[tail] = true
			continue
		}
		for i := 0; i < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				s[string(r)] = true
			}
		}
	}
	return nil
}

// requiresDot reports whether every match of re contains a literal '.'.
func requiresDot(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if r == '.' {
				return true
			}
		}
		return false
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			if requiresDot(sub) {
				return true
			}
		}
		return false
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			if !requiresDot(sub) {
				return false
			}
		}
		return len(re.Sub) > 0
	case syntax.OpCapture, syntax.OpPlus:
		return requiresDot(re.Sub[0])
	case syntax.OpRepeat:
		return re.Min > 0 && requiresDot(re.Sub[0])
	default:
		// Only the cases above prove that a literal dot is required.
		return false
	}
}

type scanRules struct {
	disabled []bool
	custom   []*regexp.Regexp
}

func newScanRules(patterns, disabledBuiltins []string) (scanRules, error) {
	var rules scanRules
	if len(disabledBuiltins) > 0 {
		rules.disabled = make([]bool, len(builtinIndex.slots))
	}
	for _, id := range disabledBuiltins {
		slot, ok := builtinIndex.slots[id]
		if !ok {
			return scanRules{}, fmt.Errorf("disabledBuiltins: unknown built-in ID %q", id)
		}
		rules.disabled[slot] = true
	}

	rules.custom = make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			return scanRules{}, fmt.Errorf("rules: pattern %q must not be empty or whitespace-only", pattern)
		}
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return scanRules{}, fmt.Errorf("rules: invalid pattern %q: %w", pattern, err)
		}
		rules.custom = append(rules.custom, compiled)
	}

	return rules, nil
}

func (rule *builtinRule) matches(path string, disabled []bool) bool {
	if disabled != nil && disabled[rule.slot] {
		return false
	}
	return rule.pattern == nil || rule.pattern.MatchString(path)
}

func (index *ruleIndex) matches(path string, disabled []bool) bool {
	if len(path) > 0 {
		candidates := index.byLastByte[path[len(path)-1]]
		hasDot := len(candidates) != 0 && strings.Contains(path, ".")
		for _, c := range candidates {
			if (!hasDot && c.rule.requiresDot) || !strings.HasSuffix(path, c.suffix) {
				continue
			}
			if c.rule.matches(path, disabled) {
				return true
			}
		}
	}
	for _, rule := range index.fallback {
		if rule.matches(path, disabled) {
			return true
		}
	}
	return false
}

func (rules scanRules) isScan(path string) bool {
	if builtinIndex.matches(path, rules.disabled) {
		return true
	}
	for _, pattern := range rules.custom {
		if pattern.MatchString(path) {
			return true
		}
	}

	return false
}
