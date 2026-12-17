package review

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// Attention is a point the maintainer should look at themselves, shown on the PR's card: an area
// where a mistake is costly, a question only they can answer, or something the AI couldn't check.
type Attention struct {
	Kind   string `json:"kind"`   // one of AttentionKinds
	Title  string `json:"title"`  // a few words
	Detail string `json:"detail"` // what to look at, and why
	Path   string `json:"path,omitempty"`
	Source string `json:"source"` // SourceModel or SourceFiles
	// The maintainer ticked it on the page. Only the store sets it: every new point starts unticked.
	Checked bool `json:"checked"`
}

// Where an Attention comes from.
const (
	SourceModel = "model" // the AI's judgement
	SourceFiles = "files" // the paths of the changed files, without the AI: it can't overlook them
)

// Kinds of Attention. The prompt says what each one means.
const (
	KindSensitive = "sensitive"
	KindBreaking  = "breaking"
	KindUnsure    = "unsure"
	KindDecision  = "decision"
	KindUnchecked = "unchecked"
	KindScope     = "scope"
)

// AttentionKinds are the kinds the AI may use.
var AttentionKinds = []string{KindSensitive, KindBreaking, KindUnsure, KindDecision, KindUnchecked, KindScope}

// MaxAttention is how many points the AI's answer may add to a review.
const MaxAttention = 20

// pathRule finds changed files in an area where a mistake is costly.
type pathRule struct {
	title, detail string
	match         func(p string, words []string, deleted bool) bool
}

var pathRules = []pathRule{
	{"CI workflows", "CI workflows run with the repository's tokens and secrets.",
		func(p string, _ []string, _ bool) bool {
			return hasAnyPrefix(p, ".github/workflows/", ".github/actions/", ".circleci/", ".tekton/") ||
				p == ".gitlab-ci.yml" || path.Base(p) == "jenkinsfile"
		}},
	{"Database migrations", "A migration runs once on real data, and is hard to undo.",
		func(p string, _ []string, _ bool) bool {
			return slices.ContainsFunc(strings.Split(path.Dir(p), "/"), func(d string) bool { return d == "migrations" || d == "migration" })
		}},
	{"Dependencies", "New or updated dependencies and base images bring in code the diff doesn't show.",
		func(p string, _ []string, _ bool) bool {
			base := path.Base(p)
			return slices.Contains(dependencyFiles, base) || strings.HasPrefix(base, "dockerfile") ||
				strings.HasPrefix(base, "containerfile") || (strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt"))
		}},
	{"Authentication and secrets", "A mistake here can expose accounts, permissions or credentials.",
		func(_ string, words []string, _ bool) bool {
			return slices.ContainsFunc(words, func(w string) bool { return slices.Contains(securityWords, w) })
		}},
	{"Deleted tests", "Check that the behavior these tests covered is still tested.",
		func(p string, words []string, deleted bool) bool {
			base := path.Base(p)
			return deleted && (slices.Contains(words, "test") || slices.Contains(words, "tests") || slices.Contains(words, "spec") ||
				strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec."))
		}},
}

var dependencyFiles = []string{"go.mod", "go.sum", "package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml",
	"pom.xml", "build.gradle", "build.gradle.kts", "pyproject.toml", "poetry.lock", "uv.lock", "cargo.toml", "cargo.lock",
	"gemfile", "gemfile.lock", "composer.json", "composer.lock"}

// securityWords are whole words of a path: "auth" matches auth/ and AuthService.java, not authors.go.
var securityWords = []string{"auth", "authn", "authz", "authentication", "authorization", "oauth", "oauth2", "oidc",
	"saml", "sso", "jwt", "login", "logout", "password", "passwords", "passwd", "secret", "secrets", "credential",
	"credentials", "permission", "permissions", "rbac", "acl", "crypto", "security", "csrf"}

// FileAttention finds the points the changed files call for, without the AI: the areas pathRules
// cover, a diff too large to download in full, and a diff that couldn't be read (files is nil then).
func FileAttention(files ChangedFiles, diffTruncated bool) []Attention {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := []Attention{}
	for _, r := range pathRules {
		var matched []string
		for _, p := range paths {
			if r.match(strings.ToLower(p), pathWords(p), files[p]) {
				matched = append(matched, p)
			}
		}
		if len(matched) > 0 {
			out = append(out, Attention{Kind: KindSensitive, Title: r.title, Detail: r.detail + " " + fileList(matched),
				Path: matched[0], Source: SourceFiles})
		}
	}
	if files == nil {
		out = append(out, Attention{Kind: KindUnchecked, Title: "Changed files not checked", Source: SourceFiles,
			Detail: "The diff couldn't be read, so the changed files weren't checked for sensitive areas. Look at the list of files on GitHub."})
	}
	if diffTruncated {
		out = append(out, Attention{Kind: KindUnchecked, Title: "Diff too large", Source: SourceFiles,
			Detail: "The diff is too large to download in full: the AI reviewed only its first files, and missed the changes in the others."})
	}
	return out
}

// pathWords splits a path into lowercase words, at punctuation and where camelCase starts a word.
func pathWords(p string) []string {
	var words []string
	var word []rune
	flush := func() {
		if len(word) > 0 {
			words = append(words, strings.ToLower(string(word)))
			word = word[:0]
		}
	}
	var prev rune
	for _, r := range p {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)):
			flush()
			word = append(word, r)
		default:
			word = append(word, r)
		}
		prev = r
	}
	flush()
	return words
}

func fileList(paths []string) string {
	const shown = 3
	if len(paths) <= shown {
		return "Files: " + strings.Join(paths, ", ") + "."
	}
	return fmt.Sprintf("Files: %s, and %d more.", strings.Join(paths[:shown], ", "), len(paths)-shown)
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

// Brief is the AI's quick read of a PR, shown on its card: a plain summary and indicators. The page
// adjusts risk and confidence with fixed rules and derives a triage verdict from them.
type Brief struct {
	Explain    string    `json:"explain"` // the PR in a few plain sentences, as to someone new to the code
	Risk       Indicator `json:"risk"`
	Confidence Indicator `json:"confidence"`
	Tests      Indicator `json:"tests"`
	Undo       Indicator `json:"undo"`
	Reach      Indicator `json:"reach"`
}

// Indicator is one level of a Brief, with why.
type Indicator struct {
	Level  string `json:"level"`
	Reason string `json:"reason"`
}

// briefLevels are the levels each indicator of a Brief may take, for the schema.
var briefLevels = map[string][]string{
	"risk":       {"low", "medium", "high"},
	"confidence": {"high", "medium", "low"},
	"tests":      {"covered", "partial", "missing", "not_needed"},
	"undo":       {"easy", "hard"},
	"reach":      {"internal", "users", "other_systems"},
}
