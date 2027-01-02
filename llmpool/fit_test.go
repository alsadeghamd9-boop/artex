package llmpool

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"
)

func fitTestTool(name, desc string) llm.ToolSchema {
	return llm.ToolSchema{
		Name:        name,
		Description: desc,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": strings.Repeat("fetch target ", 20)},
			},
			"required": []any{"url"},
		},
	}
}

func TestFitRequestCountCapKeepsEssentialTools(t *testing.T) {
	tools := []llm.ToolSchema{
		fitTestTool("Read", "read a file"),
		fitTestTool("report_finding", "report a finding"),
	}
	for i := 0; i < 300; i++ {
		tools = append(tools, fitTestTool(fmt.Sprintf("Optional_%03d", i), "optional helper"))
	}
	req := llm.CompletionRequest{Tools: tools}
	fitted, changed := FitRequest(req, ToolFit{MaxTools: 128})
	if !changed {
		t.Fatal("changed = false, want true when tools exceed MaxTools")
	}
	if len(fitted.Tools) != 128 {
		t.Fatalf("len(tools) = %d, want 128", len(fitted.Tools))
	}
	if len(req.Tools) != 302 {
		t.Fatalf("FitRequest mutated the original tools slice: len=%d, want 302", len(req.Tools))
	}
	names := map[string]bool{}
	for _, tool := range fitted.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"Read", "report_finding"} {
		if !names[want] {
			t.Errorf("essential tool %s dropped by the count cap", want)
		}
	}
}

func TestFitRequestCompactBeforeDropping(t *testing.T) {
	big := strings.Repeat("long description ", 200)
	req := llm.CompletionRequest{
		System:    []string{"system"},
		Tools:     []llm.ToolSchema{fitTestTool("Read", big), fitTestTool("Optional", big)},
		MaxTokens: 200,
	}
	// Give enough window for the two compacted tools but not the raw ones.
	budget := (1500 - estimatePromptTokens(req)) * 9 / 10
	fitted, changed := FitRequest(req, ToolFit{WindowTokens: 1500})
	if !changed {
		t.Fatal("changed = false, want true for a window that needs compaction")
	}
	if len(fitted.Tools) != 2 {
		t.Fatalf("len(tools) = %d, want both tools kept after compaction", len(fitted.Tools))
	}
	if totalToolTokens(fitted.Tools) > budget {
		t.Fatalf("fitted tools use %d tokens, want <= %d", totalToolTokens(fitted.Tools), budget)
	}
	if utf8.RuneCountInString(fitted.Tools[0].Description) > 241 {
		t.Fatalf("description was not compacted: %d runes", utf8.RuneCountInString(fitted.Tools[0].Description))
	}
	if req.Tools[0].Description != big {
		t.Fatal("FitRequest mutated the original tool description")
	}
	props, _ := fitted.Tools[0].InputSchema["properties"].(map[string]any)
	urlProp, _ := props["url"].(map[string]any)
	if urlProp == nil || urlProp["type"] != "string" {
		t.Fatalf("schema structure was not preserved: %#v", fitted.Tools[0].InputSchema)
	}
	if desc, _ := urlProp["description"].(string); utf8.RuneCountInString(desc) > 241 {
		t.Fatalf("property description was not compacted: %d runes", utf8.RuneCountInString(desc))
	}
}

func TestFitRequestWindowDropsLowPriorityTools(t *testing.T) {
	tools := []llm.ToolSchema{fitTestTool("Optional", "optional helper")}
	for i := 0; i < 40; i++ {
		tools = append(tools, fitTestTool(fmt.Sprintf("Optional_%02d", i), strings.Repeat("helper ", 20)))
	}
	tools = append(tools, fitTestTool("Read", "read a file"))
	req := llm.CompletionRequest{
		System:    []string{"sys"},
		Messages:  []llm.Message{llm.UserText("inspect www.sd.zain.com headers and ports")},
		Tools:     tools,
		MaxTokens: 200,
	}
	fitted, _ := FitRequest(req, ToolFit{WindowTokens: 600})
	budget := (600 - estimatePromptTokens(req)) * 9 / 10
	if totalToolTokens(fitted.Tools) > budget {
		t.Fatalf("fitted tools use %d tokens, want <= %d", totalToolTokens(fitted.Tools), budget)
	}
	found := false
	for _, tool := range fitted.Tools {
		if tool.Name == "Read" {
			found = true
		}
	}
	if !found {
		t.Fatal("essential tool Read was dropped while fitting the window")
	}
	if len(fitted.Tools) >= len(tools) {
		t.Fatalf("len(tools) = %d, want fewer than %d", len(fitted.Tools), len(tools))
	}
}

type fitTestProv struct {
	reqs   []llm.CompletionRequest
	reject func(req llm.CompletionRequest) error
	events []llm.StreamEvent
}

func (p *fitTestProv) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.reqs = append(p.reqs, req)
	return func(yield func(llm.StreamEvent, error) bool) {
		if p.reject != nil {
			if err := p.reject(req); err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
		}
		evs := p.events
		if len(evs) == 0 {
			evs = []llm.StreamEvent{{Type: llm.SETextDelta, Text: "ok"}}
		}
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (p *fitTestProv) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.reqs = append(p.reqs, req)
	if p.reject != nil {
		if err := p.reject(req); err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}}, "end_turn", llm.Usage{}, nil
}

func TestFittingProviderRetriesCountLimitWithParsedLimit(t *testing.T) {
	tools := make([]llm.ToolSchema, 0, 120)
	for i := 0; i < 120; i++ {
		tools = append(tools, fitTestTool(fmt.Sprintf("Tool_%03d", i), "helper"))
	}
	inner := &fitTestProv{
		reject: func(req llm.CompletionRequest) error {
			if len(req.Tools) > 64 {
				return errors.New(`groq: status 400: {"error":{"message":"'tools' : maximum number of items is 64"}}`)
			}
			return nil
		},
	}
	prov := WithToolFit(inner, ToolFit{MaxTools: 128})
	text, err := drain(prov.Stream(context.Background(), llm.CompletionRequest{Tools: tools}))
	if err != nil {
		t.Fatalf("stream err = %v, want success after retry", err)
	}
	if text != "ok" {
		t.Fatalf("text = %q, want ok", text)
	}
	if len(inner.reqs) != 2 {
		t.Fatalf("calls = %d, want 2", len(inner.reqs))
	}
	if got := len(inner.reqs[0].Tools); got != 120 {
		t.Fatalf("first call tools = %d, want 120 (128 cap not exceeded)", got)
	}
	if got := len(inner.reqs[1].Tools); got != 64 {
		t.Fatalf("second call tools = %d, want 64 (parsed from error)", got)
	}
}

func TestFittingProviderRetriesRequestTooLargeByCompaction(t *testing.T) {
	big := strings.Repeat("long description ", 100)
	tools := make([]llm.ToolSchema, 0, 12)
	for i := 0; i < 12; i++ {
		tools = append(tools, fitTestTool(fmt.Sprintf("Tool_%02d", i), big))
	}
	inner := &fitTestProv{
		reject: func(req llm.CompletionRequest) error {
			if totalToolTokens(req.Tools) > 2000 {
				return errors.New("cloudflare: status 413: Request too large (error 3006)")
			}
			return nil
		},
	}
	prov := WithToolFit(inner, ToolFit{MaxTools: 128})
	_, err := drain(prov.Stream(context.Background(), llm.CompletionRequest{Tools: tools}))
	if err != nil {
		t.Fatalf("stream err = %v, want success after shrinking", err)
	}
	if len(inner.reqs) != 2 {
		t.Fatalf("calls = %d, want 2", len(inner.reqs))
	}
	second := inner.reqs[1]
	if totalToolTokens(second.Tools) > 2000 {
		t.Fatalf("second call tools = %d tokens, want <= 2000", totalToolTokens(second.Tools))
	}
	for _, tool := range second.Tools {
		if utf8.RuneCountInString(tool.Description) > 221 {
			t.Fatalf("tool %s description not compacted: %d runes", tool.Name, utf8.RuneCountInString(tool.Description))
		}
	}
}

func TestFittingProviderParsesTPMLimitFrom429(t *testing.T) {
	tools := make([]llm.ToolSchema, 0, 60)
	for i := 0; i < 60; i++ {
		tools = append(tools, fitTestTool(fmt.Sprintf("Tool_%02d", i), "helper"))
	}
	inner := &fitTestProv{
		reject: func(req llm.CompletionRequest) error {
			if totalToolTokens(req.Tools) > 460 {
				return errors.New("groq: status 429: Request too large for model on tokens per minute (TPM): Limit 512, Requested 2048")
			}
			return nil
		},
	}
	prov := WithToolFit(inner, ToolFit{MaxTools: 128})
	_, err := drain(prov.Stream(context.Background(), llm.CompletionRequest{Tools: tools}))
	if err != nil {
		t.Fatalf("stream err = %v, want success after fitting the TPM limit", err)
	}
	if len(inner.reqs) != 2 {
		t.Fatalf("calls = %d, want 2", len(inner.reqs))
	}
	if got := totalToolTokens(inner.reqs[1].Tools); got > 460 {
		t.Fatalf("second call tools = %d tokens, want <= 460 (fit to Limit 512 with 10%% margin)", got)
	}
}

func TestFittingProviderDoesNotRetryAfterOutput(t *testing.T) {
	// Reject after yielding events: a provider that yields then errors.
	after := &emitThenFailProv{err: errors.New("status 413: Request too large")}
	prov := WithToolFit(after, ToolFit{MaxTools: 128})
	got, err := drainWithText(prov.Stream(context.Background(), llm.CompletionRequest{Tools: []llm.ToolSchema{fitTestTool("Read", "read")}}))
	if err == nil {
		t.Fatal("err = nil, want the provider error")
	}
	if got != "partial" {
		t.Fatalf("text = %q, want partial output preserved", got)
	}
	if after.calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retry after output was emitted)", after.calls)
	}
}

type emitThenFailProv struct {
	calls int
	err   error
}

func (p *emitThenFailProv) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.calls++
	return func(yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SEMessageStart}, nil) {
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "partial"}, nil) {
			return
		}
		yield(llm.StreamEvent{}, p.err)
	}
}

func (p *emitThenFailProv) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls++
	return llm.Message{}, "", llm.Usage{}, p.err
}

func drainWithText(seq iter.Seq2[llm.StreamEvent, error]) (string, error) {
	var sb strings.Builder
	for ev, err := range seq {
		if err != nil {
			return sb.String(), err
		}
		if ev.Type == llm.SETextDelta {
			sb.WriteString(ev.Text)
		}
	}
	return sb.String(), nil
}

func TestFittingProviderCompleteRetriesAndRecordsSingleStart(t *testing.T) {
	tools := make([]llm.ToolSchema, 0, 120)
	for i := 0; i < 120; i++ {
		tools = append(tools, fitTestTool(fmt.Sprintf("Tool_%03d", i), "helper"))
	}
	inner := &fitTestProv{
		events: []llm.StreamEvent{{Type: llm.SEMessageStart}, {Type: llm.SETextDelta, Text: "ok"}, {Type: llm.SEMessageStop}},
		reject: func(req llm.CompletionRequest) error {
			if len(req.Tools) > 64 {
				return errors.New(`status 400: 'tools': maximum number of items is 64`)
			}
			return nil
		},
	}
	prov := WithToolFit(inner, ToolFit{MaxTools: 128})
	starts := 0
	var text strings.Builder
	for ev, err := range prov.Stream(context.Background(), llm.CompletionRequest{Tools: tools}) {
		if err != nil {
			t.Fatalf("stream err = %v", err)
		}
		if ev.Type == llm.SEMessageStart {
			starts++
		}
		if ev.Type == llm.SETextDelta {
			text.WriteString(ev.Text)
		}
	}
	if starts != 1 || text.String() != "ok" {
		t.Fatalf("starts=%d text=%q, want 1 start and ok", starts, text.String())
	}
	if len(inner.reqs) != 2 {
		t.Fatalf("stream calls = %d, want 2", len(inner.reqs))
	}
	msg, _, _, err := prov.Complete(context.Background(), llm.CompletionRequest{Tools: tools})
	if err != nil || msg.Text() != "ok" {
		t.Fatalf("Complete = %q, %v; want ok, nil", msg.Text(), err)
	}
	if len(inner.reqs) != 4 {
		t.Fatalf("total calls after Complete = %d, want 4 (2 stream + 2 complete)", len(inner.reqs))
	}
}

func TestErrorClassificationForToolAndRequestSize(t *testing.T) {
	cases := []struct {
		name     string
		err      string
		toolSize bool
		reqSize  bool
		maxTools int
		tokenLim int
	}{
		{
			name:     "groq max tool items",
			err:      `groq: status 400: {"error":{"message":"'tools' : maximum number of items is 128"}}`,
			toolSize: true, reqSize: true, maxTools: 128,
		},
		{
			name:     "groq too large TPM 429",
			err:      "groq: status 429: Request too large for model `llama` on tokens per minute (TPM): Limit 12000, Requested 52000.",
			toolSize: false, reqSize: true, tokenLim: 12000,
		},
		{
			name:    "cloudflare 413",
			err:     "status 413: Request too large",
			reqSize: true,
		},
		{
			name:     "context length is not tool routing",
			err:      "status 400: maximum context length is 8192 tokens",
			toolSize: false, reqSize: true, tokenLim: 8192,
		},
		{name: "ordinary 400", err: "status 400: malformed JSON body", toolSize: false, reqSize: false},
		{name: "ordinary 429", err: "status 429: Rate limit exceeded", toolSize: false, reqSize: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := errors.New(tc.err)
			if got := IsToolSizeError(err); got != tc.toolSize {
				t.Errorf("IsToolSizeError = %v, want %v", got, tc.toolSize)
			}
			if got := IsRequestSizeError(err); got != tc.reqSize {
				t.Errorf("IsRequestSizeError = %v, want %v", got, tc.reqSize)
			}
			if got := parseErrorMaxTools(err); got != tc.maxTools {
				t.Errorf("parseErrorMaxTools = %d, want %d", got, tc.maxTools)
			}
			if got := parseErrorTokenLimit(err); got != tc.tokenLim {
				t.Errorf("parseErrorTokenLimit = %d, want %d", got, tc.tokenLim)
			}
		})
	}
}
