package review

import (
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	ok := Request{PRID: "PR_1", Model: "sonnet", Effort: "medium", TokenCap: 500_000}
	tests := []struct {
		name string
		edit func(*Request)
		err  string
	}{
		{"valid", func(*Request) {}, ""},
		{"no PR", func(r *Request) { r.PRID = "" }, "prId"},
		{"unknown model", func(r *Request) { r.Model = "gpt" }, "unknown model"},
		{"unknown effort", func(r *Request) { r.Effort = "extreme" }, "unknown effort"},
		{"cap too low", func(r *Request) { r.TokenCap = 1 }, "token cap"},
		{"cap too high", func(r *Request) { r.TokenCap = 50_000_000 }, "token cap"},
		{"context too long", func(r *Request) { r.Context = strings.Repeat("x", 10_001) }, "context"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := ok
			tt.edit(&r)
			err := r.Validate()
			if (tt.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("Validate() = %v, want error containing %q", err, tt.err)
			}
		})
	}
}

// The report's prompt explains every value its schema allows, and has the maintainer's context
// only when there is one.
func TestReportPrompt(t *testing.T) {
	p := ReportPrompt("")
	if strings.Contains(p, "Context from the maintainer") {
		t.Error("the context section is there without context")
	}
	for _, kind := range AttentionKinds {
		if !strings.Contains(p, "- "+kind+": ") {
			t.Errorf("the prompt doesn't explain the attention kind %q", kind)
		}
	}
	for field, levels := range briefLevels {
		for _, want := range append([]string{"- " + field + ": "}, levels...) {
			if !strings.Contains(p, want) {
				t.Errorf("the prompt doesn't explain %q of the brief's %s", want, field)
			}
		}
	}
	for severity := range severityLabels {
		if !strings.Contains(p, severity) {
			t.Errorf("the prompt doesn't name the severity %q", severity)
		}
	}
	if p := ReportPrompt("Focus on retries."); !strings.Contains(p, "Context from the maintainer (trusted):\nFocus on retries.\n") {
		t.Errorf("the user's context is missing:\n%s", p)
	}
}
