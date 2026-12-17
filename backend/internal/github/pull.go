package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/gwenneg/nodsure/backend/internal/review"
)

// maxDiff is how much of the diff is downloaded. Tests lower it.
var maxDiff int64 = 64 << 20

// PullRequest returns the PR's title, description, commit messages and diff at the head commit
// sha, for the review package. The diff matches the code at sha even if the author pushed since.
//
// base is the commit an earlier package of this review compared with, or "" for a new review: then
// it is the merge base of the PR's base branch and sha, as it is now.
func (c *Client) PullRequest(ctx context.Context, repo string, number int, sha, base string) (review.PR, error) {
	if c.token == "" {
		return review.PR{}, errNoToken
	}
	path := fmt.Sprintf("repos/%s/pulls/%d", repo, number)
	var pr struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  struct {
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"` // nil when the fork was deleted
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if err := c.rest.DoWithContext(ctx, http.MethodGet, path, nil, &pr); err != nil {
		return review.PR{}, fmt.Errorf("get %s#%d: %w", repo, number, err)
	}
	// Comparing the base branch with sha gives the same diff as the PR's own, at sha, and the
	// commit it starts from. owner:repo:sha also finds commits that are only in a fork.
	compare, from := "", pr.Base.Ref
	if base != "" {
		from = base
	}
	if pr.Head.Repo != nil {
		compare = fmt.Sprintf("repos/%s/compare/%s...%s:%s", repo, from,
			strings.Replace(pr.Head.Repo.FullName, "/", ":", 1), sha)
	}
	// The PR's own diff follows its latest commit and base: when the author pushed since sha, or
	// the base is an earlier package's, compare. Without the fork, only the PR's own diff is left.
	diffPath := path
	switch {
	case pr.Head.SHA != sha && compare == "":
		return review.PR{}, fmt.Errorf("%s#%d changed since the queue was checked and its fork is gone: refresh the queue", repo, number)
	case compare != "" && (pr.Head.SHA != sha || base != ""):
		diffPath = compare
	}
	diff, cut, err := c.read(ctx, c.diff, diffPath, maxDiff)
	// GitHub refuses the PR's diff past 300 files with 406, but compare still gives it.
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotAcceptable && diffPath == path && compare != "" {
		diff, cut, err = c.read(ctx, c.diff, compare, maxDiff)
	}
	if err != nil {
		return review.PR{}, fmt.Errorf("get the diff of %s#%d: %w", repo, number, err)
	}
	// Without the fork, the base branch as the PR last saw it stands in for the merge base.
	out := review.PR{Repo: repo, Number: number, HeadSHA: sha, BaseSHA: pr.Base.SHA, Title: pr.Title, Body: pr.Body}
	if compare != "" {
		var cmp struct {
			MergeBase struct {
				SHA string `json:"sha"`
			} `json:"merge_base_commit"`
			Commits []struct {
				Commit struct {
					Message string `json:"message"`
				} `json:"commit"`
			} `json:"commits"`
		}
		if err := c.rest.DoWithContext(ctx, http.MethodGet, compare+"?per_page=100", nil, &cmp); err != nil {
			return review.PR{}, fmt.Errorf("compare %s#%d with its base: %w", repo, number, err)
		}
		out.BaseSHA = cmp.MergeBase.SHA
		for _, commit := range cmp.Commits {
			out.Commits = append(out.Commits, commit.Commit.Message)
		}
	}
	if base != "" {
		out.BaseSHA = base
	}
	// An empty commit would download the default branch as the code before the PR.
	if out.BaseSHA == "" {
		return review.PR{}, fmt.Errorf("%s#%d: GitHub didn't say which commit it starts from", repo, number)
	}
	// A diff cut mid-hunk doesn't parse: keep its complete files. Without the diff's lines, every
	// comment goes in the review's main comment.
	whole := diff
	if cut {
		whole = completeFiles(diff)
	}
	lines, files, err := review.ParseDiff(string(whole))
	if err != nil {
		slog.Warn("read the diff: inline comments will go in the main comment, and the changed files aren't checked",
			"pr", fmt.Sprintf("%s#%d", repo, number), "error", err)
		lines = review.DiffLines{}
	}
	out.Lines, out.Files, out.Diff, out.DiffTruncated = lines, files, string(whole), cut
	return out, nil
}

// completeFiles returns the files of a cut diff that end before the cut.
func completeFiles(diff []byte) []byte {
	if i := bytes.LastIndex(diff, []byte("\ndiff --git ")); i >= 0 {
		return diff[:i+1]
	}
	return nil
}

// Tarball returns GitHub's gzipped tarball of the repo at a commit. The caller closes it.
func (c *Client) Tarball(ctx context.Context, repo, sha string) (io.ReadCloser, error) {
	if c.token == "" {
		return nil, errNoToken
	}
	resp, err := c.tarball.RequestWithContext(ctx, http.MethodGet, fmt.Sprintf("repos/%s/tarball/%s", repo, sha), nil)
	if err != nil {
		return nil, fmt.Errorf("download %s at %s: %w", repo, sha, err)
	}
	return resp.Body, nil
}

// read returns at most limit bytes of a raw response, and whether there was more.
func (c *Client) read(ctx context.Context, client interface {
	RequestWithContext(context.Context, string, string, io.Reader) (*http.Response, error)
}, path string, limit int64) ([]byte, bool, error) {
	resp, err := client.RequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > limit {
		return body[:limit], true, nil
	}
	return body, false, nil
}
