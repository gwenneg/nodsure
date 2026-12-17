package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gwenneg/nodsure/backend/internal/review"
)

// fakeGitHub answers the viewer and search GraphQL queries, the latter by query string (with an
// optional second page), REST lookups under /repos/ by the rest of the path, and diffs by path.
type fakeGitHub struct {
	searches map[string][][]map[string]any // search query -> pages of nodes
	repos    map[string]map[string]any     // "owner/name" or "owner/name/pulls/1" -> REST JSON
	diffs    map[string]string             // URL path -> diff, for requests that accept diffs
	slow     map[string]string             // URL path -> body sent in two halves, 300ms apart
	failures int                           // the first requests answered with 502
	calls    *int
}

// tooLarge in diffs answers like GitHub for a PR past 300 files.
const tooLarge = "406"

// bigDiff has two files, with a hunk at the end.
var bigDiff = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,1 @@\n-" + strings.Repeat("x", 1000) +
	"\n+y\ndiff --git a/z.go b/z.go\n--- a/z.go\n+++ b/z.go\n@@ -5,1 +5,2 @@\n z\n+w\n"

func (f fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	*f.calls++
	if *f.calls <= f.failures {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if body, ok := f.slow[r.URL.Path]; ok {
		_, _ = w.Write([]byte(body[:len(body)/2]))
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(body[len(body)/2:]))
		return
	}
	if diff, ok := f.diffs[r.URL.Path]; ok && strings.Contains(r.Header.Get("Accept"), "diff") {
		if diff == tooLarge {
			w.WriteHeader(http.StatusNotAcceptable)
			_, _ = w.Write([]byte(`{"message":"Sorry, the diff exceeded the maximum number of files (300).","code":"too_large"}`))
			return
		}
		_, _ = w.Write([]byte(diff))
		return
	}
	if name, ok := strings.CutPrefix(r.URL.Path, "/repos/"); ok {
		repo, found := f.repos[name]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(repo)
		return
	}
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var data any
	switch {
	case strings.HasPrefix(req.Query, "query Viewer"):
		data = map[string]any{"viewer": map[string]any{"login": "me"}}
	case strings.HasPrefix(req.Query, "query Search"):
		data = f.searchPage(req.Variables)
	default:
		http.Error(w, "unexpected query: "+req.Query, http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (f fakeGitHub) searchPage(vars map[string]any) any {
	pages := f.searches[vars["q"].(string)]
	page := 0
	if vars["after"] != nil {
		page = 1
	}
	var nodes []map[string]any
	if page < len(pages) {
		nodes = pages[page]
	}
	return map[string]any{"search": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": page+1 < len(pages), "endCursor": "c1"},
		"nodes":    nodes,
	}}
}

// toServer sends every request to the fake server instead of api.github.com.
type toServer struct{ url *url.URL }

func (t toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	r.URL.Scheme, r.URL.Host = t.url.Scheme, t.url.Host
	return http.DefaultTransport.RoundTrip(r)
}

func newTestClient(t *testing.T, f fakeGitHub) *Client {
	f.calls = new(int)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	c, err := newClient("token", toServer{u})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// pr builds a search node. Options set the fields a test case needs.
func pr(id string, created string, opts ...func(map[string]any)) map[string]any {
	n := map[string]any{
		"id": id, "number": 1, "title": id, "url": "https://github.com/o/r/pull/1", "createdAt": created,
		"updatedAt": created, "headRefOid": "head", "author": map[string]any{"login": "author"},
		"repository": map[string]any{"nameWithOwner": "o/r", "isPrivate": false},
	}
	for _, o := range opts {
		o(n)
	}
	return n
}

func requestedFrom(reviewers ...map[string]any) func(map[string]any) {
	return func(n map[string]any) {
		nodes := make([]any, len(reviewers))
		for i, r := range reviewers {
			nodes[i] = map[string]any{"requestedReviewer": r}
		}
		n["reviewRequests"] = map[string]any{"nodes": nodes}
	}
}

func myReviewOn(commit any) func(map[string]any) {
	return func(n map[string]any) {
		var c any
		if commit != nil {
			c = map[string]any{"oid": commit}
		}
		n["reviews"] = map[string]any{"nodes": []any{map[string]any{"commit": c}}}
	}
}

func private(n map[string]any) { n["repository"].(map[string]any)["isPrivate"] = true }

const (
	qRequested = base + "review-requested:@me"
	qReviewed  = base + "reviewed-by:@me -author:@me"
	qWatched   = base + "draft:false -author:@me -reviewed-by:@me repo:o/r"
)

func TestQueue(t *testing.T) {
	user := map[string]any{"__typename": "User", "login": "me"}
	team := map[string]any{"__typename": "Team", "combinedSlug": "org/team"}

	f := fakeGitHub{searches: map[string][][]map[string]any{
		qRequested: {
			{pr("direct", "2026-01-03T00:00:00Z", requestedFrom(team, user))},
			{pr("team", "2026-01-02T00:00:00Z", requestedFrom(team))}, // second page
		},
		qReviewed: {{
			pr("up-to-date", "2026-01-04T00:00:00Z", myReviewOn("head")),
			pr("updated", "2026-01-05T00:00:00Z", myReviewOn("old")),
			pr("force-pushed", "2026-01-06T00:00:00Z", myReviewOn(nil)),
		}},
		qWatched: {{
			pr("team", "2026-01-02T00:00:00Z"),
			pr("watched", "2026-01-01T00:00:00Z"),
			pr("tie", "2026-01-01T00:00:00Z"), // same time as "watched": ID breaks the tie
			pr("private", "2026-01-01T00:00:00Z", private),
		}},
	}}

	queue, err := newTestClient(t, f).Queue(context.Background(), []string{"o/r"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]Reason{}
	var order []string
	for _, p := range queue {
		got[p.ID] = p.Reasons
		order = append(order, p.ID)
	}
	want := map[string][]Reason{
		"direct":       {{Kind: ReasonRequested}},
		"team":         {{Kind: ReasonRequested, ViaTeam: true, Teams: []string{"org/team"}}, {Kind: ReasonWatched}},
		"updated":      {{Kind: ReasonNewCommits}},
		"force-pushed": {{Kind: ReasonNewCommits}},
		"watched":      {{Kind: ReasonWatched}},
		"tie":          {{Kind: ReasonWatched}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reasons = %+v\nwant %+v", got, want)
	}
	if wantOrder := []string{"tie", "watched", "team", "direct", "updated", "force-pushed"}; !reflect.DeepEqual(order, wantOrder) {
		t.Errorf("order = %v, want oldest first %v", order, wantOrder)
	}
}

// Watched repos share searches, 20 per search.
func TestQueueWatchedChunks(t *testing.T) {
	watched := make([]string, 21)
	for i := range watched {
		watched[i] = fmt.Sprintf("o/r%d", i)
	}
	search := func(repos []string) string {
		return base + "draft:false -author:@me -reviewed-by:@me repo:" + strings.Join(repos, " repo:")
	}
	f := fakeGitHub{searches: map[string][][]map[string]any{
		search(watched[:20]): {{pr("first", "2026-01-01T00:00:00Z")}},
		search(watched[20:]): {{pr("second", "2026-01-02T00:00:00Z")}},
	}}
	queue, err := newTestClient(t, f).Queue(context.Background(), watched)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue) != 2 || queue[0].ID != "first" || queue[1].ID != "second" {
		t.Errorf("queue = %+v, want the PRs from both searches", queue)
	}
}

// A temporary GitHub error is retried instead of failing the poll.
func TestRetry(t *testing.T) {
	f := fakeGitHub{failures: 1}
	retryWaitMin = time.Millisecond
	if _, err := newTestClient(t, f).Login(context.Background()); err != nil {
		t.Errorf("Login after one 502 = %v, want a retry to succeed", err)
	}
}

func TestPublicRepo(t *testing.T) {
	f := fakeGitHub{repos: map[string]map[string]any{
		"o/public":   {"full_name": "Owner/Public"},
		"o/private":  {"full_name": "o/private", "private": true},
		"o/archived": {"full_name": "o/archived", "archived": true},
	}}
	c := newTestClient(t, f)
	tests := []struct {
		in, want, err string
	}{
		{"o/public", "Owner/Public", ""},
		{"o/private", "", "is private"},
		{"o/archived", "", "is archived"},
		{"o/missing", "", "not found"},
		{"no-slash", "", "owner/name format"},
		{"o/r/extra", "", "owner/name format"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			got, err := c.PublicRepo(ctx, tt.in)
			if tt.err == "" && (err != nil || got != tt.want) {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
			if tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.err)
			}
			if _, invalid := errors.AsType[InvalidRepoError](err); tt.err != "" && !invalid {
				t.Errorf("err = %T, want InvalidRepoError so the api answers 400", err)
			}
		})
	}
}

// compared is GitHub's comparison of two commits, as JSON: where they part, and the commits since.
func compared(mergeBase string, messages ...string) map[string]any {
	commits := []map[string]any{}
	for _, m := range messages {
		commits = append(commits, map[string]any{"commit": map[string]any{"message": m}})
	}
	return map[string]any{"merge_base_commit": map[string]any{"sha": mergeBase}, "commits": commits}
}

// The diff matches the commit that is checked out, even after the author pushed to a fork, and
// starts from the merge base, or from the base an earlier package of the review had.
func TestPullRequestDiff(t *testing.T) {
	pull := func(repo any) map[string]any {
		return map[string]any{"title": "Fix", "body": "Body", "base": map[string]any{"ref": "release-1", "sha": "tip"},
			"head": map[string]any{"sha": "new", "repo": repo}}
	}
	f := fakeGitHub{
		repos: map[string]map[string]any{
			"o/r/pulls/7":                         pull(map[string]any{"full_name": "fork/r"}),
			"o/r/pulls/8":                         pull(nil), // the fork was deleted
			"o/r/pulls/9":                         pull(map[string]any{"full_name": "fork/r"}),
			"o/r/compare/release-1...fork:r:new":  compared("fork point", "Fix the retry", "Add a test"),
			"o/r/compare/release-1...fork:r:old":  compared("fork point"),
			"o/r/compare/release-1...fork:r:lost": compared(""),
			"o/r/compare/first...fork:r:new":      compared("first"),
		},
		diffs: map[string]string{
			"/repos/o/r/pulls/7":                         "diff at new",
			"/repos/o/r/compare/release-1...fork:r:old":  "diff at old",
			"/repos/o/r/compare/release-1...fork:r:lost": "diff at lost",
			"/repos/o/r/compare/first...fork:r:new":      "diff from first",
			"/repos/o/r/pulls/8":                         "diff without the fork",
			"/repos/o/r/pulls/9":                         tooLarge,
			"/repos/o/r/compare/release-1...fork:r:new":  "diff of 400 files",
		},
	}
	c := newTestClient(t, f)
	tests := []struct {
		number         int
		sha, base      string
		want, wantBase string
	}{
		{7, "new", "", "diff at new", "fork point"},
		{7, "old", "", "diff at old", "fork point"},     // the author pushed since the queue was checked
		{7, "new", "first", "diff from first", "first"}, // an ended review's package, built again
		{8, "old", "", "", ""},
		{7, "lost", "", "", ""},                               // no merge base: the code before the PR is unknown
		{8, "new", "", "diff without the fork", "tip"},        // the base branch as the PR last saw it
		{8, "new", "first", "diff without the fork", "first"}, // built again: only the PR's own diff is left
		{9, "new", "", "diff of 400 files", "fork point"},     // GitHub refuses the PR's own diff
	}
	for _, tt := range tests {
		pr, err := c.PullRequest(t.Context(), "o/r", tt.number, tt.sha, tt.base)
		if tt.want == "" {
			if err == nil {
				t.Errorf("#%d at %s: no error, want one: the commit can't be found", tt.number, tt.sha)
			}
			continue
		}
		if err != nil || pr.Diff != tt.want || pr.HeadSHA != tt.sha || pr.BaseSHA != tt.wantBase {
			t.Errorf("#%d at %s from %q = %q at %s from %s, %v; want %q from %s", tt.number, tt.sha, tt.base, pr.Diff, pr.HeadSHA,
				pr.BaseSHA, err, tt.want, tt.wantBase)
		}
	}
	pr, _ := c.PullRequest(t.Context(), "o/r", 7, "new", "")
	if want := []string{"Fix the retry", "Add a test"}; !reflect.DeepEqual(pr.Commits, want) {
		t.Errorf("commit messages = %q, want %q", pr.Commits, want)
	}
}

// A large repo takes longer to download than the timeout of a GitHub call.
func TestTarballOutlastsRequestTimeout(t *testing.T) {
	requestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { requestTimeout = 30 * time.Second })
	c := newTestClient(t, fakeGitHub{slow: map[string]string{"/repos/o/r/tarball/abc": "0123456789"}})
	body, err := c.Tarball(t.Context(), "o/r", "abc")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if b, err := io.ReadAll(body); err != nil || string(b) != "0123456789" {
		t.Errorf("read %q, %v; want the whole tarball", b, err)
	}
}

// The package gets the whole diff, with the lines comments can be on.
func TestPullRequestLines(t *testing.T) {
	f := fakeGitHub{
		repos: map[string]map[string]any{"o/r/pulls/10": {"title": "Big", "base": map[string]any{"ref": "main"},
			"head": map[string]any{"sha": "new", "repo": map[string]any{"full_name": "fork/r"}}},
			"o/r/compare/main...fork:r:new": compared("fork point")},
		diffs: map[string]string{"/repos/o/r/pulls/10": bigDiff},
	}
	pr, err := newTestClient(t, f).PullRequest(t.Context(), "o/r", 10, "new", "")
	if err != nil {
		t.Fatal(err)
	}
	if pr.DiffTruncated || pr.Diff != bigDiff {
		t.Errorf("diff of %d bytes, truncated %v; want all %d", len(pr.Diff), pr.DiffTruncated, len(bigDiff))
	}
	want := review.DiffLines{"a.go": {"RIGHT": {{1, 1}}, "LEFT": {{1, 1}}}, "z.go": {"RIGHT": {{5, 6}}, "LEFT": {{5, 5}}}}
	if !reflect.DeepEqual(pr.Lines, want) {
		t.Errorf("lines = %v, want %v", pr.Lines, want)
	}
	if wantFiles := (review.ChangedFiles{"a.go": false, "z.go": false}); !reflect.DeepEqual(pr.Files, wantFiles) {
		t.Errorf("files = %v, want %v", pr.Files, wantFiles)
	}

	// A diff too large to download whole is cut in its last file's hunk: the files before it are
	// kept, with their lines.
	defer func(n int64) { maxDiff = n }(maxDiff)
	maxDiff = int64(len(bigDiff) - 3)
	pr, err = newTestClient(t, f).PullRequest(t.Context(), "o/r", 10, "new", "")
	if err != nil {
		t.Fatal(err)
	}
	if want := (review.DiffLines{"a.go": want["a.go"]}); !reflect.DeepEqual(pr.Lines, want) {
		t.Errorf("lines of a cut diff = %v, want %v", pr.Lines, want)
	}
	if !pr.DiffTruncated || !strings.HasSuffix(pr.Diff, "\n+y\n") {
		t.Errorf("cut diff ends with %q, truncated %v; want it to end with its last whole file", pr.Diff[max(0, len(pr.Diff)-20):], pr.DiffTruncated)
	}
	maxDiff = 64 << 20

	// A diff that doesn't parse has no lines, and no files: nil says they couldn't be read.
	f.diffs["/repos/o/r/pulls/10"] = "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,9 +1,9 @@\n-x\n"
	pr, err = newTestClient(t, f).PullRequest(t.Context(), "o/r", 10, "new", "")
	if err != nil || len(pr.Lines) != 0 || pr.Files != nil {
		t.Errorf("PullRequest() of a broken diff = lines %v, files %v, %v; want none, nil", pr.Lines, pr.Files, err)
	}
}
