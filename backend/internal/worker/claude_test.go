package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gwenneg/nodsure/backend/internal/review"
)

// hang, as the last line of a run of the fake claude, makes it hang after its output, as a long
// run would.
const hang = "hang"

// fakeClaude writes a script that plays claude's two runs of a review: the review, then its report
// when called with --resume. Each run saves its arguments and its prompt (args.find, prompt.find,
// args.report, prompt.report), then prints its stream-json lines.
func fakeClaude(t *testing.T, find, report []string) Claude {
	dir := t.TempDir()
	for step, lines := range map[string][]string{"find": find, "report": report} {
		if n := len(lines); n > 0 && lines[n-1] == hang {
			lines = lines[:n-1]
			if err := os.WriteFile(filepath.Join(dir, step+".hang"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, step+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\nstep=find\ncase \"$*\" in *--resume*) step=report;; esac\n" +
		"echo \"$@\" > " + dir + "/args.$step\ncat > " + dir + "/prompt.$step\ncat " + dir + "/$step.jsonl\n" +
		"if [ -e " + dir + "/$step.hang ]; then exec sleep 30; fi\n"
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return Claude{Bin: bin, Env: []string{"PATH=" + os.Getenv("PATH")}, Timeout: 10 * time.Second,
		ProgressEvery: 50 * time.Millisecond}
}

// The review as /code-review prints it, and a plain answer.
const (
	reviewText = "2 findings (1 nit):\n\n1. `a.go:3`: Retries never stop.\n\n   Failure scenario: The server is down.\n\n" +
		"2. Nit `head/b.go:1`: The log names the wrong file.\n\n   Failure scenario: Any error."
	plainText = "Here is my own review."
)

const (
	initOK     = `{"type":"system","subtype":"init","apiKeySource":"none"}`
	initAPIKey = `{"type":"system","subtype":"init","apiKeySource":"ANTHROPIC_API_KEY"}`
	// /code-review runs in a fork: claude says it starts one, then sends each turn of the fork
	// that calls a tool, as a message.
	fork = `{"type":"system","subtype":"task_started","description":"/code-review"}`
	// m1 counts 100+50+10 = 160 tokens (cache reads are not counted). claude repeats a message's
	// usage for each of its content blocks, so m1 appears twice.
	m1a = `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Looking at the diff."}],"usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":9000,"output_tokens":10,"output_tokens_details":{"thinking_tokens":4}}}}`
	m1b = `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use"}],"usage":{"input_tokens":100,"cache_creation_input_tokens":50,"cache_read_input_tokens":9000,"output_tokens":10,"output_tokens_details":{"thinking_tokens":4}}}}`
	m2  = `{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"Done."}],"usage":{"input_tokens":10,"output_tokens":5}}}`
	// m3 is streamed as it's written. Its thinking counts at claude's estimate, 50 tokens, and its
	// text at 2.5 bytes a token: 600 bytes make 240 tokens. Plus 10 of input. When it ends, claude's
	// own count replaces the estimate, here lower: 90 output, of which 20 thinking.
	m3Think = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"","estimated_tokens":50}}}`
	// The last thinking delta has no estimate.
	m3ThinkEnd = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"","estimated_tokens":null}}}`
	m3Start    = `{"type":"stream_event","event":{"type":"message_start","message":{"id":"m3","usage":{"input_tokens":10,"output_tokens":1}}}}`
	m3         = `{"type":"assistant","message":{"id":"m3","content":[{"type":"text","text":"Writing."}],"usage":{"input_tokens":10,"output_tokens":1}}}`
	m3End      = `{"type":"stream_event","event":{"type":"message_delta","usage":{"input_tokens":10,"output_tokens":90,"output_tokens_details":{"thinking_tokens":20}}}}`
	// A new session's count by model is the review's: 100+50+400 = 550 tokens. The run's own usage
	// is empty: it leaves the fork out.
	findUsage = `"total_cost_usd":0.5,"usage":{"input_tokens":0,"output_tokens":0},` +
		`"modelUsage":{"sonnet":{"inputTokens":100,"cacheCreationInputTokens":50,"cacheReadInputTokens":9000,"outputTokens":400,"thinkingTokens":300}}`
	// The report's own usage is 10+20+100 = 130 tokens. Its cost and its count by model are the
	// session's, with the review: 400+100 of output.
	reportUsage = `"total_cost_usd":0.75,"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"output_tokens":100,"output_tokens_details":{"thinking_tokens":30}},` +
		`"modelUsage":{"sonnet":{"inputTokens":110,"cacheCreationInputTokens":70,"cacheReadInputTokens":9000,"outputTokens":500,"thinkingTokens":330}}`
	// The same from a claude that counts each run alone.
	reportUsageAlone = `"total_cost_usd":0.25,"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"output_tokens":100,"output_tokens_details":{"thinking_tokens":30}},` +
		`"modelUsage":{"sonnet":{"inputTokens":10,"cacheCreationInputTokens":20,"outputTokens":100,"thinkingTokens":30}}`
	// The report copies the review's findings. Its first file is from the package's folder, and
	// its second from the root of a repository that has a head folder of its own.
	report = `{"findings":[{"file":"head/a.go","line":3,"severity":"important","summary":"Retries never stop.","failure_scenario":"The server is down."},` +
		`{"file":"head/b.go","line":1,"severity":"nit","summary":"The log names the wrong file.","failure_scenario":"Any error."}],` +
		`"summary":"Please stop the retries.","attention":[{"kind":"unsure","title":"Retry budget","detail":"Is 5 enough?","path":"a.go"}],` +
		`"brief":{"explain":"It retries.","risk":{"level":"low","reason":"Small."}}}`
	// The same with its second finding reworded.
	reportReworded = `{"findings":[{"file":"a.go","line":3,"severity":"important","summary":"Retries never stop.","failure_scenario":"The server is down."},` +
		`{"file":"head/b.go","line":1,"severity":"nit","summary":"The log is wrong.","failure_scenario":"Any error."}],` +
		`"summary":"","attention":[],"brief":{"explain":"It retries."}}`
)

// result is a run's last event: its answer and its usage, with the report when there is one.
func result(text, usage, structured string) string {
	quoted, _ := json.Marshal(text)
	line := `{"type":"result","subtype":"success","is_error":false,"result":` + string(quoted) + "," + usage
	if structured != "" {
		line += `,"structured_output":` + structured
	}
	return line + "}"
}

// m3Text is 300 characters of m3's text.
var m3Text = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` +
	strings.Repeat("abc ", 75) + `"}}}`

// usageOf returns the usage of a review: its tokens by kind and its cost, 0 for none.
func usageOf(input, cacheWrite, cacheRead, output, thinking int, cost float64) *review.Usage {
	u := &review.Usage{Input: input, CacheWrite: cacheWrite, CacheRead: cacheRead, Output: output, Thinking: thinking}
	if cost != 0 {
		u.CostUSD = &cost
	}
	return u
}

func TestRun(t *testing.T) {
	job := review.Job{ID: 1, Model: "sonnet", Effort: "medium", SessionID: "s", Prompt: "/code-review medium review/diff.patch", ReportPrompt: "Write the report."}
	never := func(context.Context, int) (bool, error) { return false, nil }
	// The review's run, whole, and what it used. The fork's turns count 160 tokens until the result.
	find := []string{initOK, fork, m1a, m1b, result(reviewText, findUsage, "")}
	m1Usage, findOnly := usageOf(100, 50, 9000, 10, 4, 0), usageOf(100, 50, 9000, 400, 300, 0.5)
	both := func(cost float64) *review.Usage { return usageOf(110, 70, 9000, 500, 330, cost) }
	drafts := &review.Drafts{Main: "Please stop the retries.", Comments: []review.Comment{
		{Path: "a.go", Line: 3, Side: review.SideRight, Body: "[Important] Retries never stop.\n\nFailure scenario: The server is down."},
		{Path: "head/b.go", Line: 1, Side: review.SideRight, Body: "[Nit] The log names the wrong file.\n\nFailure scenario: Any error."}}}
	done := review.Outcome{Status: review.StatusDone, Result: reviewText, Tokens: 680, Drafts: drafts, Usage: both(0.75), Brief: &review.Brief{
		Explain: "It retries.", Risk: review.Indicator{Level: "low", Reason: "Small."}},
		Attention: []review.Attention{{Kind: review.KindUnsure, Title: "Retry budget", Detail: "Is 5 enough?", Path: "a.go", Source: review.SourceModel}}}
	const noDrafts = ": no comments were drafted for GitHub"
	defer func(n int) { maxLine = n }(maxLine)
	maxLine = 1 << 10
	long := `{"type":"user","content":"` + strings.Repeat("a", 2<<10) + `"}`
	tests := []struct {
		name     string
		find     []string
		report   []string // nil when the review must end before its report
		cap      int
		progress Report
		timeout  time.Duration // 0 for the default
		shutdown bool          // the worker is stopped during the run
		want     review.Outcome
	}{
		{"done", find, []string{initOK, m2, result("{...}", reportUsage, report)}, 1000, never, 0, false, done},
		{"done, with a claude that counts each run alone", find, []string{initOK, m2, result("{...}", reportUsageAlone, report)}, 1000, never, 0, false, done},
		// Events claude already sent before being stopped are still counted.
		{"API key instead of the subscription", []string{initAPIKey, m1a, hang}, nil, 1000, never, 0, false,
			review.Outcome{Status: review.StatusFailed, Result: "Looking at the diff.", Tokens: 160, Usage: m1Usage,
				Error: `stopped: claude was not using the subscription token (apiKeySource "ANTHROPIC_API_KEY")`}},
		{"token cap", []string{initOK, fork, m1a, hang}, nil, 100, never, 0, false,
			review.Outcome{Status: review.StatusCapped, Result: "Looking at the diff.", Error: "stopped at the token cap of 100", Tokens: 160, Usage: m1Usage}},
		// The fork's last turn only counts in the result: the review can end past the cap.
		{"token cap passed when the review ends", find, nil, 500, never, 0, false,
			review.Outcome{Status: review.StatusCapped, Result: reviewText, Tokens: 550, Usage: findOnly,
				Error: "stopped at the token cap of 500, after the review" + noDrafts}},
		// A message counts while claude writes it, so a long one can't run past the cap. The report
		// counts on top of the review's 550 tokens.
		{"token cap while claude writes the report", find, []string{initOK, m3Start, m3Think, m3ThinkEnd, m3Text, m3Text, hang}, 830, never, 0, false,
			review.Outcome{Status: review.StatusCapped, Result: reviewText, Error: "stopped at the token cap of 830", Tokens: 850,
				Usage: usageOf(110, 50, 9000, 690, 350, 0)}},
		{"a message's own count once it ends", find, []string{initOK, m3Start, m3Think, m3Text, m3, m3End, hang}, 1000, cancelAt(650), 0, false,
			review.Outcome{Status: review.StatusCanceled, Result: reviewText, Tokens: 650, Usage: usageOf(110, 50, 9000, 490, 320, 0)}},
		// Cancel is seen while claude prints nothing, as during a long thinking turn.
		{"canceled while claude is silent", []string{initOK, fork, m1a, hang}, nil, 1000, cancelAt(160), 0, false,
			review.Outcome{Status: review.StatusCanceled, Result: "Looking at the diff.", Tokens: 160, Usage: m1Usage}},
		{"timeout", []string{initOK, hang}, nil, 1000, never, time.Second, false,
			review.Outcome{Status: review.StatusFailed, Error: "stopped after 1s"}},
		{"timeout during the report", find, []string{initOK, hang}, 1000, never, time.Second, false,
			review.Outcome{Status: review.StatusFailed, Result: reviewText, Error: "stopped after 1s", Tokens: 550, Usage: usageOf(100, 50, 9000, 400, 300, 0)}},
		{"worker shut down", []string{initOK, hang}, nil, 1000, never, 0, true,
			review.Outcome{Status: review.StatusFailed, Error: "stopped: the worker was shut down"}},
		// claude then blocks writing to the pipe nobody reads.
		{"output line too long", []string{initOK, m1a, long, m2, hang}, nil, 1000, never, 0, false,
			review.Outcome{Status: review.StatusFailed, Result: "Looking at the diff.", Tokens: 160, Usage: m1Usage,
				Error: "stopped: could not read claude's output: bufio.Scanner: token too long"}},
		{"claude fails", []string{initOK, strings.Replace(result("Rate limited.", findUsage, ""), `"is_error":false`, `"is_error":true`, 1)}, nil, 1000, never, 0, false,
			review.Outcome{Status: review.StatusFailed, Error: "Rate limited.", Tokens: 550, Usage: findOnly}},
		{"no answer", []string{initOK, fork, result(" ", findUsage, "")}, nil, 1000, never, 0, false,
			review.Outcome{Status: review.StatusFailed, Error: "claude returned no answer", Tokens: 550, Usage: findOnly}},
		// A claude without /code-review answers in its own way, without a fork.
		{"claude doesn't have the review command", []string{initOK, m2, result(plainText, findUsage, "")}, nil, 1000, never, 0, false,
			review.Outcome{Status: review.StatusFailed, Result: plainText, Tokens: 550, Usage: findOnly,
				Error: "claude didn't run /code-review medium review/diff.patch as its review command: this text is not that review. Check the claude version of the worker"}},
		// Without its report, the review still has its text.
		{"the report isn't in the expected format", find, []string{initOK, m2, result("Here it is.", reportUsage, "")}, 1000, never, 0, false,
			review.Outcome{Status: review.StatusDone, Result: reviewText, Tokens: 680, Usage: both(0.75),
				Error: "claude didn't return the review's report in the expected format" + noDrafts}},
		{"the report is empty", find, []string{initOK, m2, result("{}", reportUsage, "{}")}, 1000, never, 0, false,
			review.Outcome{Status: review.StatusDone, Result: reviewText, Tokens: 680, Usage: both(0.75),
				Error: "claude didn't return the review's report in the expected format" + noDrafts}},
		{"the report fails", find, []string{initOK, strings.Replace(result("Rate limited.", reportUsage, ""), `"is_error":false`, `"is_error":true`, 1)}, 1000, never, 0, false,
			review.Outcome{Status: review.StatusDone, Result: reviewText, Tokens: 680, Usage: both(0.75),
				Error: "the review's report failed (Rate limited.)" + noDrafts}},
		{"the report stops without a result", find, []string{initOK, m2}, 1000, never, 0, false,
			review.Outcome{Status: review.StatusDone, Result: reviewText, Tokens: 565, Usage: usageOf(110, 50, 9000, 405, 300, 0),
				Error: "the review's report failed (claude stopped without a result (<nil>): )" + noDrafts}},
		{"the report changes a finding", find, []string{initOK, result("{...}", reportUsage, reportReworded)}, 1000, never, 0, false,
			review.Outcome{Status: review.StatusDone, Result: reviewText, Tokens: 680, Usage: both(0.75), Brief: &review.Brief{Explain: "It retries."},
				Drafts: &review.Drafts{Comments: drafts.Comments[:1]},
				Error:  "the review's report doesn't match its text: 1 of the report's findings are not in the review word for word, and have no draft comment. Check the draft comments against the review"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claude := fakeClaude(t, tt.find, tt.report)
			if tt.timeout != 0 {
				claude.Timeout = tt.timeout
			}
			j := job
			j.TokenCap, j.Dir = tt.cap, t.TempDir()
			// The package has the repository under head: a.go, and b.go in a head folder of its own.
			for _, file := range []string{"head/a.go", "head/head/b.go"} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(j.Dir, file)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(j.Dir, file), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if tt.shutdown {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx) // as on SIGTERM
				defer time.AfterFunc(time.Second, cancel).Stop()
			}
			start := time.Now()
			got := claude.Run(ctx, j, tt.progress)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Run() = %+v, drafts %+v, usage %+v\nwant %+v", got, got.Drafts, got.Usage, tt.want)
			}
			if time.Since(start) > 5*time.Second {
				t.Error("the run was not stopped: it waited for the fake claude to exit")
			}
			saved := func(name string) string {
				b, _ := os.ReadFile(filepath.Join(filepath.Dir(claude.Bin), name))
				return string(b)
			}
			// The review is a new session, without the schema: with it, /code-review returns no review.
			if args := saved("args.find"); !strings.Contains(args, "--session-id s") || strings.Contains(args, "--json-schema") ||
				saved("prompt.find") != j.Prompt {
				t.Errorf("the review's claude args = %s, prompt %q; want a new session on %q, without a schema", args, saved("prompt.find"), j.Prompt)
			}
			// The report continues that session, with the schema.
			if args := saved("args.report"); tt.report == nil && args != "" {
				t.Errorf("the report was asked for (claude args = %s), want the review to end before", args)
			} else if tt.report != nil && (!strings.Contains(args, "--resume s --json-schema "+review.OutputSchema) || saved("prompt.report") != j.ReportPrompt) {
				t.Errorf("the report's claude args = %s, prompt %q; want the review's session resumed with the schema", args, saved("prompt.report"))
			}
			for _, args := range []string{saved("args.find"), saved("args.report")} {
				// The repo's own settings, hooks and CLAUDE.md must not load: the PR author controls them.
				if args != "" && !strings.Contains(args, "--tools Read,Grep,Glob --permission-mode dontAsk --restricted --safe-mode") {
					t.Errorf("claude args = %s, want --restricted --safe-mode and the read-only tools", args)
				}
				if args != "" && !strings.Contains(args, "--include-partial-messages") {
					t.Errorf("claude args = %s, want the messages streamed as they're written", args)
				}
			}
		})
	}
}

// cancelAt returns a Report that asks to stop on its second call that sees the given token count:
// claude's events were read by then, so only a report made while claude prints nothing can stop
// the run.
func cancelAt(tokens int) Report {
	calls := 0
	return func(_ context.Context, got int) (bool, error) {
		if got == tokens {
			calls++
		}
		return calls >= 2, nil
	}
}

// No API key variable reaches claude, so a review can't be billed to the API.
func TestEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "api-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "auth-token")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "subscription-token")
	env := Env()
	if !slices.Contains(env, "CLAUDE_CODE_OAUTH_TOKEN=subscription-token") {
		t.Errorf("env = %v, want the subscription token", env)
	}
	for _, v := range env {
		if strings.HasPrefix(v, "ANTHROPIC_") {
			t.Errorf("env has %s", v)
		}
	}
}

// When claude exits without a result, the error ends with the last of what it wrote to stderr.
func TestRunWithoutResult(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	script := "#!/bin/sh\nhead -c 10000 /dev/zero | tr '\\0' x >&2\necho ' rate limited' >&2\nexit 3\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := Claude{Bin: bin, Env: []string{"PATH=" + os.Getenv("PATH")}, Timeout: 10 * time.Second, ProgressEvery: time.Second}
	job := review.Job{ID: 1, TokenCap: 1000, Dir: t.TempDir(), Prompt: "review"}
	got := c.Run(t.Context(), job, func(context.Context, int) (bool, error) { return false, nil })
	prefix := "claude stopped without a result (exit status 3): "
	if got.Status != review.StatusFailed || !strings.HasPrefix(got.Error, prefix) || !strings.HasSuffix(got.Error, "x rate limited") ||
		len(got.Error) > len(prefix)+4096 {
		t.Errorf("Run() = %s %.80q... (%d bytes), want failed with the end of stderr, at most 4096 bytes of it", got.Status, got.Error, len(got.Error))
	}
}
