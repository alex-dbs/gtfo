package gtfo

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testHandler(t *testing.T, cfg *Config, name string, now func() time.Time, calls *atomic.Int32) http.Handler {
	t.Helper()
	h, err := New(context.Background(), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}), cfg, name)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mw := h.(*middleware)
	if now != nil {
		mw.storage = newTrackerWithLimit(now, trackerStateLimit)
	}
	// Give each test handler its own logger to isolate throttle state.
	loggerNow := now
	if loggerNow == nil {
		loggerNow = time.Now
	}
	mw.logger = newLogger(loggerNow)
	return h
}

func testRequest(h http.Handler, path, remote string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
	r.RemoteAddr = remote
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func requireStatus(t *testing.T, got, want int, label string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s status = %d, want %d", label, got, want)
	}
}

// captureLogs captures standard log output for one test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	writer, flags := log.Writer(), log.Flags()
	out := new(bytes.Buffer)
	log.SetOutput(out)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(writer)
		log.SetFlags(flags)
	})

	return out
}

func TestDefaultThresholdBlocksForFixed24Hours(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	var calls atomic.Int32
	h := testHandler(t, CreateConfig(), "default-expiry", func() time.Time { return now }, &calls)
	for i := 0; i < 4; i++ {
		if got := testRequest(h, "/prod.env", "192.0.2.1:1000", nil).Code; got != http.StatusNoContent {
			t.Fatalf("request %d status = %d", i+1, got)
		}
	}
	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.1:2000", nil).Code, http.StatusForbidden, "threshold request")
	now = now.Add(24*time.Hour - time.Nanosecond)
	requireStatus(t, testRequest(h, "/health", "192.0.2.1:3000", nil).Code, http.StatusForbidden, "status before expiry")
	now = now.Add(time.Nanosecond)
	requireStatus(t, testRequest(h, "/health", "192.0.2.1:4000", nil).Code, http.StatusNoContent, "status at expiry")
	if got := calls.Load(); got != 5 {
		t.Fatalf("next handler calls = %d, want 5", got)
	}
}

func TestScanSuffixesAndQueryMatching(t *testing.T) {
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 2, Window: "1m", BlockDuration: "1m"}, "suffixes", time.Now, &calls)
	requireStatus(t, testRequest(h, "/prod%2eenv?download=1", "192.0.2.2:1", nil).Code, http.StatusNoContent, "first matching request")
	for _, path := range []string{"/env", "/prod.envx", "/prod.ENV", "/prod.env.vaultx", "/prod.env/", "/prod.txt?next=.env"} {
		if got := testRequest(h, path, "192.0.2.2:1", nil).Code; got != http.StatusNoContent {
			t.Errorf("non-matching path %q status = %d", path, got)
		}
	}
	requireStatus(t, testRequest(h, "/prod.env.vault?x=.txt", "192.0.2.2:1", nil).Code, http.StatusForbidden, "second matching request")
	requireStatus(t, testRequest(h, "/.env", "192.0.2.3:1", nil).Code, http.StatusNoContent, "matching path on independent client")
	if calls.Load() != 8 {
		t.Fatalf("next handler calls = %d, want 8", calls.Load())
	}
}

func TestRulesMatchDecodedPathAndIgnoreQuery(t *testing.T) {
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	cfg.Rules = []string{`^/exports/[0-9]+/`}
	h := testHandler(t, cfg, "regex-rules", time.Now, &calls)

	requireStatus(t, testRequest(h, "/exports%2f123/reports/archive?download=1", "192.0.2.50:1", nil).Code, http.StatusForbidden, "decoded regex path beyond suffix")
	requireStatus(t, testRequest(h, "/exports/abc/report?next=/exports/123/", "192.0.2.51:1", nil).Code, http.StatusNoContent, "regex mismatch despite matching query")
	requireStatus(t, testRequest(h, "/app/exports/123/reports/archive", "192.0.2.57:1", nil).Code, http.StatusNoContent, "anchored custom rule does not match nested path")
	requireStatus(t, testRequest(h, "/prod.env?download=1", "192.0.2.52:1", nil).Code, http.StatusForbidden, "still-active builtin")
}

func TestConfigFileExtensions(t *testing.T) {
	rules, err := newScanRules(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		".env", "app/aws.env",
		"credentials", "app/credentials", "gcp_credentials", "cluster_credentials", "bedrock-credentials",
		"secrets", "serviceAccountKey", "firebase-adminsdk", "google-services",
		"gcp-sa", "google-key", "firebase-key", "gcp-key", "sa", "service-account", "apikeys",
		"aws", "azure", "vertex", "vertex-ai", "google-ai", "azure-openai", "sendgrid", "hubspot", "vercel",
		".claude/settings", ".mcp", "mcp", "opencode",
	} {
		for _, ext := range []string{".json", ".yml", ".yaml"} {
			path := "/" + name + ext
			if !rules.isScan(path) {
				t.Errorf("missed scan path %q", path)
			}
		}
	}
	for _, tt := range []struct {
		path string
		want bool
	}{
		{"/types/credentials.json", false},
		{"/app/types/credentials.json", false},
		{"/types/credentials.yaml", true},
		{"/types//credentials.json", true},
	} {
		if got := rules.isScan(tt.path); got != tt.want {
			t.Errorf("isScan(%q) = %t, want %t", tt.path, got, tt.want)
		}
	}
}

func TestDotlessRuleSelection(t *testing.T) {
	tests := []struct {
		disabled string
		custom   string
		path     string
		want     bool
	}{
		// Disabling a built-in drops both its dotted rules and its dotless paths.
		{"cloud-credentials", "", "/bedrock-credentials", false},
		{"cloud-credentials", "", "/secrets.json", false},
		{"cloud-credentials", "", "/actuator/env", true},
		{"cloud-credentials", "", "/actuator/heapdump", true},
		{"spring-actuator", "", "/actuator/env", false},
		{"spring-actuator", "", "/actuator/configprops", false},
		{"spring-actuator", "", "/bedrock-credentials", true},
		{"spring-actuator", "", "/secrets.json", true},
		// Custom dotless rules still match paths of disabled built-ins.
		{"cloud-credentials", `^/bedrock-credentials$`, "/bedrock-credentials", true},
		{"spring-actuator", `^/actuator/env$`, "/actuator/env", true},
		{"cloud-credentials", `^/custom-dotless$`, "/custom-dotless", true},
		// Near misses of enabled dotless built-ins stay unmatched.
		{"", "", "/bedrock-credentials/", false},
		{"", "", "/xbedrock-credentials", false},
		{"", "", "/Bedrock-credentials", false},
		{"", "", "/actuator", false},
		{"", "", "/actuator/", false},
		{"", "", "/actuator/envs", false},
		{"", "", "/Actuator/env", false},
		{"", "", "/actuator/env/x", false},
	}
	for _, tt := range tests {
		var disabled, custom []string
		if tt.disabled != "" {
			disabled = []string{tt.disabled}
		}
		if tt.custom != "" {
			custom = []string{tt.custom}
		}
		rules, err := newScanRules(custom, disabled)
		if err != nil {
			t.Fatal(err)
		}
		if got := rules.isScan(tt.path); got != tt.want {
			t.Errorf("disabled=%q custom=%q isScan(%q) = %t, want %t", tt.disabled, tt.custom, tt.path, got, tt.want)
		}
	}
}

func TestScanRulesMatchBuiltinRegexes(t *testing.T) {
	rules, err := newScanRules(nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	patterns := make([]*regexp.Regexp, 0, len(builtinScanRules))
	for _, pattern := range builtinScanRules {
		patterns = append(patterns, regexp.MustCompile(pattern))
	}

	paths := []string{
		"", ".", "/", "/x", "/x/",
		"/credentials.json", "/app/credentials.json", "/types/credentials.json",
		"/app/types/credentials.json", "/types/credentials.yaml", "/types//credentials.json",
		"/actuator/env", "/actuator/env/", "/actuator/environment",
		"/bedrock-credentials", "/bedrock-credentials/", "/x/bedrock-credentials-extra",
		"/.env", "/app/.env.json", "/app/.env_prod.php.backup12", "/app/.env_staging.save.3",
		"/app/.env.example", "/.env.production.local",
		"/a/b/c/.aws/credentials.backup12", "/a/b/c/.git/logs/HEAD",
		"//.git/HEAD", "/.git//HEAD", "///.ssh//id_rsa", "/.ssh/id_ed25519.bak",
		"/app/actuator/heapdump", "/app/actuator/heapdumpx",
		"/用户/目录/.mcp.json", "/用户/目录/actuator/env", "/用户/文件.envx",
		"/" + strings.Repeat("segment/", 128) + ".git/config",
		"/" + strings.Repeat("segment/", 128) + "actuator/env",
	}
	for _, path := range paths {
		want := false
		for _, pattern := range patterns {
			if pattern.MatchString(path) {
				want = true
				break
			}
		}
		if got := rules.isScan(path); got != want {
			t.Errorf("isScan(%q) = %t, direct builtin match = %t", path, got, want)
		}
	}
}

func TestRuleIndexMatchesRegexReference(t *testing.T) {
	for _, tc := range []struct {
		expr  string
		paths []string
	}{
		{`needle`, []string{"/x/needle/y", "/x/nedle/y"}},
		{`(foo)?(bar|baz)$`, []string{"foobar", "baz", "fooz"}},
		{`\A/api/(v1|v2)$`, []string{"/api/v1", "/api/v3", "/prefix/api/v1"}},
		{``, []string{"", "anything"}},
		{`report[0-9]{2}$`, []string{"report42", "xreport08", "report4", "report42x"}},
		{`(?i)secret$`, []string{"Secret", "xSECRET", "secretx"}},
		{`token.*end$`, []string{"token--end", "xtoken--end", "token", "token--endless"}},
		{`目录/秘密$`, []string{"/用户/目录/秘密", "/目录/秘密x", "/目录/秘"}},
		{`/file[0-2]$`, []string{"/file2", "/x/file1", "/file3"}},
		{`\x{FFFD}$`, []string{"/\xff", "/ok"}},
		// Negating the full Unicode range creates an empty class and exercises the empty-class guard.
		{`[^\x00-\x{10FFFF}]$`, []string{"", "/x"}},
	} {
		reference := regexp.MustCompile(tc.expr)
		index := indexRules(map[string]string{"example": tc.expr})
		for _, path := range tc.paths {
			if got, want := index.matches(path, nil), reference.MatchString(path); got != want {
				t.Errorf("index %q on %q = %t, regex = %t", tc.expr, path, got, want)
			}
		}
	}
}

func TestRequiresDot(t *testing.T) {
	tests := []struct {
		pattern string
		want    bool
	}{
		{`\.env`, true},
		{`\.`, true},
		{`.`, false},
		{`(a\.b|c\.d)`, true},
		{`(a\.b|cd)`, false},
		{`(\.b)?`, false},
		{`(\.b)*`, false},
		{`(\.b)+`, true},
		{`(\.b){0,2}`, false},
		{`(\.b){2}`, true},
		{`(\.)`, true},
		{`(\.)?`, false},
		// [.] folds to a literal dot; a multi-rune class does not.
		{`[.]`, true},
		{`[a-z]`, false},
		{`(foo|bar)\.json`, true},
	}
	for _, tt := range tests {
		re, err := syntax.Parse(tt.pattern, syntax.Perl)
		if err != nil {
			t.Fatalf("syntax.Parse(%q): %v", tt.pattern, err)
		}
		if got := requiresDot(re); got != tt.want {
			t.Errorf("requiresDot(%q) = %t, want %t", tt.pattern, got, tt.want)
		}
	}
}

func TestConservativeBuiltinBoundaries(t *testing.T) {
	tests := []struct {
		path string
		want int
	}{
		{"/aws.env.", http.StatusNoContent},
		{"/prod.env", http.StatusForbidden},
		{"/app/.env.production.local", http.StatusForbidden},
		{"/.env.php.bak", http.StatusForbidden},
		{"/.env_bak", http.StatusForbidden},
		{"/.env~", http.StatusForbidden},
		{"/.flaskenv", http.StatusForbidden},
		{"/gemini.env", http.StatusForbidden},
		{"/smtp.env", http.StatusForbidden},
		{"/aws.env.json", http.StatusForbidden},
		{"/.env.config", http.StatusForbidden},
		{"/.env.production", http.StatusForbidden},
		{"/docker-secrets.env", http.StatusForbidden},
		{"/.env.config.bak", http.StatusNoContent},
		{"/.env.vault", http.StatusForbidden},
		{"/.git/HEAD", http.StatusForbidden},
		{"/.git/config", http.StatusForbidden},
		{"/.git/index", http.StatusForbidden},
		{"/.git/logs/HEAD", http.StatusForbidden},
		{"/.git/packed-refs", http.StatusForbidden},
		{"/.git/COMMIT_EDITMSG", http.StatusForbidden},
		{"/.aws/credentials", http.StatusForbidden},
		{"/.ssh/id_rsa", http.StatusForbidden},
		{"/.ssh/id_dsa", http.StatusForbidden},
		{"/.ssh/id_ecdsa", http.StatusForbidden},
		{"/.ssh/id_ed25519", http.StatusForbidden},
		{"/.ssh/id_dsa.bak", http.StatusForbidden},
		{"/.git-credentials", http.StatusForbidden},
		{"/.netrc", http.StatusForbidden},
		{"/.pgpass", http.StatusForbidden},
		{"/.htpasswd", http.StatusForbidden},
		{"/.aws/credentials.bak", http.StatusForbidden},
		{"/~/.aws/cli/cache", http.StatusForbidden},
		{"/~/.aws/cli/cache/extra", http.StatusNoContent},
		{"/%2f%2eaws%2fcredentials", http.StatusForbidden},
		{"/web.config.bak", http.StatusForbidden},
		{"/web.config~", http.StatusForbidden},
		{"/.bash_history", http.StatusForbidden},
		{"/home/user/.bash_history", http.StatusForbidden},
		{"/home/user/.bash_history.old", http.StatusNoContent},
		{"/home/user/backup.bash_history", http.StatusNoContent},
		{"/home/user/.bash_history/", http.StatusNoContent},
		{"/home/user/notes.txt?next=/.bash_history", http.StatusNoContent},
		{"/.zsh_history", http.StatusForbidden},
		{"/.bashrc", http.StatusForbidden},
		{"/.zshrc", http.StatusForbidden},
		{"/.profile", http.StatusForbidden},
		{"/index.php.save", http.StatusForbidden},
		{"/index.php.old", http.StatusForbidden},
		{"/index.php.bak", http.StatusForbidden},
		{"/index.php.txt", http.StatusForbidden},
		{"/database.php.bak", http.StatusForbidden},
		{"/settings.php.bak", http.StatusForbidden},
		{"/config.inc.php.bak", http.StatusForbidden},
		{"/configuration.php.bak", http.StatusForbidden},
		{"/.s3cfg", http.StatusForbidden},
		{"/.gitconfig", http.StatusForbidden},
		{"/credentials.json", http.StatusForbidden},
		{"/gcp_credentials.json", http.StatusForbidden},
		{"/cluster_credentials.json", http.StatusForbidden},
		{"/bedrock-credentials", http.StatusForbidden},
		{"/app/bedrock-credentials", http.StatusForbidden},
		{"/bedrock-credentials.json", http.StatusForbidden},
		{"/bedrock/credentials", http.StatusForbidden},
		{"/bedrock/credentials.bak", http.StatusNoContent},
		{"/google-credentials.json", http.StatusForbidden},
		{"/gcp-sa.json", http.StatusForbidden},
		{"/app/gcp-sa.json", http.StatusForbidden},
		{"/google-key.json", http.StatusForbidden},
		{"/firebase-key.json", http.StatusForbidden},
		{"/gcp-key.json", http.StatusForbidden},
		{"/sa.json", http.StatusForbidden},
		{"/service-account.json", http.StatusForbidden},
		{"/apikeys.json", http.StatusForbidden},
		{"/apikeys.jsonc", http.StatusNoContent},
		{"/secrets.txt", http.StatusForbidden},
		{"/secrets.txt.bak", http.StatusNoContent},
		{"/secrets.yml", http.StatusForbidden},
		{"/secrets.yaml", http.StatusForbidden},
		{"/serviceAccountKey.json", http.StatusForbidden},
		{"/firebase-adminsdk.json", http.StatusForbidden},
		{"/google-services.json", http.StatusForbidden},
		{"/secrets.json", http.StatusForbidden},
		{"/s3.key", http.StatusForbidden},
		{"/s3.secret", http.StatusForbidden},
		{"/.aws/config", http.StatusForbidden},
		{"/aws.json", http.StatusForbidden},
		{"/azure.yaml", http.StatusForbidden},
		{"/aws-bedrock.yml", http.StatusForbidden},
		{"/amplify.yaml", http.StatusForbidden},
		{"/serverless.yaml", http.StatusForbidden},
		{"/sam-template.yaml", http.StatusForbidden},
		{"/google-ai.json", http.StatusForbidden},
		{"/vertex.json", http.StatusForbidden},
		{"/vertex-ai.json", http.StatusForbidden},
		{"/azure-openai.json", http.StatusForbidden},
		{"/sendgrid.json", http.StatusForbidden},
		{"/hubspot.yml", http.StatusForbidden},
		{"/vercel.json", http.StatusForbidden},
		{"/vercel.json.bak", http.StatusNoContent},
		{"/.azure-pipelines.yml", http.StatusForbidden},
		{"/.azure-pipelines.yml.bak", http.StatusNoContent},
		{"/.mcp.json", http.StatusForbidden},
		{"/mcp.json", http.StatusForbidden},
		{"/opencode.json", http.StatusForbidden},
		{"/.claude/settings.json", http.StatusForbidden},
		{"/terraform.tfstate", http.StatusForbidden},
		{"/terraform.tfstate.backup", http.StatusForbidden},
		{"/secrets.tfvars", http.StatusForbidden},
		{"/terraform.tfvars", http.StatusForbidden},
		{"/actuator/env", http.StatusForbidden},
		{"/actuator/configprops", http.StatusForbidden},
		{"/actuator/mappings", http.StatusForbidden},
		{"/actuator/heapdump", http.StatusForbidden},
		{"/app/actuator/env", http.StatusForbidden},
		{"/.svn/entries", http.StatusForbidden},
		{"/.env.example", http.StatusNoContent},
		{"/.env.sample", http.StatusNoContent},
		{"/.env.template", http.StatusNoContent},
		{"/.env.js", http.StatusNoContent},
		{"/.env.php", http.StatusNoContent},
		{"/app/gemini.env.bak", http.StatusNoContent},
		{"/assets/app.js", http.StatusNoContent},
		{"/config/database.yml", http.StatusNoContent},
		{"/.git/objects/ab/cdef", http.StatusNoContent},
		{"/.git", http.StatusNoContent},
		{"/app/.git/HEAD", http.StatusForbidden},
		{"/app/.aws/credentials", http.StatusForbidden},
		{"/app/.netrc", http.StatusForbidden},
		{"/.ssh/id_rsa.pub", http.StatusNoContent},
		{"/app/aws.json", http.StatusForbidden},
		{"/app/amplify.yaml", http.StatusForbidden},
		{"/aws.json.bak", http.StatusNoContent},
		{"/opencode.jsonc", http.StatusNoContent},
		{"/mcp_servers.json", http.StatusNoContent},
		{"/app/.mcp.json", http.StatusForbidden},
		{"/app/.claude/settings.json", http.StatusForbidden},
		{"/wp-config.php", http.StatusNoContent},
		{"/wp-config.php.bak", http.StatusNoContent},
		{"/web.config", http.StatusNoContent},
		{"/wp-config.php.txt", http.StatusNoContent},
		{"/web.config.txt", http.StatusNoContent},
		{"/.env/", http.StatusNoContent},
		{"/app/.bashrc", http.StatusForbidden},
		{"/.bash_profile", http.StatusNoContent},
		{"/index.php", http.StatusNoContent},
		{"/app/index.php.bak", http.StatusForbidden},
		{"/index.php.bak.txt", http.StatusNoContent},
		{"/app/.s3cfg", http.StatusForbidden},
		{"/api/serviceAccountKey.json", http.StatusForbidden},
		{"/app/gcp_credentials.json", http.StatusForbidden},
		{"/config/secrets.json", http.StatusForbidden},
		{"/app/terraform.tfstate.backup", http.StatusForbidden},
		{"/actuator/health", http.StatusNoContent},
		{"/actuator/env/", http.StatusNoContent},
		{"/app/.svn/entries", http.StatusForbidden},
	}
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	h := testHandler(t, cfg, "builtin-boundaries", time.Now, &calls)

	for i, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			got := testRequest(h, tc.path, fmt.Sprintf("192.0.2.%d:1", i+1), nil).Code
			requireStatus(t, got, tc.want, tc.path)
		})
	}
}

func TestEachBuiltinCanBeDisabledIndependently(t *testing.T) {
	tests := []struct {
		id, path, otherPath string
	}{
		{".env", "/app/.env.production.local", "/.env.vault"},
		{".env.vault", "/prod.env.vault", "/prod.env"},
		{"git-metadata", "/.git/HEAD", "/prod.env"},
		{"credential-files", "/.aws/credentials", "/prod.env"},
		{"config-backup", "/web.config.bak", "/prod.env"},
		{"shell-files", "/home/user/.bash_history", "/prod.env"},
		{"php-backups", "/index.php.bak", "/prod.env"},
		{"cloud-credentials", "/secrets.json", "/prod.env"},
		{"cloud-config", "/aws.json", "/prod.env"},
		{"agent-config", "/mcp.json", "/prod.env"},
		{"terraform", "/terraform.tfstate", "/prod.env"},
		{"spring-actuator", "/actuator/env", "/prod.env"},
		{"svn-metadata", "/.svn/entries", "/prod.env"},
	}
	for i, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			cfg := CreateConfig()
			cfg.Threshold = 1
			cfg.DisabledBuiltins = []string{tc.id}
			h := testHandler(t, cfg, "disable-"+tc.id, time.Now, &atomic.Int32{})
			requireStatus(t, testRequest(h, tc.path, fmt.Sprintf("192.0.2.%d:1", i+100), nil).Code, http.StatusNoContent, "disabled "+tc.id)
			requireStatus(t, testRequest(h, tc.otherPath, fmt.Sprintf("192.0.2.%d:1", i+110), nil).Code, http.StatusForbidden, "independent builtin")
		})
	}
}

func TestDisabledBuiltinsAreIndependent(t *testing.T) {
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	cfg.DisabledBuiltins = []string{".env"}
	h := testHandler(t, cfg, "disabled-env", time.Now, &calls)

	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.53:1", nil).Code, http.StatusNoContent, "disabled .env")
	requireStatus(t, testRequest(h, "/prod.env.vault", "192.0.2.54:1", nil).Code, http.StatusForbidden, "active .env.vault")
}

func TestDisabledBuiltinDoesNotDisableMatchingRule(t *testing.T) {
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	cfg.Rules = []string{`\.env$`}
	cfg.DisabledBuiltins = []string{".env"}
	h := testHandler(t, cfg, "disabled-builtin-rule", time.Now, &calls)

	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.55:1", nil).Code, http.StatusForbidden, "custom rule still matches")
}

func TestDisablingAllBuiltinsDoesNotChangeDefaultMiddleware(t *testing.T) {
	var disabledCalls, defaultCalls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	cfg.DisabledBuiltins = []string{".env", ".env.vault", "git-metadata", "credential-files", "config-backup", "shell-files", "php-backups", "cloud-credentials", "cloud-config", "agent-config", "terraform", "spring-actuator", "svn-metadata"}
	disabled := testHandler(t, cfg, "disabled-builtins", time.Now, &disabledCalls)

	baselineConfig := CreateConfig()
	baselineConfig.Threshold = 1
	baseline := testHandler(t, baselineConfig, "default-builtins", time.Now, &defaultCalls)

	requireStatus(t, testRequest(disabled, "/prod.env", "192.0.2.56:1", nil).Code, http.StatusNoContent, "disabled .env")
	requireStatus(t, testRequest(disabled, "/prod.env.vault", "192.0.2.57:1", nil).Code, http.StatusNoContent, "disabled .env.vault")
	requireStatus(t, testRequest(disabled, "/.git/HEAD", "192.0.2.60:1", nil).Code, http.StatusNoContent, "disabled git-metadata")
	requireStatus(t, testRequest(disabled, "/.aws/credentials", "192.0.2.61:1", nil).Code, http.StatusNoContent, "disabled credential-files")
	requireStatus(t, testRequest(disabled, "/web.config.bak", "192.0.2.62:1", nil).Code, http.StatusNoContent, "disabled config-backup")
	requireStatus(t, testRequest(disabled, "/.bashrc", "192.0.2.70:1", nil).Code, http.StatusNoContent, "disabled shell-files")
	requireStatus(t, testRequest(disabled, "/index.php.bak", "192.0.2.71:1", nil).Code, http.StatusNoContent, "disabled php-backups")
	requireStatus(t, testRequest(disabled, "/secrets.json", "192.0.2.72:1", nil).Code, http.StatusNoContent, "disabled cloud-credentials")
	requireStatus(t, testRequest(disabled, "/aws.json", "192.0.2.82:1", nil).Code, http.StatusNoContent, "disabled cloud-config")
	requireStatus(t, testRequest(disabled, "/mcp.json", "192.0.2.83:1", nil).Code, http.StatusNoContent, "disabled agent-config")
	requireStatus(t, testRequest(disabled, "/terraform.tfstate", "192.0.2.73:1", nil).Code, http.StatusNoContent, "disabled terraform")
	requireStatus(t, testRequest(disabled, "/actuator/env", "192.0.2.74:1", nil).Code, http.StatusNoContent, "disabled spring-actuator")
	requireStatus(t, testRequest(disabled, "/.svn/entries", "192.0.2.75:1", nil).Code, http.StatusNoContent, "disabled svn-metadata")
	requireStatus(t, testRequest(baseline, "/prod.env", "192.0.2.58:1", nil).Code, http.StatusForbidden, "default .env")
	requireStatus(t, testRequest(baseline, "/prod.env.vault", "192.0.2.59:1", nil).Code, http.StatusForbidden, "default .env.vault")
	requireStatus(t, testRequest(baseline, "/.git/HEAD", "192.0.2.63:1", nil).Code, http.StatusForbidden, "default git-metadata")
	requireStatus(t, testRequest(baseline, "/.aws/credentials", "192.0.2.64:1", nil).Code, http.StatusForbidden, "default credential-files")
	requireStatus(t, testRequest(baseline, "/web.config.bak", "192.0.2.65:1", nil).Code, http.StatusForbidden, "default config-backup")
	requireStatus(t, testRequest(baseline, "/.bashrc", "192.0.2.76:1", nil).Code, http.StatusForbidden, "default shell-files")
	requireStatus(t, testRequest(baseline, "/index.php.bak", "192.0.2.77:1", nil).Code, http.StatusForbidden, "default php-backups")
	requireStatus(t, testRequest(baseline, "/secrets.json", "192.0.2.78:1", nil).Code, http.StatusForbidden, "default cloud-credentials")
	requireStatus(t, testRequest(baseline, "/aws.json", "192.0.2.84:1", nil).Code, http.StatusForbidden, "default cloud-config")
	requireStatus(t, testRequest(baseline, "/mcp.json", "192.0.2.85:1", nil).Code, http.StatusForbidden, "default agent-config")
	requireStatus(t, testRequest(baseline, "/terraform.tfstate", "192.0.2.79:1", nil).Code, http.StatusForbidden, "default terraform")
	requireStatus(t, testRequest(baseline, "/actuator/env", "192.0.2.80:1", nil).Code, http.StatusForbidden, "default spring-actuator")
	requireStatus(t, testRequest(baseline, "/.svn/entries", "192.0.2.81:1", nil).Code, http.StatusForbidden, "default svn-metadata")
	if got := disabledCalls.Load(); got != 13 {
		t.Fatalf("disabled middleware handler calls = %d, want 13", got)
	}
	if got := defaultCalls.Load(); got != 0 {
		t.Fatalf("default middleware handler calls = %d, want 0", got)
	}
}

func TestOverlappingBuiltinAndRuleCountOnce(t *testing.T) {
	var calls atomic.Int32
	cfg := &Config{
		Threshold:     2,
		Window:        "1m",
		BlockDuration: "1m",
		Rules:         []string{`\.env$`},
	}
	h := testHandler(t, cfg, "overlapping-rules", time.Now, &calls)

	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.54:1", nil).Code, http.StatusNoContent, "first overlapping match")
	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.54:1", nil).Code, http.StatusForbidden, "second overlapping match")
}

func TestInvalidRuleConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*Config)
	}{
		{"blank rule", func(cfg *Config) { cfg.Rules = []string{""} }},
		{"whitespace rule", func(cfg *Config) { cfg.Rules = []string{" \t "} }},
		{"malformed rule", func(cfg *Config) { cfg.Rules = []string{"["} }},
		{"unknown builtin", func(cfg *Config) { cfg.DisabledBuiltins = []string{".secret"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := CreateConfig()
			tc.configure(cfg)
			if _, err := New(context.Background(), http.NotFoundHandler(), cfg, "invalid-rule"); err == nil {
				t.Errorf("New accepted invalid rule configuration: %+v", cfg)
			}
		})
	}
}

func TestIgnoredIPsAndCIDRsSkipChecks(t *testing.T) {
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	cfg.IgnoredIPs = []string{"192.0.2.10", "2001:db8::1", "::ffff:192.0.2.12"}
	cfg.IgnoredCIDRs = []string{"198.51.100.5/24", "2001:db8:1::/48", "::ffff:203.0.113.7/120"}
	h := testHandler(t, cfg, "ignored-clients", time.Now, &calls)

	ignored := []string{
		"192.0.2.10:1",
		"[::ffff:192.0.2.10]:1",
		"192.0.2.12:1",
		"198.51.100.0:1",
		"198.51.100.255:1",
		"[::ffff:198.51.100.77]:1",
		"203.0.113.0:1",
		"203.0.113.255:1",
		"[::ffff:203.0.113.77]:1",
		"[2001:db8::1]:1",
		"[2001:db8:1::9]:1",
	}
	for _, remote := range ignored {
		for range 3 {
			requireStatus(t, testRequest(h, "/prod.env", remote, nil).Code, http.StatusNoContent, "ignored scan from "+remote)
		}
	}
	if got := calls.Load(); got != int32(len(ignored)*3) {
		t.Fatalf("next handler calls = %d, want %d", got, len(ignored)*3)
	}
	for _, remote := range []string{
		"192.0.2.11:1",
		"198.51.99.255:1",
		"198.51.101.0:1",
		"203.0.112.255:1",
		"203.0.114.0:1",
		"[2001:db8::2]:1",
		"[2001:db8:2::1]:1",
	} {
		requireStatus(t, testRequest(h, "/prod.env", remote, nil).Code, http.StatusForbidden, "non-ignored client "+remote)
	}
}

func TestIgnoredMappedCIDRWidths(t *testing.T) {
	for _, tc := range []struct {
		cidr, ignored, other string
	}{
		{"::ffff:192.0.2.1/96", "203.0.113.255", "2001:db8::1"},
		{"::ffff:192.0.2.1/128", "192.0.2.1", "192.0.2.2"},
	} {
		t.Run(tc.cidr, func(t *testing.T) {
			cfg := CreateConfig()
			cfg.Threshold = 1
			cfg.IgnoredCIDRs = []string{tc.cidr}
			h := testHandler(t, cfg, "mapped-cidr", time.Now, &atomic.Int32{})
			requireStatus(t, testRequest(h, "/.env", tc.ignored, nil).Code, http.StatusNoContent, "ignored client")
			requireStatus(t, testRequest(h, "/.env", "::ffff:"+tc.ignored, nil).Code, http.StatusNoContent, "ignored mapped client")
			requireStatus(t, testRequest(h, "/.env", tc.other, nil).Code, http.StatusForbidden, "client outside CIDR")
		})
	}
}

func TestIgnoredMappedCIDRBelow96IsSkipped(t *testing.T) {
	for _, tc := range []struct {
		cidr, wouldBeClient string
	}{
		{"::ffff:192.0.2.1/0", "192.0.2.1"},
		{"::ffff:203.0.113.1/64", "203.0.113.1"},
		{"::ffff:192.0.2.1/95", "192.0.2.1"},
	} {
		t.Run(tc.cidr, func(t *testing.T) {
			writer, flags := log.Writer(), log.Flags()
			var out bytes.Buffer
			log.SetOutput(&out)
			log.SetFlags(0)
			defer func() {
				log.SetOutput(writer)
				log.SetFlags(flags)
			}()

			cfg := CreateConfig()
			cfg.Threshold = 1
			cfg.IgnoredCIDRs = []string{"198.51.100.0/24", tc.cidr, "2001:db8:1::/48"}
			h := testHandler(t, cfg, "mapped-cidr-skip-"+tc.cidr, time.Now, &atomic.Int32{})

			logs := out.String()
			if !strings.Contains(logs, "WARN ignoredCIDRs") || !strings.Contains(logs, tc.cidr) {
				t.Fatalf("log output = %q, want a warning that names %q", logs, tc.cidr)
			}

			requireStatus(t, testRequest(h, "/.env", "198.51.100.5:1", nil).Code, http.StatusNoContent, "CIDR before skipped entry")
			requireStatus(t, testRequest(h, "/.env", "[2001:db8:1::5]:1", nil).Code, http.StatusNoContent, "CIDR after skipped entry")
			requireStatus(t, testRequest(h, "/.env", tc.wouldBeClient+":1", nil).Code, http.StatusForbidden, "client in skipped mapped range")
		})
	}
}

func TestIgnoredIPv6Zones(t *testing.T) {
	t.Run("remote address", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.Threshold = 1
		cfg.IgnoredIPs = []string{"fe80::1%en0"}
		cfg.IgnoredCIDRs = []string{"2001:db8:2::/48"}
		h := testHandler(t, cfg, "ignored-zones-remote", time.Now, &atomic.Int32{})

		for range 3 {
			requireStatus(t, testRequest(h, "/prod.env", "[fe80::1%en0]:1234", nil).Code, http.StatusNoContent, "zoned client repeat scan")
		}
		requireStatus(t, testRequest(h, "/prod.env", "[fe80::1%en1]:1234", nil).Code, http.StatusForbidden, "same address with another zone")
		requireStatus(t, testRequest(h, "/prod.env", "[fe80::1]:1234", nil).Code, http.StatusForbidden, "same address with no zone")
		requireStatus(t, testRequest(h, "/prod.env", "[fe80::2%en0]:1234", nil).Code, http.StatusForbidden, "other address with the same zone")
		requireStatus(t, testRequest(h, "/prod.env", "[2001:db8:2::5%en0]:1234", nil).Code, http.StatusNoContent, "zoned client in CIDR")
		requireStatus(t, testRequest(h, "/prod.env", "[2001:db8:2::6]:1234", nil).Code, http.StatusNoContent, "unzoned client in CIDR")
	})

	t.Run("configured header", func(t *testing.T) {
		cfg := CreateConfig()
		cfg.Threshold = 1
		cfg.IPHeader = "X-Real-IP"
		cfg.IgnoredIPs = []string{"fe80::1%en0"}
		cfg.IgnoredCIDRs = []string{"2001:db8:2::/48"}
		h := testHandler(t, cfg, "ignored-zones-header", time.Now, &atomic.Int32{})

		headers := map[string]string{"X-Real-IP": "fe80::1%en0"}
		for range 2 {
			requireStatus(t, testRequest(h, "/prod.env", "192.0.2.40:1", headers).Code, http.StatusNoContent, "zoned header client repeat scan")
		}
		headers = map[string]string{"X-Real-IP": "fe80::1%en1"}
		requireStatus(t, testRequest(h, "/prod.env", "192.0.2.41:1", headers).Code, http.StatusForbidden, "header client with another zone")
		headers = map[string]string{"X-Real-IP": "fe80::1"}
		requireStatus(t, testRequest(h, "/prod.env", "192.0.2.42:1", headers).Code, http.StatusForbidden, "header client with no zone")
		headers = map[string]string{"X-Real-IP": "2001:db8:2::9%en0"}
		requireStatus(t, testRequest(h, "/prod.env", "192.0.2.43:1", headers).Code, http.StatusNoContent, "zoned header client in CIDR")
	})
}

func TestIgnoredIPBypassesExistingBlock(t *testing.T) {
	var calls atomic.Int32
	oldTracker := sharedTracker
	sharedTracker = newTracker()
	defer func() { sharedTracker = oldTracker }()

	blocking := testHandler(t, &Config{Threshold: 1, Window: "1m", BlockDuration: "1m"}, "ignore-bypass", nil, &calls)
	requireStatus(t, testRequest(blocking, "/prod.env", "192.0.2.20:1", nil).Code, http.StatusForbidden, "block setup")

	cfg := &Config{Threshold: 1, Window: "1m", BlockDuration: "1m", IgnoredIPs: []string{"192.0.2.20"}}
	ignoring := testHandler(t, cfg, "ignore-bypass", nil, &calls)
	requireStatus(t, testRequest(ignoring, "/prod.env", "192.0.2.20:1", nil).Code, http.StatusNoContent, "ignored client with an existing block")
	requireStatus(t, testRequest(ignoring, "/health", "192.0.2.20:1", nil).Code, http.StatusNoContent, "ignored client on a benign path")
}

func TestIgnoredCIDRUsesResolvedClientIP(t *testing.T) {
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 1
	cfg.IPHeader = "X-Real-IP"
	cfg.IgnoredCIDRs = []string{"10.0.0.0/8"}
	h := testHandler(t, cfg, "ignored-header", time.Now, &calls)

	headers := map[string]string{"X-Real-IP": "10.1.2.3"}
	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.30:1", headers).Code, http.StatusNoContent, "ignored header client")
	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.30:2", headers).Code, http.StatusNoContent, "ignored header client second scan")
	requireStatus(t, testRequest(h, "/prod.env", "192.0.2.30:3", map[string]string{"X-Real-IP": "203.0.113.5"}).Code, http.StatusForbidden, "non-ignored header client")
}

func TestInvalidIgnoreConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*Config)
	}{
		{"invalid IP", func(cfg *Config) { cfg.IgnoredIPs = []string{"192.0.2.999"} }},
		{"CIDR in ignoredIPs", func(cfg *Config) { cfg.IgnoredIPs = []string{"192.0.2.0/24"} }},
		{"blank IP", func(cfg *Config) { cfg.IgnoredIPs = []string{" \t "} }},
		{"invalid CIDR", func(cfg *Config) { cfg.IgnoredCIDRs = []string{"192.0.2.0/33"} }},
		{"address in ignoredCIDRs", func(cfg *Config) { cfg.IgnoredCIDRs = []string{"192.0.2.1"} }},
		{"blank CIDR", func(cfg *Config) { cfg.IgnoredCIDRs = []string{""} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := CreateConfig()
			tc.configure(cfg)
			if _, err := New(context.Background(), http.NotFoundHandler(), cfg, "invalid-ignore"); err == nil {
				t.Errorf("New accepted invalid ignore configuration: %+v", cfg)
			}
		})
	}
}

func TestRollingWindowBoundaryRetainsLaterEvents(t *testing.T) {
	now := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	var calls atomic.Int32
	cfg := CreateConfig()
	cfg.Threshold = 3
	h := testHandler(t, cfg, "rolling", func() time.Time { return now }, &calls)
	request := func() int { return testRequest(h, "/x.env", "192.0.2.4:1", nil).Code }
	requireStatus(t, request(), http.StatusNoContent, "first event")
	now = now.Add(2 * time.Second)
	requireStatus(t, request(), http.StatusNoContent, "second event")
	now = now.Add(time.Hour - 2*time.Second)
	requireStatus(t, request(), http.StatusNoContent, "event at exact window boundary")
	now = now.Add(time.Second)
	requireStatus(t, request(), http.StatusForbidden, "threshold request")
}

func TestClientsAndNamedRoutersShareExpectedState(t *testing.T) {
	cfg := &Config{Threshold: 2, Window: "1m", BlockDuration: "1m"}
	var calls atomic.Int32
	oldTracker := sharedTracker
	sharedTracker = newTracker()
	defer func() { sharedTracker = oldTracker }()
	first := testHandler(t, cfg, "shared-name", nil, &calls)
	second := testHandler(t, cfg, "shared-name", nil, &calls)
	separate := testHandler(t, cfg, "another-name", nil, &calls)
	requireStatus(t, testRequest(first, "/x.env", "192.0.2.10:1", nil).Code, http.StatusNoContent, "first client request")
	requireStatus(t, testRequest(first, "/x.env", "192.0.2.11:1", nil).Code, http.StatusNoContent, "independent client request")
	requireStatus(t, testRequest(second, "/x.env", "192.0.2.10:2", nil).Code, http.StatusForbidden, "same-name router request")
	requireStatus(t, testRequest(second, "/health", "192.0.2.11:2", nil).Code, http.StatusNoContent, "other client request")
	requireStatus(t, testRequest(separate, "/health", "192.0.2.10:3", nil).Code, http.StatusNoContent, "separately named middleware request")
}

func TestClientIPFallbackOrder(t *testing.T) {
	tests := []struct {
		name        string
		ipHeader    string
		headers     map[string]string
		remote      string
		retryRemote string
		blocked     string
		free        []string
	}{
		{
			name:     "custom header wins",
			ipHeader: "X-Real-IP",
			headers: map[string]string{
				"X-Real-IP":       "198.51.100.1",
				"X-Forwarded-For": "198.51.100.2",
			},
			remote:  "192.0.2.1:1000",
			blocked: "198.51.100.1",
			free:    []string{"198.51.100.2", "192.0.2.1"},
		},
		{
			name:    "unset custom header uses XFF leftmost",
			headers: map[string]string{"X-Forwarded-For": " 198.51.100.3 , 198.51.100.4 "},
			remote:  "192.0.2.2:1000",
			blocked: "198.51.100.3",
			free:    []string{"198.51.100.4", "192.0.2.2"},
		},
		{
			name:     "absent custom header uses XFF",
			ipHeader: "X-Real-IP",
			headers:  map[string]string{"X-Forwarded-For": "198.51.100.5, 198.51.100.6"},
			remote:   "192.0.2.3:1000",
			blocked:  "198.51.100.5",
			free:     []string{"198.51.100.6", "192.0.2.3"},
		},
		{
			name:     "blank custom header uses XFF",
			ipHeader: "X-Real-IP",
			headers: map[string]string{
				"X-Real-IP":       "  ",
				"X-Forwarded-For": "198.51.100.7, 198.51.100.8",
			},
			remote:  "192.0.2.4:1000",
			blocked: "198.51.100.7",
			free:    []string{"198.51.100.8", "192.0.2.4"},
		},
		{
			name:     "invalid custom header uses XFF",
			ipHeader: "X-Real-IP",
			headers: map[string]string{
				"X-Real-IP":       "not-an-ip",
				"X-Forwarded-For": "198.51.100.9, 198.51.100.10",
			},
			remote:  "192.0.2.5:1000",
			blocked: "198.51.100.9",
			free:    []string{"198.51.100.10", "192.0.2.5"},
		},
		{
			name:    "default XFF uses leftmost",
			headers: map[string]string{"X-Forwarded-For": " 198.51.100.11 , 198.51.100.12 "},
			remote:  "192.0.2.6:1000",
			blocked: "198.51.100.11",
			free:    []string{"198.51.100.12", "192.0.2.6"},
		},
		{
			name:     "lowercase XFF uses leftmost",
			ipHeader: "x-forwarded-for",
			headers:  map[string]string{"X-Forwarded-For": " 198.51.100.13 , 198.51.100.14 "},
			remote:   "192.0.2.7:1000",
			blocked:  "198.51.100.13",
			free:     []string{"198.51.100.14", "192.0.2.7"},
		},
		{
			name:     "mixed-case XFF uses leftmost",
			ipHeader: "X-FoRwArDeD-FoR",
			headers:  map[string]string{"X-Forwarded-For": " 198.51.100.15 , 198.51.100.16 "},
			remote:   "192.0.2.8:1000",
			blocked:  "198.51.100.15",
			free:     []string{"198.51.100.16", "192.0.2.8"},
		},
		{
			name:     "empty XFF uses peer",
			ipHeader: "X-Forwarded-For",
			headers:  map[string]string{"X-Forwarded-For": "  "},
			remote:   "192.0.2.9:1000",
			blocked:  "192.0.2.9",
			free:     []string{"198.51.100.17"},
		},
		{
			name:     "malformed XFF uses peer",
			ipHeader: "X-Forwarded-For",
			headers:  map[string]string{"X-Forwarded-For": "not-an-ip, 198.51.100.18"},
			remote:   "192.0.2.10:1000",
			blocked:  "192.0.2.10",
			free:     []string{"198.51.100.18"},
		},
		{
			name:        "IPv6 peer ports do not change the client",
			remote:      "[2001:db8::1]:1000",
			retryRemote: "[2001:db8::1]:2000",
			blocked:     "2001:db8::1",
			free:        []string{"2001:db8::2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			cfg := &Config{Threshold: 2, Window: "1m", BlockDuration: "1m", IPHeader: tt.ipHeader}
			h := testHandler(t, cfg, "client-ip", time.Now, &calls)
			retryRemote := tt.retryRemote
			if retryRemote == "" {
				retryRemote = tt.remote
			}
			requireStatus(t, testRequest(h, "/x.env", tt.remote, tt.headers).Code, http.StatusNoContent, "first scan")
			requireStatus(t, testRequest(h, "/x.env", retryRemote, tt.headers).Code, http.StatusForbidden, "second scan")
			requireStatus(t, testRequest(h, "/health", tt.blocked, nil).Code, http.StatusForbidden, "blocked client "+tt.blocked)
			for _, ip := range tt.free {
				requireStatus(t, testRequest(h, "/health", ip, nil).Code, http.StatusNoContent, "free client "+ip)
			}
		})
	}
}

func TestPositiveNonDefaultConfigurationAndValidation(t *testing.T) {
	cfg := &Config{Threshold: 2, Window: "7s", BlockDuration: "3m"}
	var calls atomic.Int32
	now := time.Now()
	h := testHandler(t, cfg, "non-default", func() time.Time { return now }, &calls)
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusNoContent, "first scan")
	now = now.Add(7 * time.Second)
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusNoContent, "first scan after the configured window")
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusForbidden, "configured threshold request")
	now = now.Add(3*time.Minute - time.Nanosecond)
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.30:1", nil).Code, http.StatusForbidden, "request before configured ban expiry")
	now = now.Add(time.Nanosecond)
	requireStatus(t, testRequest(h, "/health", "192.0.2.30:1", nil).Code, http.StatusNoContent, "status at configured ban expiry")
	for _, bad := range []*Config{
		{Threshold: 0, Window: "1s", BlockDuration: "1s"},
		{Threshold: -1, Window: "1s", BlockDuration: "1s"},
		{Threshold: 1, Window: "0s", BlockDuration: "1s"},
		{Threshold: 1, Window: "bad", BlockDuration: "1s"},
		{Threshold: 1, Window: "1s", BlockDuration: "-1s"},
		{Threshold: 1, Window: "1s", BlockDuration: "bad"},
		{Threshold: 1, Window: "1s", BlockDuration: "1s", StatusCode: 399},
		{Threshold: 1, Window: "1s", BlockDuration: "1s", StatusCode: 600},
	} {
		if _, err := New(context.Background(), http.NotFoundHandler(), bad, "invalid"); err == nil {
			t.Errorf("New accepted invalid configuration: %+v", bad)
		}
	}
}

func TestConfiguredStatusCode(t *testing.T) {
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 1, Window: "1m", BlockDuration: "1m", StatusCode: http.StatusTooManyRequests},
		"custom-status", time.Now, &calls)

	w := testRequest(h, "/.env", "192.0.2.71:1", nil)
	requireStatus(t, w.Code, http.StatusTooManyRequests, "configured block")
	if got := w.Body.String(); got != "Too Many Requests\n" {
		t.Fatalf("body = %q, want %q", got, "Too Many Requests\n")
	}
	requireStatus(t, testRequest(h, "/health", "192.0.2.71:2", nil).Code, http.StatusTooManyRequests, "active block")
}

func TestConcurrentBurstBlocksAfterThreshold(t *testing.T) {
	const threshold, burst = 8, 32
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: threshold, Window: "1m", BlockDuration: "1m"}, "burst", time.Now, &calls)
	start := make(chan struct{})
	statuses := make(chan int, burst)
	for i := 0; i < burst; i++ {
		go func() {
			<-start
			statuses <- testRequest(h, "/x.env", "192.0.2.40:1", nil).Code
		}()
	}
	close(start)
	blocked := 0
	for i := 0; i < burst; i++ {
		status := <-statuses
		if status == http.StatusForbidden {
			blocked++
		} else if status != http.StatusNoContent {
			t.Errorf("unexpected status %d", status)
		}
	}
	if want := burst - (threshold - 1); blocked != want {
		t.Fatalf("blocked requests = %d, want %d", blocked, want)
	}
	if got := calls.Load(); got != threshold-1 {
		t.Fatalf("next handler calls = %d, want %d", got, threshold-1)
	}
}

func TestForbiddenResponseHeadersAndIsolation(t *testing.T) {
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 1, Window: "1m", BlockDuration: "1m"}, "forbidden", time.Now, &calls)

	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Length", "999")
		w.Header().Set("Content-Encoding", "gzip")
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.env", nil))
		return w
	}

	first := request()
	if first.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", first.Code, http.StatusForbidden)
	}
	if got := first.Body.String(); got != "Forbidden\n" {
		t.Fatalf("body = %q, want %q", got, "Forbidden\n")
	}
	if got := first.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := first.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if got := first.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length = %q, want removed", got)
	}
	if got := first.Header().Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want preserved", got)
	}

	second := request()
	first.Header()["Content-Type"][0] = "changed"
	first.Header()["X-Content-Type-Options"][0] = "changed"
	if got := second.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("second Content-Type = %q", got)
	}
	if got := second.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("second X-Content-Type-Options = %q", got)
	}
}

func TestLogsBudgetAndActiveBlock(t *testing.T) {
	now := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 3, Window: "1m", BlockDuration: "1h"},
		"logging", func() time.Time { return now }, &calls)

	out := captureLogs(t)

	requireStatus(t, testRequest(h, "/x.env", "192.0.2.1:1", nil).Code, http.StatusNoContent, "first scan")
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.1:2", nil).Code, http.StatusNoContent, "second scan")
	requireStatus(t, testRequest(h, "/x.env", "192.0.2.1:3", nil).Code, http.StatusForbidden, "threshold scan")
	now = now.Add(15 * time.Minute)
	requireStatus(t, testRequest(h, "/health", "192.0.2.1:4", nil).Code, http.StatusForbidden, "blocked request")

	want := "gtfo: scan matched 192.0.2.1 for \"/x.env\", budget remaining 1\n" +
		"gtfo: scan matched 192.0.2.1 for \"/x.env\", budget remaining 0\n" +
		"gtfo: scan matched 192.0.2.1 for \"/x.env\", budget remaining 0\n" +
		"gtfo: blocked 192.0.2.1 for 1h0m0s, path \"/x.env\"\n" +
		"gtfo: blocked 192.0.2.1 for 45m0s, path \"/health\"\n"
	if got := out.String(); got != want {
		t.Fatalf("log output =\n%q\nwant\n%q", got, want)
	}
}

func TestEveryScanIsLogged(t *testing.T) {
	now := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 10, Window: "1m", BlockDuration: "1m"},
		"log-limit", func() time.Time { return now }, &calls)

	out := captureLogs(t)

	for _, path := range []string{"/a.env", "/b.env"} {
		requireStatus(t, testRequest(h, path, "192.0.2.10:1", nil).Code, http.StatusNoContent, "first client scan")
	}
	requireStatus(t, testRequest(h, "/c.env", "192.0.2.11:1", nil).Code, http.StatusNoContent, "second client scan")
	now = now.Add(59 * time.Second)
	requireStatus(t, testRequest(h, "/d.env", "192.0.2.10:2", nil).Code, http.StatusNoContent, "scan before the interval")
	now = now.Add(time.Second)
	requireStatus(t, testRequest(h, "/e.env", "192.0.2.10:3", nil).Code, http.StatusNoContent, "scan at the interval")

	want := "gtfo: scan matched 192.0.2.10 for \"/a.env\", budget remaining 8\n" +
		"gtfo: scan matched 192.0.2.10 for \"/b.env\", budget remaining 7\n" +
		"gtfo: scan matched 192.0.2.11 for \"/c.env\", budget remaining 8\n" +
		"gtfo: scan matched 192.0.2.10 for \"/d.env\", budget remaining 6\n" +
		"gtfo: scan matched 192.0.2.10 for \"/e.env\", budget remaining 7\n"
	if got := out.String(); got != want {
		t.Fatalf("log output =\n%q\nwant\n%q", got, want)
	}
}

func TestBlockLogsAtMostOncePerMinute(t *testing.T) {
	now := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	var calls atomic.Int32
	h := testHandler(t, &Config{Threshold: 1, Window: "1m", BlockDuration: "90s"},
		"log-block-interval", func() time.Time { return now }, &calls)

	out := captureLogs(t)
	request := func(path string) {
		t.Helper()
		requireStatus(t, testRequest(h, path, "192.0.2.7:1", nil).Code, http.StatusForbidden, path)
	}

	request("/a.env")
	request("/health")
	now = now.Add(time.Minute) // 60s after the first ban; 30s remain.
	request("/probe")
	now = now.Add(30 * time.Second) // The first ban expires at 90s.
	request("/b.env")               // A new ban occurs 30s after the previous block log.
	request("/health")
	now = now.Add(30 * time.Second) // 60s after the /probe block log.
	request("/health")
	now = now.Add(30 * time.Second) // 30s after the last block log.
	request("/health")

	want := "gtfo: scan matched 192.0.2.7 for \"/a.env\", budget remaining 0\n" +
		"gtfo: blocked 192.0.2.7 for 1m30s, path \"/a.env\"\n" +
		"gtfo: blocked 192.0.2.7 for 30s, path \"/probe\"\n" +
		"gtfo: scan matched 192.0.2.7 for \"/b.env\", budget remaining 0\n" +
		"gtfo: blocked 192.0.2.7 for 1m0s, path \"/health\"\n"
	if got := out.String(); got != want {
		t.Fatalf("log output =\n%q\nwant\n%q", got, want)
	}
}
