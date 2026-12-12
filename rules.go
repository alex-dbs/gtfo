package gtfo

import (
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
)

const (
	envProfiles  = `([._-](local|dev(elopment)?|prod(uction)?|preprod|prd|stage|staging|test(ing)?|qa|uat|live|ci|docker|compose|server|aws|mail|openai|anthropic))*`
	backupSuffix = `([._-](bak|back|backup[0-9]*|copy|old|orig|save(\.[0-9]+)?|swp|tmp)|~)`
	configSuffix = `\.(json|ya?ml)`
)

var builtinScanRules = map[string]*regexp.Regexp{
	// Only .env dotfiles accept profile and backup suffixes.
	".env":             regexp.MustCompile(`\.env(` + configSuffix + `)?$|\.flaskenv$|/\.env` + envProfiles + `((\.php)?` + backupSuffix + `)?$`),
	".env.vault":       regexp.MustCompile(`\.env\.vault$`),
	"git-metadata":     regexp.MustCompile(`/\.git/(HEAD|config|index|logs/HEAD|packed-refs|COMMIT_EDITMSG)$`),
	"credential-files": regexp.MustCompile(`/\.(aws/credentials|ssh/id_(dsa|ecdsa|ed25519|rsa)|git-credentials|gitconfig|netrc|pgpass|htpasswd|s3cfg)` + backupSuffix + `?$`),
	"config-backup":    regexp.MustCompile(`/web\.config` + backupSuffix + `$`),
	"shell-files":      regexp.MustCompile(`/\.(bash_history|bashrc|profile|zsh_history|zshrc)$`),
	// Not backupSuffix: adds .txt, rejects ~, copy, and orig forms.
	"php-backups":       regexp.MustCompile(`/(index|database|settings|configuration|config\.inc)\.php[._-](bak|old|save|txt)$`),
	"cloud-credentials": regexp.MustCompile(`/(bedrock-credentials|(firebase-adminsdk|google-services|serviceAccountKey|secrets|[a-z0-9_-]*credentials)` + configSuffix + `)$`),
	"cloud-config":      regexp.MustCompile(`/(\.aws/config|s3\.(key|secret)|(aws-bedrock|amplify|serverless|sam-template)\.ya?ml|(aws|azure|vertex(-ai)?|google-ai|azure-openai|sendgrid|hubspot)` + configSuffix + `)$`),
	"agent-config":      regexp.MustCompile(`/(\.claude/settings|\.?mcp|opencode)` + configSuffix + `$`),
	"terraform":         regexp.MustCompile(`/(secrets\.tfvars|terraform\.(tfstate|tfvars))` + backupSuffix + `?$`),
	"spring-actuator":   regexp.MustCompile(`/actuator/(configprops|env|heapdump|mappings)$`),
	"svn-metadata":      regexp.MustCompile(`/\.svn/entries$`),
}

// builtinRule pairs a built-in pattern with whether every string it matches
// must contain a literal dot.
type builtinRule struct {
	id          string
	pattern     *regexp.Regexp
	requiresDot bool
}

// builtinRules is derived once at startup so isScan can skip dot-only rules
// for dotless paths without parsing regexes per request.
var builtinRules = func() []builtinRule {
	rules := make([]builtinRule, 0, len(builtinScanRules))
	for id, pattern := range builtinScanRules {
		parsed, err := syntax.Parse(pattern.String(), syntax.Perl)
		if err != nil {
			panic(fmt.Sprintf("gtfo: invalid built-in rule %q: %v", id, err))
		}
		rules = append(rules, builtinRule{id: id, pattern: pattern, requiresDot: requiresDot(parsed)})
	}
	return rules
}()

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
	patterns    []*regexp.Regexp
	dottedCount int // leading patterns are guaranteed to require a literal dot
}

func newScanRules(patterns, disabledBuiltins []string) (scanRules, error) {
	disabled := make(map[string]bool, len(disabledBuiltins))
	for _, id := range disabledBuiltins {
		if _, ok := builtinScanRules[id]; !ok {
			return scanRules{}, fmt.Errorf("disabledBuiltins: unknown built-in ID %q", id)
		}
		disabled[id] = true
	}

	rules := scanRules{patterns: make([]*regexp.Regexp, 0, len(builtinRules)+len(patterns))}
	for _, rule := range builtinRules {
		if !disabled[rule.id] && rule.requiresDot {
			rules.patterns = append(rules.patterns, rule.pattern)
		}
	}
	rules.dottedCount = len(rules.patterns)
	for _, rule := range builtinRules {
		if !disabled[rule.id] && !rule.requiresDot {
			rules.patterns = append(rules.patterns, rule.pattern)
		}
	}

	for _, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			return scanRules{}, fmt.Errorf("rules: pattern %q must not be empty or whitespace-only", pattern)
		}
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return scanRules{}, fmt.Errorf("rules: invalid pattern %q: %w", pattern, err)
		}
		rules.patterns = append(rules.patterns, compiled)
	}

	return rules, nil
}

func (rules scanRules) isScan(path string) bool {
	patterns := rules.patterns
	// The first group is guaranteed to match only paths with a dot; skip it
	// for dotless paths. Later built-ins and custom rules may match anything.
	if !strings.Contains(path, ".") {
		patterns = patterns[rules.dottedCount:]
	}
	for _, pattern := range patterns {
		if pattern.MatchString(path) {
			return true
		}
	}

	return false
}
