package review

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// A git diff as GitHub sends it: two hunks, a new file, a deleted file, a rename, a binary file, a
// rename without changes, a mode change, a file with lines only removed and a deleted binary file.
const sampleDiff = `diff --git a/main.go b/main.go
index 1111111..2222222 100644
--- a/main.go
+++ b/main.go
@@ -3,3 +3,4 @@ package main
 import "fmt"
-var a = 1
+var a = 2
+var b = 3
 func main() {
@@ -20,3 +21,3 @@ func f() {
 x := 1
-y := 2
+y := 3
 return
diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..3333333
--- /dev/null
+++ b/new.txt
@@ -0,0 +1,2 @@
+one
+two
diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index 4444444..0000000
--- a/gone.txt
+++ /dev/null
@@ -1 +0,0 @@
-bye
diff --git a/old/name.go b/new/name.go
similarity index 90%
rename from old/name.go
rename to new/name.go
index 5555555..6666666 100644
--- a/old/name.go
+++ b/new/name.go
@@ -1,2 +1,2 @@
-package old
+package name
 // x
diff --git a/logo.png b/logo.png
index 7777777..8888888 100644
Binary files a/logo.png and b/logo.png differ
diff --git a/.github/workflows/deploy.yml b/docs/old-deploy.yml
similarity index 100%
rename from .github/workflows/deploy.yml
rename to docs/old-deploy.yml
diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
diff --git a/retry_test.go b/retry_test.go
index 9999999..aaaaaaa 100644
--- a/retry_test.go
+++ b/retry_test.go
@@ -1,3 +1,2 @@
 package main
-func TestRetry() {}
 // end
diff --git a/old.bin b/old.bin
deleted file mode 100644
index bbbbbbb..0000000
Binary files a/old.bin and /dev/null differ
`

func TestParseDiff(t *testing.T) {
	got, files, err := ParseDiff(sampleDiff)
	if err != nil {
		t.Fatal(err)
	}
	want := DiffLines{
		"main.go":       {SideRight: {{3, 6}, {21, 23}}, SideLeft: {{3, 5}, {20, 22}}},
		"new.txt":       {SideRight: {{1, 2}}},
		"gone.txt":      {SideLeft: {{1, 1}}},
		"new/name.go":   {SideRight: {{1, 2}}, SideLeft: {{1, 2}}},
		"retry_test.go": {SideRight: {{1, 2}}, SideLeft: {{1, 3}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseDiff() lines = %v\nwant %v", got, want)
	}
	// Every path, with whether the diff only removes from it.
	wantFiles := ChangedFiles{"main.go": false, "new.txt": false, "gone.txt": true, "old/name.go": false, "new/name.go": false,
		"logo.png": false, ".github/workflows/deploy.yml": false, "docs/old-deploy.yml": false, "run.sh": false,
		"retry_test.go": true, "old.bin": true}
	if !reflect.DeepEqual(files, wantFiles) {
		t.Errorf("ParseDiff() files = %v\nwant %v", files, wantFiles)
	}
	if lines, files, err := ParseDiff(""); err != nil || len(lines) != 0 || len(files) != 0 {
		t.Errorf("ParseDiff(empty) = %v, %v, %v", lines, files, err)
	}
	// A hunk with the wrong line count, as in a diff cut short.
	if _, _, err := ParseDiff(strings.Replace(sampleDiff, "@@ -3,3 +3,4 @@", "@@ -3,9 +3,9 @@", 1)); err == nil {
		t.Error("ParseDiff() of a broken diff = nil, want an error")
	}
}

// GitHub takes an inline comment only on lines of one hunk of its file, on its side.
func TestAccepts(t *testing.T) {
	lines, _, _ := ParseDiff(sampleDiff)
	tests := []struct {
		c    Comment
		want bool
	}{
		{Comment{Path: "main.go", Line: 5, Side: SideRight}, true},
		{Comment{Path: "main.go", Line: 3, Side: SideRight}, true}, // a hunk's first line
		{Comment{Path: "main.go", Line: 6, Side: SideRight}, true}, // and its last
		{Comment{Path: "main.go", Line: 7, Side: SideRight}, false},
		{Comment{Path: "main.go", Line: 15, Side: SideRight}, false}, // between the hunks
		{Comment{Path: "main.go", StartLine: 4, Line: 6, Side: SideRight}, true},
		{Comment{Path: "main.go", StartLine: 6, Line: 22, Side: SideRight}, false}, // across hunks
		{Comment{Path: "main.go", Line: 22, Side: SideLeft}, true},
		{Comment{Path: "main.go", Line: 23, Side: SideLeft}, false},
		{Comment{Path: "gone.txt", Line: 1, Side: SideRight}, false}, // a deleted file has only old lines
		{Comment{Path: "gone.txt", Line: 1, Side: SideLeft}, true},
		{Comment{Path: "old/name.go", Line: 1, Side: SideRight}, false}, // a renamed file goes by its new name
		{Comment{Path: "logo.png", Line: 1, Side: SideRight}, false},
		{Comment{Path: "other.go", Line: 1, Side: SideRight}, false},
	}
	for _, tt := range tests {
		if got := lines.Accepts(tt.c); got != tt.want {
			t.Errorf("Accepts(%+v) = %v, want %v", tt.c, got, tt.want)
		}
	}
}

func TestBodies(t *testing.T) {
	if got := CommentBody("  [High] Fix it.\n"); got != "[High] Fix it.\n\n"+aiLabel {
		t.Errorf("CommentBody() = %q", got)
	}
	offDiff := []Comment{
		{Path: "a.go", Line: 9, Body: "[Low] Rename."},
		{Path: "b.go", StartLine: 2, Line: 4, Body: "Unused."},
	}
	want := "Please add a test.\n\n**Outside the diff**\n\n- `a.go:9`: [Low] Rename.\n- `b.go:2-4`: Unused.\n\n" + aiLabel
	if got := MainBody(" Please add a test. ", offDiff); got != want {
		t.Errorf("MainBody() = %q\nwant %q", got, want)
	}
	// A comment of several lines stays in its list item: GitHub renders unindented lines outside it.
	multi := []Comment{{Path: "a.go", Line: 9, Body: "First.\n\nSecond:\n```go\nx := 1\n```"}}
	if got := MainBody("", multi); !strings.Contains(got, "- `a.go:9`: First.\n  \n  Second:\n  ```go\n  x := 1\n  ```\n") {
		t.Errorf("MainBody(multi-line) = %q", got)
	}
	// An empty main comment still says the review was drafted with AI.
	if got := MainBody("", nil); got != aiLabel {
		t.Errorf("MainBody(empty) = %q", got)
	}
}

// The report's findings become drafts that start with their severity, when the review itself has
// their text.
func TestOutputDrafts(t *testing.T) {
	// The review as /code-review prints it: the report may wrap its lines differently.
	reviewText := "2 findings (1 nit):\n\n1. `a.go:4`: Retries never stop.\n   Fix: add a limit.\n\n   Failure scenario: The server is down.\n\n" +
		"2. Nit `b.go:1`: The log says the wrong file.\n\n   Failure scenario: Any error."
	var out Output
	answer := `{"summary":" Fix the retry. ","findings":[
		{"file":"a.go","line":4,"severity":"important","summary":"Retries never stop. Fix: add a limit.","failure_scenario":"The server is down."},
		{"file":"b.go","line":1,"severity":"pre_existing","summary":"The log says the wrong file.","failure_scenario":""},
		{"file":"c.go","line":9,"severity":"important","summary":"The cache is never emptied.","failure_scenario":"Any error."},
		{"file":"b.go","line":1,"severity":"nit","summary":"The log says the wrong file.","failure_scenario":"Under load."}],
		"attention":[{"kind":"decision","title":"Retry forever?","detail":"Your call.","source":"files"}]}`
	if err := json.Unmarshal([]byte(answer), &out); err != nil {
		t.Fatal(err)
	}
	want := Drafts{Main: "Fix the retry.", Comments: []Comment{
		{Path: "a.go", Line: 4, Side: SideRight, Body: "[Important] Retries never stop. Fix: add a limit.\n\nFailure scenario: The server is down."},
		{Path: "b.go", Line: 1, Side: SideRight, Body: "[Pre-existing] The log says the wrong file."},
	}}
	// The last two are not the review's: a summary it doesn't have, and a failure scenario it doesn't
	// have. And the review says it has 2 findings, not 4.
	wantNote := "the review's report doesn't match its text: 2 of the report's findings are not in the review word for word, and have no draft comment; " +
		"the review has 2 findings and its report has 4. Check the draft comments against the review"
	if got, note := out.Drafts(reviewText); !reflect.DeepEqual(got, want) || note != wantNote {
		t.Errorf("Drafts() = %+v, note %q\nwant %+v, note %q", got, note, want, wantNote)
	}
	// A report with the review's findings, all of them, has no note. A review that corrects itself
	// writes its list again: the last count is the one that holds.
	out.Findings = out.Findings[:2]
	if _, note := out.Drafts("3 findings:\n\nOn reflection, one of them is wrong.\n\n" + reviewText); note != "" {
		t.Errorf("Drafts() of a report that matches the review: note %q, want none", note)
	}
	// The AI's points are marked as its own, whatever it says.
	wantAttention := []Attention{{Kind: KindDecision, Title: "Retry forever?", Detail: "Your call.", Source: SourceModel}}
	if got := out.ModelAttention(); !reflect.DeepEqual(got, wantAttention) {
		t.Errorf("ModelAttention() = %+v, want %+v", got, wantAttention)
	}
	out.Attention = slices.Repeat(out.Attention, MaxAttention+1)
	if got := out.ModelAttention(); len(got) != MaxAttention {
		t.Errorf("ModelAttention() kept %d points, want %d", len(got), MaxAttention)
	}
	// The schema asks for what Output reads.
	var schema struct {
		Required   []string `json:"required"`
		Properties struct {
			Findings struct {
				Items struct {
					Required   []string `json:"required"`
					Properties struct {
						Severity struct {
							Enum []string `json:"enum"`
						} `json:"severity"`
					} `json:"properties"`
				} `json:"items"`
			} `json:"findings"`
			Brief struct {
				Required []string `json:"required"`
			} `json:"brief"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(OutputSchema), &schema); err != nil {
		t.Fatal(err)
	}
	items := schema.Properties.Findings.Items
	if !slices.Equal(schema.Required, []string{"findings", "summary", "attention", "brief"}) ||
		!slices.Equal(items.Required, []string{"file", "line", "severity", "summary", "failure_scenario"}) ||
		!slices.Equal(items.Properties.Severity.Enum, []string{"important", "nit", "pre_existing"}) ||
		!slices.Equal(schema.Properties.Brief.Required, []string{"confidence", "explain", "reach", "risk", "tests", "undo"}) {
		t.Errorf("schema = %s", OutputSchema)
	}
}
