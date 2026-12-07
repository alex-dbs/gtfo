package gtfo

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	envProfiles  = `([._-](local|dev(elopment)?|prod(uction)?|preprod|prd|stage|staging|test(ing)?|qa|uat|live|ci|docker|compose|server|aws|mail|openai|anthropic))*`
	backupSuffix = `([._-](bak|back|backup[0-9]*|copy|old|orig|save(\.[0-9]+)?|swp|tmp)|~)`
)

var builtinScanRules = map[string]*regexp.Regexp{
	// Preserve plain *.env matches, but only extend dotfiles with known suffixes.
	".env":             regexp.MustCompile(`\.env$|/\.env` + envProfiles + `((\.php)?` + backupSuffix + `)?$`),
	".env.vault":       regexp.MustCompile(`\.env\.vault$`),
	"git-metadata":     regexp.MustCompile(`^/\.git/(HEAD|config|index|logs/HEAD|packed-refs|COMMIT_EDITMSG)$`),
	"credential-files": regexp.MustCompile(`^/(\.aws/credentials|\.ssh/id_(dsa|ecdsa|ed25519|rsa)|\.git-credentials|\.netrc|\.pgpass|\.htpasswd)` + backupSuffix + `?$`),
	"config-backup":    regexp.MustCompile(`^/web\.config` + backupSuffix + `$`),
}

type scanRules struct {
	patterns     []*regexp.Regexp
	builtinCount int
}

func newScanRules(patterns, disabledBuiltins []string) (scanRules, error) {
	disabled := make(map[string]bool, len(disabledBuiltins))
	for _, id := range disabledBuiltins {
		if _, ok := builtinScanRules[id]; !ok {
			return scanRules{}, fmt.Errorf("disabledBuiltins: unknown built-in ID %q", id)
		}
		disabled[id] = true
	}

	rules := scanRules{patterns: make([]*regexp.Regexp, 0, len(builtinScanRules)+len(patterns))}
	for id, pattern := range builtinScanRules {
		if !disabled[id] {
			rules.patterns = append(rules.patterns, pattern)
		}
	}
	rules.builtinCount = len(rules.patterns)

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
	// Only built-ins require one of these literals. Custom rules can match any path.
	if !strings.Contains(path, ".env") && !strings.HasPrefix(path, "/.") && !strings.HasPrefix(path, "/web.config") {
		patterns = patterns[rules.builtinCount:]
	}
	for _, pattern := range patterns {
		if pattern.MatchString(path) {
			return true
		}
	}

	return false
}
