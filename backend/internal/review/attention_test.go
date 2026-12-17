package review

import (
	"slices"
	"testing"
)

func TestFileAttention(t *testing.T) {
	const changed, gone = false, true // gone: the diff deletes the file, or only removes lines from it
	tests := []struct {
		path string
		gone bool
		want string // the title, or "" for none
	}{
		{".github/workflows/ci.yml", changed, "CI workflows"},
		{".gitlab-ci.yml", changed, "CI workflows"},
		{"backend/internal/db/migrations/00005_x.sql", changed, "Database migrations"},
		{"go.sum", changed, "Dependencies"},
		{"frontend/package.json", changed, "Dependencies"},
		{"backend/Dockerfile", changed, "Dependencies"},
		{"requirements-dev.txt", changed, "Dependencies"},
		{"src/auth/session.go", changed, "Authentication and secrets"},
		{"src/main/java/OAuth2Filter.java", changed, "Authentication and secrets"},
		{"web/AuthService.ts", changed, "Authentication and secrets"},
		{"config/secrets.yaml", changed, "Authentication and secrets"},
		{"src/retry_test.go", gone, "Deleted tests"},
		{"src/test/java/RetryIT.java", gone, "Deleted tests"},
		{"web/retry.spec.ts", gone, "Deleted tests"},
		// Words, not substrings: these only look like the areas above.
		{"AUTHORS.md", changed, ""},
		{"docs/authoring.md", changed, ""},
		{"src/tokenizer.go", changed, ""},
		{"src/retry_test.go", changed, ""}, // changed, not deleted
		{"src/retry.go", gone, ""},         // deleted, not a test
		{"docs/migrations.md", changed, ""},
	}
	for _, tt := range tests {
		got := FileAttention(ChangedFiles{tt.path: tt.gone}, false)
		var titles []string
		for _, a := range got {
			titles = append(titles, a.Title)
			if a.Source != SourceFiles || a.Kind != KindSensitive || a.Path != tt.path {
				t.Errorf("%s: %+v, want a sensitive point from the files, on the file", tt.path, a)
			}
		}
		if want := []string{tt.want}; tt.want == "" && len(titles) != 0 || tt.want != "" && !slices.Equal(titles, want) {
			t.Errorf("%s: titles %q, want %q", tt.path, titles, tt.want)
		}
	}
}

// One point per area, naming a few of its files, and a note when the diff was cut.
func TestFileAttentionSummary(t *testing.T) {
	files := ChangedFiles{}
	for _, p := range []string{"e/auth.go", "a/auth.go", "c/auth.go", "b/auth.go", "go.mod"} {
		files[p] = false
	}
	got := FileAttention(files, true)
	if len(got) != 3 {
		t.Fatalf("FileAttention() = %+v, want dependencies, auth and the cut diff", got)
	}
	if got[0].Title != "Dependencies" || got[0].Detail != "New or updated dependencies and base images bring in code the diff doesn't show. Files: go.mod." {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].Path != "a/auth.go" || got[1].Detail != "A mistake here can expose accounts, permissions or credentials. Files: a/auth.go, b/auth.go, c/auth.go, and 1 more." {
		t.Errorf("got[1] = %+v", got[1])
	}
	if got[2].Kind != KindUnchecked || got[2].Title != "Diff too large" || got[2].Source != SourceFiles {
		t.Errorf("got[2] = %+v", got[2])
	}
}

// Without the diff's files, the rules can't run: the maintainer is told to look.
func TestFileAttentionUnreadDiff(t *testing.T) {
	got := FileAttention(nil, false)
	if len(got) != 1 || got[0].Kind != KindUnchecked || got[0].Title != "Changed files not checked" || got[0].Source != SourceFiles {
		t.Errorf("FileAttention(nil) = %+v, want the files not checked", got)
	}
	if got := FileAttention(ChangedFiles{}, false); len(got) != 0 {
		t.Errorf("FileAttention(no files) = %+v, want nothing", got)
	}
}
