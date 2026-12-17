// Package worker runs reviews with the claude CLI, on jobs it gets from the api.
package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gwenneg/nodsure/backend/internal/review"
)

// Env returns the only environment claude gets. Building it from scratch keeps any API key
// variable (ANTHROPIC_API_KEY, ...) away from claude, so a review can't be billed to the API.
func Env() []string {
	env := []string{"DISABLE_AUTOUPDATER=1"}
	for _, name := range []string{"PATH", "HOME", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR"} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// Claude runs reviews with the claude CLI.
type Claude struct {
	Bin           string        // the claude executable
	Env           []string      // claude's whole environment, see Env
	Timeout       time.Duration // the longest a review may run
	ProgressEvery time.Duration // how often the token count is reported
}

// Report sends the token count to the api and returns whether to stop.
type Report func(ctx context.Context, tokens int) (stop bool, err error)

// usage is claude's token count of one message, or of one run in the result event.
type usage struct {
	Input         int `json:"input_tokens"`
	CacheCreation int `json:"cache_creation_input_tokens"`
	CacheRead     int `json:"cache_read_input_tokens"`
	Output        int `json:"output_tokens"`
	OutputDetails struct {
		Thinking int `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

func (u usage) review() review.Usage {
	return review.Usage{Input: u.Input, CacheWrite: u.CacheCreation, CacheRead: u.CacheRead, Output: u.Output,
		Thinking: u.OutputDetails.Thinking}
}

// event holds the fields used from claude's stream-json output.
type event struct {
	Type         string `json:"type"`
	Subtype      string `json:"subtype"`
	APIKeySource string `json:"apiKeySource"` // in the init event: "none" means the subscription token
	Message      struct {
		ID      string `json:"id"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		// claude sends it when the message starts: the output it counts so far is a few tokens.
		Usage usage `json:"usage"`
	} `json:"message"`
	// In the result event: the run's own count, final. All zeros after /code-review, which runs in a
	// fork the run doesn't count.
	Usage *usage `json:"usage"`
	// In the result event: the session's count by model, forks included.
	ModelUsage map[string]struct {
		Input         int `json:"inputTokens"`
		CacheCreation int `json:"cacheCreationInputTokens"`
		CacheRead     int `json:"cacheReadInputTokens"`
		Output        int `json:"outputTokens"`
		Thinking      int `json:"thinkingTokens"`
	} `json:"modelUsage"`
	// With --include-partial-messages, claude streams each message as it's written.
	Event struct {
		Type    string `json:"type"` // message_start, content_block_delta, message_delta, ...
		Message struct {
			ID    string `json:"id"`
			Usage usage  `json:"usage"`
		} `json:"message"` // in message_start
		Delta struct {
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"` // a tool call's input
			// Thinking comes without its text, but with claude's estimate of this delta's tokens.
			EstimatedTokens *int `json:"estimated_tokens"`
		} `json:"delta"` // in content_block_delta
		Usage *usage `json:"usage"` // in message_delta, when the message ends: claude's final count
	} `json:"event"`

	Result           string          `json:"result"`
	IsError          bool            `json:"is_error"`
	CostUSD          *float64        `json:"total_cost_usd"`    // in the result event, at API list price
	StructuredOutput json.RawMessage `json:"structured_output"` // the report, checked against review.OutputSchema
}

// sessionUsage is the session's count from a result event, or false if claude gave none.
func (e *event) sessionUsage() (review.Usage, bool) {
	var u review.Usage
	for _, m := range e.ModelUsage {
		u.Input += m.Input
		u.CacheWrite += m.CacheCreation
		u.CacheRead += m.CacheRead
		u.Output += m.Output
		u.Thinking += m.Thinking
	}
	return u, len(e.ModelUsage) > 0
}

// runUsage is the run's own count from a result event, or false if claude gave none.
func (e *event) runUsage() (review.Usage, bool) {
	if e.Usage == nil {
		return review.Usage{}, false
	}
	return e.Usage.review(), true
}

// wholeSession says whether a resumed run's result counts the session's earlier runs too, in its
// cost and its count by model. claude 2.1.352 does: the count by model then has more output than
// the run's own.
func (e *event) wholeSession() bool {
	session, ok := e.sessionUsage()
	return ok && e.Usage != nil && session.Output > e.Usage.Output
}

var errTimeout = errors.New("the review took too long")

// bytesPerToken estimates a message's text and tool input while claude writes it. claude's reviews
// measured 2.45 to 2.77 bytes per token: 2.5 counts on the high side, so the cap stops a run early
// rather than late.
const bytesPerToken = 2.5

// message is what one message of claude has used so far.
type message struct {
	usage    review.Usage // claude's final count once the message ended
	bytes    int          // text and tool input written so far, until the message ends
	thinking int          // claude's estimate of the thinking so far, until the message ends
}

// used is the message's usage, with its output estimated until it ends.
func (m message) used() review.Usage {
	u := m.usage
	u.Output = max(u.Output, int(float64(m.bytes)/bytesPerToken)+m.thinking)
	u.Thinking = max(u.Thinking, m.thinking)
	return u
}

// maxLine is the longest line of claude's output the worker reads.
var maxLine = 64 << 20

// Flags are the claude flags of every run in a PR's review package, which the PR author controls:
// the review, and a session continued from it. Read, Grep and Glob are the only tools. --restricted
// ignores the settings files, so the repo's .claude/settings.json can't add hooks (which would run
// commands next to the token) or env, and it keeps the file tools inside the package. --safe-mode
// also ignores the repo's CLAUDE.md, skills, agents and commands.
func Flags(model, effort string) []string {
	return []string{"--model", model, "--effort", effort, "--tools", "Read,Grep,Glob",
		"--permission-mode", "dontAsk", "--restricted", "--safe-mode", "--strict-mcp-config"}
}

// noDrafts ends the note of a review that has its text, but not its report.
const noDrafts = "no comments were drafted for GitHub"

// run is one review: claude's two steps in one session, and what they used.
type run struct {
	claude Claude
	job    review.Job
	cancel context.CancelFunc

	mu                   sync.Mutex         // the progress goroutine reads the usage and may stop the run
	before               review.Usage       // what the steps that ended used
	used                 map[string]message // the current step's messages, by id: claude repeats a message's usage for each content block
	current              string             // the message being written
	text                 string             // the latest text, kept when a run is stopped
	forked               bool               // claude started a fork, as /code-review does
	stopStatus, stopNote string
}

// stop ends the review with a status. The first call wins.
func (r *run) stop(status, note string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopStatus == "" {
		r.stopStatus, r.stopNote = status, note
		r.cancel()
	}
}

// stopped returns the status and note the review was stopped with, or "".
func (r *run) stopped() (status, note string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopStatus, r.stopNote
}

// tokens is what the review used so far.
func (r *run) tokens() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.before.Tokens() + sum(r.used).Tokens()
}

// settle ends a step. claude's own count of it, when it gave one, replaces the messages' counts:
// final for the messages that ended, estimated for the one claude was writing.
func (r *run) settle(final review.Usage, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !ok {
		final = sum(r.used)
	}
	r.before.Input += final.Input
	r.before.CacheWrite += final.CacheWrite
	r.before.CacheRead += final.CacheRead
	r.before.Output += final.Output
	r.before.Thinking += final.Thinking
	r.used, r.current = map[string]message{}, ""
}

// step is how one run of claude ended.
type step struct {
	startErr error
	result   *event // nil when claude stopped without one
	waitErr  error
	stderr   string
}

// step runs claude once in the review's package, with Flags, and counts what it uses.
func (r *run) step(ctx context.Context, prompt string, flags ...string) step {
	args := append([]string{"-p"}, Flags(r.job.Model, r.job.Effort)...)
	args = append(args, "--output-format", "stream-json", "--verbose", "--include-partial-messages")
	cmd := exec.CommandContext(ctx, r.claude.Bin, append(args, flags...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = r.job.Dir, r.claude.Env, strings.NewReader(prompt)
	stderr := &tail{max: 4096}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return step{startErr: err}
	}
	var result *event
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, min(64<<10, maxLine)), maxLine) // the limit is the larger of the two
	for scanner.Scan() {
		var e event
		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
		}
		if e.Type == "system" && e.Subtype == "init" && e.APIKeySource != "none" {
			r.stop(review.StatusFailed, fmt.Sprintf("stopped: claude was not using the subscription token (apiKeySource %q)", e.APIKeySource))
		}
		r.mu.Lock()
		switch e.Type {
		case "system":
			r.forked = r.forked || e.Subtype == "task_started"
		case "stream_event":
			switch ev := e.Event; ev.Type {
			case "message_start":
				r.current = ev.Message.ID
				r.used[r.current] = message{usage: ev.Message.Usage.review()}
			case "content_block_delta":
				m := r.used[r.current]
				m.bytes += len(ev.Delta.Text) + len(ev.Delta.PartialJSON)
				if ev.Delta.EstimatedTokens != nil {
					m.thinking += *ev.Delta.EstimatedTokens
				}
				r.used[r.current] = m
			case "message_delta":
				if ev.Usage != nil {
					r.used[r.current] = message{usage: ev.Usage.review()}
				}
			}
		case "assistant":
			// /code-review's fork isn't streamed as it writes. claude sends its turns that call a
			// tool as messages, with their count, but only when the fork ends (claude 2.1.352). Its
			// last turn, the answer, doesn't come at all: the result's count has it.
			m := r.used[e.Message.ID]
			m.usage = e.Message.Usage.review()
			r.used[e.Message.ID] = m
			for _, block := range e.Message.Content {
				if block.Type == "text" && block.Text != "" {
					r.text = block.Text
				}
			}
		case "result":
			result = &e
		}
		r.mu.Unlock()
		if r.tokens() > r.job.TokenCap {
			r.stop(review.StatusCapped, fmt.Sprintf("stopped at the token cap of %d", r.job.TokenCap))
		}
	}
	if err := scanner.Err(); err != nil {
		// claude would block writing the rest of its output, and Wait would wait for it.
		r.stop(review.StatusFailed, "stopped: could not read claude's output: "+err.Error())
	}
	return step{result: result, waitErr: cmd.Wait(), stderr: stderr.String()}
}

// noResult says why a run of claude ended without a result.
func (r *run) noResult(ctx context.Context, s step) string {
	switch {
	case errors.Is(context.Cause(ctx), errTimeout):
		return "stopped after " + r.claude.Timeout.String()
	case ctx.Err() != nil:
		return "stopped: the worker was shut down"
	case s.startErr != nil:
		return "start claude: " + s.startErr.Error()
	default:
		return fmt.Sprintf("claude stopped without a result (%v): %s", s.waitErr, s.stderr)
	}
}

// Run runs one review in its package, with Flags, as two runs of claude in one session. The first
// is /code-review (job.Prompt): its answer is the review's text. The second asks for the review's
// report (job.ReportPrompt), which gives the draft comments and what the PR's card shows. It can't
// be one run: with a schema, /code-review's fork answers the schema itself and returns no review.
//
// While /code-review runs, claude prints almost nothing (measured with claude 2.1.352): its init
// event, its messages and its count come when it ends. So the token count, the token cap and the
// subscription check act at the end of the first run, then all along the second. Cancel and the
// timeout stop either run at once.
func (c Claude) Run(ctx context.Context, job review.Job, report Report) review.Outcome {
	ctx, cancel := context.WithTimeoutCause(ctx, c.Timeout, errTimeout)
	defer cancel()
	r := &run{claude: c, job: job, cancel: cancel, used: map[string]message{}}

	// Progress goes out on a timer, not on claude's output: claude prints nothing while it writes
	// a long block, such as a long thinking turn, and Cancel must still stop it.
	tick, stopTicking := context.WithCancel(ctx)
	ticking := make(chan struct{})
	go func() {
		defer close(ticking)
		t := time.NewTicker(c.ProgressEvery)
		defer t.Stop()
		for {
			select {
			case <-tick.Done():
				return
			case <-t.C:
			}
			if halt, err := report(tick, r.tokens()); err == nil && halt {
				r.stop(review.StatusCanceled, "")
			}
		}
	}()
	o, cost := r.review(ctx)
	stopTicking()
	<-ticking

	// The tokens are added after, whichever way the review ended.
	u := r.before
	u.CostUSD = cost
	if u != (review.Usage{}) {
		o.Tokens, o.Usage = u.Tokens(), &u
	}
	return o
}

// review runs the two steps. It returns how the review ended, and its cost when claude gave it for
// all the review used.
func (r *run) review(ctx context.Context) (review.Outcome, *float64) {
	find := r.step(ctx, r.job.Prompt, "--session-id", r.job.SessionID)
	// A new session's count by model is this run's, with the fork the run's own count leaves out.
	var cost *float64
	if find.result != nil {
		r.settle(find.result.sessionUsage())
		cost = find.result.CostUSD
	} else {
		r.settle(review.Usage{}, false)
	}
	status, note := r.stopped()
	switch {
	case status != "":
		return review.Outcome{Status: status, Result: r.text, Error: note}, cost
	case find.result == nil:
		return review.Outcome{Status: review.StatusFailed, Result: r.text, Error: r.noResult(ctx, find)}, cost
	case find.result.IsError:
		return review.Outcome{Status: review.StatusFailed, Result: r.text, Error: find.result.Result}, cost
	case strings.TrimSpace(find.result.Result) == "":
		return review.Outcome{Status: review.StatusFailed, Error: "claude returned no answer"}, cost
	case !r.forked:
		// claude answers a command it doesn't have as a plain request, in its own way.
		return review.Outcome{Status: review.StatusFailed, Result: find.result.Result,
			Error: "claude didn't run " + r.job.Prompt + " as its review command: this text is not that review. Check the claude version of the worker"}, cost
	}
	text := find.result.Result
	if r.tokens() > r.job.TokenCap {
		return review.Outcome{Status: review.StatusCapped, Result: text,
			Error: fmt.Sprintf("stopped at the token cap of %d, after the review: %s", r.job.TokenCap, noDrafts)}, cost
	}

	rep := r.step(ctx, r.job.ReportPrompt, "--resume", r.job.SessionID, "--json-schema", review.OutputSchema)
	if rep.result == nil {
		r.settle(review.Usage{}, false)
		cost = nil // what the report used before it stopped has no cost
	} else {
		r.settle(rep.result.runUsage())
		switch {
		case rep.result.CostUSD == nil:
			cost = nil
		case cost != nil && !rep.result.wholeSession():
			total := *cost + *rep.result.CostUSD
			cost = &total
		default:
			cost = rep.result.CostUSD
		}
	}
	// The review is done once it has its text. Without the report it has no draft comments.
	done := func(why string) (review.Outcome, *float64) {
		return review.Outcome{Status: review.StatusDone, Result: text, Error: why + ": " + noDrafts}, cost
	}
	status, note = r.stopped()
	switch {
	case status != "":
		return review.Outcome{Status: status, Result: text, Error: note}, cost
	case rep.result == nil && ctx.Err() != nil:
		return review.Outcome{Status: review.StatusFailed, Result: text, Error: r.noResult(ctx, rep)}, cost
	case rep.result == nil:
		return done("the review's report failed (" + r.noResult(ctx, rep) + ")")
	case rep.result.IsError:
		return done("the review's report failed (" + rep.result.Result + ")")
	}
	var out review.Output
	if err := json.Unmarshal(rep.result.StructuredOutput, &out); err != nil || out.Brief == nil {
		return done("claude didn't return the review's report in the expected format")
	}
	relocate(&out, r.job.Dir)
	drafts, note := out.Drafts(text)
	return review.Outcome{Status: review.StatusDone, Result: text, Error: note, Drafts: &drafts,
		Attention: out.ModelAttention(), Brief: out.Brief}, cost
}

// relocate makes each finding's file a path from the repository root: claude may give it from the
// package's folder, or in full.
func relocate(out *review.Output, dir string) {
	head := filepath.Join(dir, review.HeadDir)
	exists := func(file string) bool {
		_, err := os.Stat(filepath.Join(head, file))
		return err == nil
	}
	for i, f := range out.Findings {
		file := strings.TrimPrefix(strings.TrimPrefix(f.File, head+"/"), "./")
		// A repository may have a head folder of its own: then the path is already from its root.
		if rest, ok := strings.CutPrefix(file, review.HeadDir+"/"); ok && !exists(file) {
			file = rest
		}
		out.Findings[i].File = file
	}
}

func sum(m map[string]message) review.Usage {
	var total review.Usage
	for _, msg := range m {
		u := msg.used()
		total.Input += u.Input
		total.CacheWrite += u.CacheWrite
		total.CacheRead += u.CacheRead
		total.Output += u.Output
		total.Thinking += u.Thinking
	}
	return total
}

// tail keeps the last max bytes written to it.
type tail struct {
	max int
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.TrimSpace(string(t.buf)) }
