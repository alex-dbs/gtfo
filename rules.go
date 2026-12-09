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
	"credential-files": regexp.MustCompile(`^/\.(aws/credentials|ssh/id_(dsa|ecdsa|ed25519|rsa)|git-credentials|gitconfig|netrc|pgpass|htpasswd|s3cfg)` + backupSuffix + `?$`),
	"config-backup":    regexp.MustCompile(`^/web\.config` + backupSuffix + `$`),
	"shell-files":      regexp.MustCompile(`^/\.(bash_history|bashrc|profile|zsh_history|zshrc)$`),
	// Not backupSuffix: adds .txt, rejects ~, copy, and orig forms.
	"php-backups":       regexp.MustCompile(`^/(index|database|settings|configuration|config\.inc)\.php[._-](bak|old|save|txt)$`),
	"cloud-credentials": regexp.MustCompile(`^/(config/secrets\.yml|(firebase-adminsdk|google-services|secrets|serviceAccountKey)\.json)$`),
	"terraform":         regexp.MustCompile(`^/(secrets\.tfvars|terraform\.(tfstate|tfvars))` + backupSuffix + `?$`),
	"spring-actuator":   regexp.MustCompile(`^/actuator/(configprops|env|heapdump|mappings)$`),
	"svn-metadata":      regexp.MustCompile(`^/\.svn/entries$`),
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
	// Every built-in but spring-actuator needs a dot in the path; custom rules can match anything.
	if !strings.Contains(path, ".") && !strings.HasPrefix(path, "/actuator/") {
		patterns = patterns[rules.builtinCount:]
	}
	for _, pattern := range patterns {
		if pattern.MatchString(path) {
			return true
		}
	}

	return false
}
