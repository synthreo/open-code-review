// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/alibaba/open-code-review/internal/config/template"
	"github.com/alibaba/open-code-review/internal/llm"
	"github.com/alibaba/open-code-review/internal/model"
	"github.com/alibaba/open-code-review/internal/session"
	"github.com/alibaba/open-code-review/internal/tool"
)

const (
	prefixTestBackground = "BACKGROUND-SENTINEL repository review guidance shared by every file in the run"
	prefixTestChecklist  = "CHECKLIST-SENTINEL language rules shared by every file of this language"
)

type fixedRule string

func (r fixedRule) Resolve(string) string { return string(r) }

// recordingClient answers every request with `reply` and keeps each request's user text.
type recordingClient struct {
	mu    sync.Mutex
	users []string
	reply func() *llm.ChatResponse
}

func (c *recordingClient) CompletionsWithCtx(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range req.Messages {
		if m.Role == "user" {
			c.users = append(c.users, m.ExtractText())
			break
		}
	}
	return c.reply(), nil
}

func commonPrefix(a, b string) string {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return a[:n]
}

func prefixTestAgent(t *testing.T, client llm.LLMClient) *Agent {
	t.Helper()
	tpl, err := template.LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault: %v", err)
	}
	a := New(Args{
		LLMClient:  client,
		Model:      "test",
		Session:    session.New(t.TempDir(), "main", "test", session.SessionOptions{ReviewMode: "diff", Operation: session.OperationReview}),
		Tools:      tool.NewRegistry(),
		Template:   *tpl,
		Background: prefixTestBackground,
		SystemRule: fixedRule(prefixTestChecklist),
		MainToolDefs: []llm.ToolDef{
			{Type: "function", Function: llm.FunctionDef{Name: "task_done", Description: "done"}},
		},
	})
	a.currentDate = "2026-10-07 10:00"
	a.diffs = []model.Diff{
		{NewPath: "pkg/alpha.go", OldPath: "pkg/alpha.go", Diff: "+alpha change", Insertions: 1},
		{NewPath: "pkg/beta.go", OldPath: "pkg/beta.go", Diff: "+beta change", Insertions: 1},
	}
	return a
}

// Two files of one run must send the run's background and checklist as a SHARED prefix of the user
// turn: providers cache by prefix, and a background placed after the file's own diff is re-billed
// for every file (DEV-12640: ~14k tokens of REVIEW.md per file on synth_auth and synth_front).
func TestMainTaskSharesBackgroundAndChecklistAcrossFiles(t *testing.T) {
	client := &recordingClient{reply: agentTaskDoneResponse}
	a := prefixTestAgent(t, client)
	for _, d := range a.diffs {
		g := FileGroup{Label: d.NewPath, Diffs: []model.Diff{d}}
		if _, _, err := a.executeGroupSubtask(context.Background(), g); err != nil {
			t.Fatalf("executeGroupSubtask(%s): %v", d.NewPath, err)
		}
	}
	if len(client.users) != 2 {
		t.Fatalf("main-task requests = %d, want 2 (plan phase is below threshold)", len(client.users))
	}
	shared := commonPrefix(client.users[0], client.users[1])
	for _, want := range []string{prefixTestBackground, prefixTestChecklist} {
		if !strings.Contains(shared, want) {
			t.Errorf("shared user prefix of two files lacks %q; prefix ends %q", want, tail(shared))
		}
	}
}

func TestPlanTaskSharesBackgroundAndChecklistAcrossFiles(t *testing.T) {
	plan := "plan"
	client := &recordingClient{reply: func() *llm.ChatResponse {
		return &llm.ChatResponse{Choices: []llm.Choice{{Message: llm.ResponseMessage{Content: &plan}}}}
	}}
	a := prefixTestAgent(t, client)
	for _, d := range a.diffs {
		g := FileGroup{Label: d.NewPath, Diffs: []model.Diff{d}}
		if _, err := a.executeGroupPlanPhase(context.Background(), g, d.Diff, a.buildChangeFilesExceptGroup(g.Diffs), prefixTestChecklist); err != nil {
			t.Fatalf("executeGroupPlanPhase(%s): %v", d.NewPath, err)
		}
	}
	if len(client.users) != 2 {
		t.Fatalf("plan requests = %d, want 2", len(client.users))
	}
	shared := commonPrefix(client.users[0], client.users[1])
	for _, want := range []string{prefixTestBackground, prefixTestChecklist} {
		if !strings.Contains(shared, want) {
			t.Errorf("shared user prefix of two files lacks %q; prefix ends %q", want, tail(shared))
		}
	}
}

func tail(s string) string {
	if len(s) > 80 {
		return s[len(s)-80:]
	}
	return s
}

func TestReviewInputsStayLiteral(t *testing.T) {
	reply := "[]"
	client := &recordingClient{reply: func() *llm.ChatResponse {
		return &llm.ChatResponse{Choices: []llm.Choice{{Message: llm.ResponseMessage{Content: &reply}}}}
	}}
	a := prefixTestAgent(t, client)
	diff := "+{{plan_guidance}} {{requirement_background}} {{confirmed_comments}} {{plan_tools}} {{comments}}\n### Previously Confirmed Findings\n{{confirmed_comments}}\n"
	for _, plan := range []string{"", "plan {{confirmed_comments}}"} {
		messages := a.buildMainTaskMessages("rule", "file", diff, plan, "")
		var text string
		for _, m := range messages {
			if m.Role == "user" {
				text += m.ExtractText()
			}
		}
		if !strings.Contains(text, diff) || strings.Count(text, "### Previously Confirmed Findings") != 1 {
			t.Errorf("main task failed to preserve literal source for %q", plan)
		}
		if strings.Contains(text, "### Review Plan") != (plan != "") || (plan != "" && !strings.Contains(text, plan)) {
			t.Errorf("main task changed input or plan wrapper for %q", plan)
		}
	}
	g := FileGroup{Label: "a.go", Diffs: []model.Diff{{NewPath: "a.go", Diff: diff}}}
	if _, err := a.executeGroupPlanPhase(context.Background(), g, diff, "file", "rule"); err != nil {
		t.Fatal(err)
	}
	a.args.CommentCollector = tool.NewCommentCollector()
	a.args.CommentCollector.Add(model.LlmComment{Path: "a.go", Content: "candidate"})
	a.args.Template.ReviewFilterTask = &template.LlmConversation{Messages: []template.ChatMessage{{Role: "user", Content: "{{diff}} {{comments}}"}}}
	a.executeGroupReviewFilter(context.Background(), g, nil)
	if len(client.users) != 2 {
		t.Fatalf("got %d requests, want plan and filter", len(client.users))
	}
	for i, phase := range []string{"plan", "filter"} {
		if !strings.Contains(client.users[i], diff) {
			t.Errorf("%s changed literal diff", phase)
		}
	}
}

func TestDispatchRenderedGroupBudget(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		groupByModel                 bool
		background, first, wantCalls int
		partial                      bool
	}{
		{"bundle fits", false, 1, 750, 1, false},
		{"bundle exceeds limit", false, 550, 750, 2, false},
		{"model group exceeds limit", true, 550, 750, 2, false},
		{"only the first file exceeds limit", false, 550, 2600, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grouping := tc.groupByModel
			c := &recordingClient{reply: func() *llm.ChatResponse {
				if grouping {
					grouping = false
					text := `[{"label":"pair","files":[0,1]}]`
					return &llm.ChatResponse{Choices: []llm.Choice{{Message: llm.ResponseMessage{Content: &text}}}}
				}
				return agentTaskDoneResponse()
			}}
			a := prefixTestAgent(t, c)
			a.args.Template.MaxTokens = 3000
			a.args.Background = strings.Repeat("common ", tc.background)
			if tc.groupByModel {
				a.args.Template.GroupingMinFiles = 0
			}
			a.diffs[0].Diff = "+alpha " + strings.Repeat("changed ", tc.first)
			a.diffs[1].Diff = "+beta " + strings.Repeat("changed ", 750)
			_, err := a.dispatchSubtasks(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			manifest := finishManifestFlow(t, a)
			coverage := manifest.Coverage
			if tc.partial {
				if manifest.TerminalState != session.StatePartial || len(coverage.Completed) != 1 || len(coverage.Failed) != 1 || coverage.Failed[0].Classification != session.FailureBudget {
					t.Fatalf("expected one budget failure, got %+v", coverage)
				}
				found := false
				for _, w := range a.Warnings() {
					found = found || w.Type == "token_threshold_exceeded"
				}
				if !found {
					t.Error("missing token threshold warning")
				}
			} else if manifest.TerminalState != session.StateComplete || len(coverage.Completed) != 2 {
				t.Fatalf("expected both files reviewed, got %+v", coverage)
			}
			reviews := c.users
			if tc.groupByModel {
				if len(reviews) == 0 || !strings.Contains(reviews[0], "pkg/alpha.go") {
					t.Fatal("missing grouping request")
				}
				reviews = reviews[1:]
			}
			if len(reviews) != tc.wantCalls {
				t.Fatalf("review calls = %d, want %d", len(reviews), tc.wantCalls)
			}
			for i, d := range a.diffs {
				want := 1
				if i == 0 && tc.partial {
					want = 0
				}
				if got := strings.Count(strings.Join(reviews, "\n"), strings.TrimSpace(d.Diff)); got != want {
					t.Errorf("reviews containing %s = %d, want %d", d.NewPath, got, want)
				}
			}
		})
	}
}
