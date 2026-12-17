package review

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bluekeyes/go-gitdiff/gitdiff"
)

// A review package is the folder claude runs in. HeadDir and BaseDir hold the repository at the
// PR's head and at its merge base. packDir holds what the api writes about the change. The PR's
// code is unpacked under HeadDir only, so it can't write the other two.
const (
	HeadDir = "head"
	BaseDir = "base"
	packDir = "review"
)

// The api's files in packDir.
const (
	diffFile    = "diff.patch"
	changedFile = "changed_files.txt"
	intentFile  = "intent.json"
)

const (
	// maxDescription and maxCommitMessage are how much of the PR's texts go in the package, in
	// characters. A bot's description can be 30 KB of release notes.
	maxDescription   = 20_000
	maxCommitMessage = 2_000
)

// htmlComment matches what GitHub hides in a PR's description: the maintainer never sees it, so
// the AI must not either. An unclosed comment hides the rest.
var htmlComment = regexp.MustCompile(`(?s)<!--.*?(-->|$)`)

// lockFiles and vendoredDirs are generated or copied from elsewhere: nobody reviews their lines.
var (
	lockFiles = []string{"go.sum", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "poetry.lock",
		"uv.lock", "cargo.lock", "gemfile.lock", "composer.lock"}
	vendoredDirs = []string{"vendor", "node_modules", "third_party"}
)

// fileDiff is one file's part of a diff.
type fileDiff struct {
	path, old      string // old is the earlier path of a renamed file
	status         string // A, M, D or R
	added, removed int
	binary         bool
	text           string
}

// excluded says why the file's lines are left out of the review, or "".
func (f fileDiff) excluded() string {
	lower := strings.ToLower(f.path)
	dirs := strings.Split(path.Dir(lower), "/")
	switch {
	case f.binary:
		return "binary"
	case slices.Contains(lockFiles, path.Base(lower)), strings.HasSuffix(lower, ".min.js"), strings.HasSuffix(lower, ".min.css"):
		return "generated"
	case slices.ContainsFunc(vendoredDirs, func(d string) bool { return slices.Contains(dirs, d) }):
		return "vendored"
	}
	return ""
}

// splitDiff cuts a git diff into its files.
func splitDiff(diff string) []fileDiff {
	var out []fileDiff
	for part := range diffParts(diff) {
		f := fileDiff{status: "M", text: part}
		// A part that doesn't parse is kept, under the path of its header: a/old b/new.
		header, _, _ := strings.Cut(part, "\n")
		if _, name, ok := strings.Cut(header, " b/"); ok {
			f.path = name
		}
		if files, _, err := gitdiff.Parse(strings.NewReader(part)); err == nil && len(files) == 1 {
			p := files[0]
			f.path, f.binary = p.NewName, p.IsBinary
			switch {
			case p.IsDelete:
				f.path, f.status = p.OldName, "D"
			case p.IsNew:
				f.status = "A"
			case p.IsRename:
				f.old, f.status = p.OldName, "R"
			}
			for _, h := range p.TextFragments {
				f.added += int(h.LinesAdded)
				f.removed += int(h.LinesDeleted)
			}
		}
		out = append(out, f)
	}
	return out
}

// diffParts yields each file's part of a git diff, from its "diff --git" line.
func diffParts(diff string) func(yield func(string) bool) {
	const header = "diff --git "
	return func(yield func(string) bool) {
		start := -1
		if strings.HasPrefix(diff, header) {
			start = 0
		}
		for at := 0; ; {
			i := strings.Index(diff[at:], "\n"+header)
			if i < 0 {
				break
			}
			next := at + i + 1
			if start >= 0 && !yield(diff[start:next]) {
				return
			}
			start, at = next, next
		}
		if start >= 0 {
			yield(diff[start:])
		}
	}
}

// packFiles returns the api's files of a review package, by name: the list of changed files, the
// diff without the excluded files, and the PR's texts.
func packFiles(pr PR) (map[string]string, error) {
	var list, diff strings.Builder
	line := 1
	for _, f := range splitDiff(pr.Diff) {
		name := f.path
		if f.old != "" {
			name += " (was " + f.old + ")"
		}
		if why := f.excluded(); why != "" {
			fmt.Fprintf(&list, "excluded (%s) %s +%d -%d %s\n", why, f.status, f.added, f.removed, name)
			continue
		}
		fmt.Fprintf(&list, "%s +%d -%d %s:%d %s\n", f.status, f.added, f.removed, diffFile, line, name)
		diff.WriteString(f.text)
		line += strings.Count(f.text, "\n")
		if !strings.HasSuffix(f.text, "\n") {
			diff.WriteString("\n")
			line++
		}
	}
	if pr.DiffTruncated {
		fmt.Fprintf(&list, "The diff is too large to download in full: the files after this point are missing from this list and from %s.\n", diffFile)
	}
	commits := make([]string, 0, len(pr.Commits))
	for _, m := range pr.Commits {
		commits = append(commits, cut(m, maxCommitMessage))
	}
	intent, err := json.MarshalIndent(map[string]any{
		"title":          pr.Title,
		"description":    cut(strings.TrimSpace(htmlComment.ReplaceAllString(pr.Body, "")), maxDescription),
		"commitMessages": commits,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return map[string]string{changedFile: list.String(), diffFile: diff.String(), intentFile: string(intent) + "\n"}, nil
}

// cut shortens s to max characters, and says how many it left out.
func cut(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return fmt.Sprintf("%s\n[cut: %d more characters]", string(r[:max]), len(r)-max)
}

// WritePack writes the api's files of a review package under dir. The repository at the head and
// at the base are unpacked next to them, in HeadDir and BaseDir.
func WritePack(dir string, pr PR) error {
	files, err := packFiles(pr)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, packDir), 0o755); err != nil {
		return err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, packDir, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}
