package llmpool

import (
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// Install the request fitter on the recorder so every provider built through
// llmrec (profile cache, env configuration, pool members, side questions) gets
// its tool catalogue fitted, without changing each provider construction site.
func init() {
	llmrec.WrapProvider = func(inner llm.Provider, format llm.Format, contextWindowK int) llm.Provider {
		window := 0
		if contextWindowK > 0 {
			window = contextWindowK * 1000
		}
		return WithToolFit(inner, ToolFitFor(format, "", window))
	}
}

// ToolFit caps the tool catalogue of one request for a provider profile.
//
// A zero ToolFit disables fitting (legacy behavior). MaxTools is a hard count
// cap (many OpenAI-compatible providers reject more than 128 tools). WindowTokens
// is the profile's token budget for prompt + output reserve + tool schemas; when
// it is positive, tools are compacted and, if needed, dropped by priority so the
// request can fit a small-context/free-tier model instead of failing outright.
type ToolFit struct {
	MaxTools     int
	WindowTokens int
}

// ToolFitFor derives the default fit for a provider endpoint. windowTokens is
// the profile's configured context window in tokens, or 0 when it is unknown.
func ToolFitFor(format llm.Format, baseURL string, windowTokens int) ToolFit {
	f := ToolFit{}
	if windowTokens > 0 {
		f.WindowTokens = windowTokens
	}
	switch strings.ToLower(string(format)) {
	case "openai", "openai-responses", "ollama":
		// OpenAI Chat Completions and compatible gateways cap tool definitions
		// at 128; Groq enforces this with HTTP 400.
		f.MaxTools = 128
	}
	host := ""
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	switch {
	case host == "api.groq.com", strings.HasSuffix(host, ".groq.com"),
		host == "api.cloudflare.com", strings.HasSuffix(host, ".api.cloudflare.com"):
		if f.MaxTools == 0 || f.MaxTools > 128 {
			f.MaxTools = 128
		}
	}
	return f
}

// Tools that must stay available whenever any tool can be sent: without them
// the agent cannot read files, run commands, fetch URLs or report results.
var essentialToolTier = map[string]bool{
	// Norma harness primitives.
	"Read": true, "Write": true, "Edit": true, "MultiEdit": true,
	"Bash": true, "LS": true, "Grep": true, "Glob": true,
	"WebFetch": true, "WebSearch": true, "Task": true, "Todo": true,
	"SearchExtraTools": true, "ExecuteExtraTool": true,
	"Sleep": true, "Monitor": true,
	// Shell session tools.
	"ShellStart": true, "ShellSend": true, "ShellRead": true, "ShellStop": true,
	// ARTEX traffic / HTTP primitives.
	"RawHTTP": true, "RaceHTTP": true, "traffic_state_twin": true,
	"traffic_signals": true, "py_exec": true,
	// Results and memory.
	"record_fact": true, "report_finding": true, "insert_assets": true,
	"graph_overview": true, "node_detail": true, "list_findings": true,
	"add_intent": true, "steer_work": true, "ask_operator": true,
	"goal_met": true, "prove_goal": true, "update_goal": true,
	"add_task_scope": true, "task_brief": true, "list_untested_assets": true,
}

// Core ARTEX tools that should survive longer than optional/specialised tools
// when the budget is tight.
var coreToolTier = map[string]bool{
	"list_assets": true, "list_goals": true, "get_worker_output": true,
	"get_worker_trace": true, "lease_status": true, "wait_for_lease": true,
	"renew_lease": true, "set_intent": true, "list_intents": true,
	"get_intent": true, "verify_graphql": true, "verify_jwt_oidc": true,
	"verify_sqli": true, "verify_timing": true, "AuthMatrix": true,
	"source_full": true, "source_read": true, "source_search": true,
	"update_task_scope": true, "get_task_scope": true, "query_assets": true,
}

// WithToolFit wraps inner so every request is fitted to fit before it is sent.
// When the provider still rejects the request because the tool catalogue or the
// overall request is too large, and no output has been emitted yet, the wrapper
// retries with a progressively smaller/compacted catalogue (up to 3 times).
func WithToolFit(inner llm.Provider, fit ToolFit) llm.Provider {
	if inner == nil || (fit.MaxTools <= 0 && fit.WindowTokens <= 0) {
		return inner
	}
	return &fittingProvider{inner: inner, fit: fit}
}

const maxToolShrinkRetries = 3

type fittingProvider struct {
	inner llm.Provider
	fit   ToolFit
}

func (p *fittingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if len(req.Tools) == 0 {
			for ev, err := range p.inner.Stream(ctx, req) {
				if !yield(ev, err) {
					return
				}
			}
			return
		}
		fit := p.fit
		fitted, _ := FitRequest(req, fit)
		for attempt := 0; ; attempt++ {
			emitted := false
			var held []llm.StreamEvent
			var failed error
			for ev, err := range p.inner.Stream(ctx, fitted) {
				if err != nil {
					failed = err
					break
				}
				if !emitted && ev.Type == llm.SEMessageStart {
					held = append(held, ev)
					continue
				}
				emitted = true
				for _, h := range held {
					if !yield(h, nil) {
						return
					}
				}
				held = nil
				if !yield(ev, nil) {
					return
				}
			}
			if failed == nil {
				for _, h := range held {
					if !yield(h, nil) {
						return
					}
				}
				return
			}
			if emitted || ctx.Err() != nil || attempt >= maxToolShrinkRetries || !IsRequestSizeError(failed) {
				yield(llm.StreamEvent{}, failed)
				return
			}
			next, nextFit, ok := shrinkRequest(req, fit, failed, attempt+1)
			if !ok {
				yield(llm.StreamEvent{}, failed)
				return
			}
			slog.Warn("[llmpool] request/tool catalogue too large for provider, retrying with a smaller one",
				"attempt", attempt+1, "tools_before", len(req.Tools), "tools_after", len(next.Tools))
			fitted, fit = next, nextFit
		}
	}
}

func (p *fittingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if len(req.Tools) == 0 {
		return p.inner.Complete(ctx, req)
	}
	fit := p.fit
	fitted, _ := FitRequest(req, fit)
	for attempt := 0; ; attempt++ {
		msg, sr, usage, err := p.inner.Complete(ctx, fitted)
		if err == nil {
			return msg, sr, usage, nil
		}
		if ctx.Err() != nil || attempt >= maxToolShrinkRetries || !IsRequestSizeError(err) {
			return msg, sr, usage, err
		}
		next, nextFit, ok := shrinkRequest(req, fit, err, attempt+1)
		if !ok {
			return msg, sr, usage, err
		}
		slog.Warn("[llmpool] request/tool catalogue too large for provider, retrying with a smaller one",
			"attempt", attempt+1, "tools_before", len(req.Tools), "tools_after", len(next.Tools))
		fitted, fit = next, nextFit
	}
}

// FitRequest returns req with its tool catalogue fitted to fit. It never edits
// req.Tools in place. changed reports whether anything was removed or compacted.
func FitRequest(req llm.CompletionRequest, fit ToolFit) (llm.CompletionRequest, bool) {
	if len(req.Tools) == 0 || (fit.MaxTools <= 0 && fit.WindowTokens <= 0) {
		return req, false
	}
	query := queryText(req)
	tools := req.Tools
	changed := false
	if fit.MaxTools > 0 && len(tools) > fit.MaxTools {
		tools = pickTools(tools, fit.MaxTools, query)
		changed = true
	}
	if fit.WindowTokens > 0 {
		budget := toolTokenBudget(req, fit.WindowTokens)
		if totalToolTokens(tools) > budget {
			compact := compactToolDescriptions(tools, 240)
			if totalToolTokens(compact) <= budget {
				tools = compact
			} else {
				tools = selectToolsByBudget(compact, budget, query)
			}
			changed = true
		}
	}
	if !changed {
		return req, false
	}
	out := req
	out.Tools = tools
	return out, true
}

// shrinkRequest builds the next, more aggressive attempt after the provider
// rejected the previous request as too large. Round 1..3 compacts and halves the
// catalogue, then keeps only the highest-priority tools, then drops tools.
func shrinkRequest(orig llm.CompletionRequest, base ToolFit, err error, round int) (llm.CompletionRequest, ToolFit, bool) {
	fit := base
	if n := parseErrorMaxTools(err); n > 0 {
		if fit.MaxTools == 0 || n < fit.MaxTools {
			fit.MaxTools = n
		}
	}
	if n := parseErrorTokenLimit(err); n > 0 {
		if fit.WindowTokens == 0 || n < fit.WindowTokens {
			fit.WindowTokens = n
		}
	}
	if round >= 3 {
		out := orig
		out.Tools = nil
		return out, fit, true
	}
	if round == 2 && fit.WindowTokens > 0 {
		fit.WindowTokens = fit.WindowTokens * 3 / 4
	}
	maxTools := fit.MaxTools
	if round == 1 {
		if n := parseErrorMaxTools(err); n <= 0 {
			half := len(orig.Tools) / 2
			if half < 8 {
				half = 8
			}
			if maxTools == 0 || half < maxTools {
				maxTools = half
			}
		}
	} else {
		if maxTools == 0 || maxTools > 12 {
			maxTools = 12
		}
	}
	chars := 220
	if round == 2 {
		chars = 90
	}
	out := fitCustom(orig, fit, maxTools, chars)
	return out, fit, true
}

// fitCustom applies an explicit count cap and description compaction length on
// top of the token budget in fit.
func fitCustom(req llm.CompletionRequest, fit ToolFit, maxTools, compactChars int) llm.CompletionRequest {
	query := queryText(req)
	tools := req.Tools
	if compactChars > 0 {
		tools = compactToolDescriptions(tools, compactChars)
	}
	if maxTools > 0 && len(tools) > maxTools {
		tools = pickTools(tools, maxTools, query)
	}
	if fit.WindowTokens > 0 {
		budget := toolTokenBudget(req, fit.WindowTokens)
		if totalToolTokens(tools) > budget {
			tools = selectToolsByBudget(tools, budget, query)
		}
	}
	out := req
	out.Tools = tools
	return out
}

func toolRank(name string) int {
	if essentialToolTier[name] {
		return 3
	}
	if coreToolTier[name] {
		return 2
	}
	return 1
}

// pickTools keeps the most important max tools: essential tools first, then
// core tools, then tools whose name/description shares most words with the
// recent conversation. Output keeps the original schema order.
func pickTools(tools []llm.ToolSchema, max int, query string) []llm.ToolSchema {
	if max <= 0 {
		return nil
	}
	if len(tools) <= max {
		return tools
	}
	type candidate struct {
		idx   int
		rank  int
		score int
	}
	cands := make([]candidate, len(tools))
	words := queryWords(query)
	for i, t := range tools {
		r := toolRank(t.Name)
		score := 0
		if r == 1 && len(words) > 0 {
			text := strings.ToLower(t.Name + " " + strings.ReplaceAll(t.Name, "_", " ") + " " + t.Description)
			for _, w := range words {
				if strings.Contains(text, w) {
					score++
				}
			}
		}
		cands[i] = candidate{idx: i, rank: r, score: score}
	}
	// Partial selection sort to avoid pulling in a sort import order dependence.
	chosen := make([]bool, len(tools))
	for n := 0; n < max; n++ {
		best := -1
		for _, c := range cands {
			if chosen[c.idx] {
				continue
			}
			if best < 0 {
				best = c.idx
				continue
			}
			b := cands[best]
			if c.rank > b.rank || (c.rank == b.rank && c.score > b.score) ||
				(c.rank == b.rank && c.score == b.score && c.idx < b.idx) {
				best = c.idx
			}
		}
		if best < 0 {
			break
		}
		chosen[best] = true
	}
	out := make([]llm.ToolSchema, 0, max)
	for i, t := range tools {
		if chosen[i] {
			out = append(out, t)
		}
	}
	return out
}

// selectToolsByBudget greedily keeps tools in priority order while their real
// serialized size stays inside budget, preserving original schema order.
func selectToolsByBudget(tools []llm.ToolSchema, budget int, query string) []llm.ToolSchema {
	if budget <= 0 {
		return nil
	}
	type candidate struct {
		idx    int
		rank   int
		score  int
		tokens int
	}
	words := queryWords(query)
	cands := make([]candidate, len(tools))
	for i, t := range tools {
		r := toolRank(t.Name)
		score := 0
		if r == 1 && len(words) > 0 {
			text := strings.ToLower(t.Name + " " + strings.ReplaceAll(t.Name, "_", " ") + " " + t.Description)
			for _, w := range words {
				if strings.Contains(text, w) {
					score++
				}
			}
		}
		cands[i] = candidate{idx: i, rank: r, score: score, tokens: toolTokens(t)}
	}
	chosen := make([]bool, len(tools))
	used := 0
	for {
		best := -1
		for _, c := range cands {
			if chosen[c.idx] || used+c.tokens > budget {
				continue
			}
			if best < 0 {
				best = c.idx
				continue
			}
			b := cands[best]
			if c.rank > b.rank || (c.rank == b.rank && c.score > b.score) ||
				(c.rank == b.rank && c.score == b.score && c.idx < b.idx) {
				best = c.idx
			}
		}
		if best < 0 {
			break
		}
		chosen[best] = true
		used += cands[best].tokens
	}
	out := make([]llm.ToolSchema, 0, len(tools))
	for i, t := range tools {
		if chosen[i] {
			out = append(out, t)
		}
	}
	return out
}

func queryText(req llm.CompletionRequest) string {
	var b strings.Builder
	start := len(req.Messages) - 4
	if start < 0 {
		start = 0
	}
	for _, m := range req.Messages[start:] {
		for _, blk := range m.Content {
			if blk.Text != "" {
				b.WriteString(blk.Text)
				b.WriteByte(' ')
			}
			if b.Len() >= 4096 {
				return b.String()
			}
		}
	}
	return b.String()
}

func queryWords(query string) []string {
	query = strings.ToLower(query)
	words := strings.FieldsFunc(query, func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_'
	})
	seen := map[string]bool{}
	out := make([]string, 0, 32)
	for _, w := range words {
		if len(w) < 3 || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) >= 48 {
			break
		}
	}
	return out
}

// toolTokenBudget is the token space left for tool schemas after the system
// prompt, messages and max_tokens reserve, with a 10% safety margin.
func toolTokenBudget(req llm.CompletionRequest, windowTokens int) int {
	if windowTokens <= 0 {
		return 0
	}
	base := estimatePromptTokens(req)
	budget := (windowTokens - base) * 9 / 10
	if budget < 0 {
		return 0
	}
	return budget
}

// estimatePromptTokens estimates system + messages + max_tokens without tools.
func estimatePromptTokens(req llm.CompletionRequest) int {
	n := 0
	for _, s := range req.System {
		n += len(s)
	}
	for _, m := range req.Messages {
		n += blocksLen(m.Content)
	}
	if req.MaxTokens > 0 {
		n += req.MaxTokens * 7 / 2
	}
	return n * 2 / 7
}

func totalToolTokens(tools []llm.ToolSchema) int {
	total := 0
	for _, t := range tools {
		total += toolTokens(t)
	}
	return total
}

func toolTokens(t llm.ToolSchema) int {
	raw, err := json.Marshal(t)
	if err != nil {
		return (len(t.Name) + len(t.Description) + len(t.InputSchema)*120) * 2 / 7
	}
	return (len(raw)+8)*2/7 + 8
}

// compactToolDescriptions copies tools with their prose descriptions shortened
// to at most max runes. Schema structure, property names, types, required lists
// and enums are preserved, so tool calls stay valid.
func compactToolDescriptions(tools []llm.ToolSchema, max int) []llm.ToolSchema {
	if max <= 0 {
		return tools
	}
	out := make([]llm.ToolSchema, len(tools))
	for i, t := range tools {
		nt := t
		nt.Description = truncateText(t.Description, max)
		if t.InputSchema != nil {
			if v, ok := compactSchemaValue(t.InputSchema, max).(map[string]any); ok {
				nt.InputSchema = v
			}
		}
		out[i] = nt
	}
	return out
}

func compactSchemaValue(v any, max int) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if s, ok := val.(string); ok && strings.EqualFold(k, "description") {
				out[k] = truncateText(s, max)
				continue
			}
			out[k] = compactSchemaValue(val, max)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = compactSchemaValue(val, max)
		}
		return out
	default:
		return v
	}
}

func truncateText(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	if max <= 1 {
		return string(runes[:max])
	}
	return string(runes[:max-1]) + "…"
}

var (
	toolSizeMarkers = []string{
		"tools too large", "tool too large", "tools are too large", "tool is too large",
		"tool definitions are too large", "tool schemas are too large", "tool schema is too large",
		"too many tools", "too many functions",
		"reduce the number of tools", "reduce tools", "reducing the number of tools",
		"maximum number of items", "tool definitions", "tools limit", "tool limit",
		"number of tools exceeds", "number of functions exceeds",
	}
	requestSizeMarkers = []string{
		"request too large", "request is too large", "request entity too large",
		"payload too large", "too large for model", "request exceeds",
		"exceeds the maximum", "maximum context length", "context_length_exceeded",
		"prompt is too long", "input is too long",
	}
)

// IsToolSizeError reports whether err explicitly blames the tool catalogue:
// too many tools, tool schema too large, or similar. It is strict enough to be
// used for routing decisions.
func IsToolSizeError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "tool") && !strings.Contains(s, "function") {
		return false
	}
	switch statusOf(err) {
	case 0, 400, 413, 422:
	default:
		return false
	}
	for _, m := range toolSizeMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// IsRequestSizeError reports whether err says the whole request (tools, prompt
// or token budget) is too large for this provider/model. Free-tier providers
// return this as 400, 413, 422, or 429 ("Request too large ... tokens per minute").
func IsRequestSizeError(err error) bool {
	if err == nil {
		return false
	}
	if IsToolSizeError(err) {
		return true
	}
	s := strings.ToLower(err.Error())
	matched := false
	for _, m := range requestSizeMarkers {
		if strings.Contains(s, m) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	switch statusOf(err) {
	case 0, 400, 413, 422, 429:
		return true
	}
	return false
}

var (
	reMaxToolsLimit = regexp.MustCompile(`(?i)(?:maximum number of items is|maximum of|up to)\s*(\d+)(?:\s*(?:tools|functions))?`)
	reTokenLimit    = []*regexp.Regexp{
		regexp.MustCompile(`(?i)limit\s*(?:is|of|=|:)?\s*(\d+)\s*,?\s*requested`),
		regexp.MustCompile(`(?i)maximum context length is\s*(\d+)`),
		regexp.MustCompile(`(?i)context length(?: is| of)?\s*(\d+)\s*tokens`),
		regexp.MustCompile(`(?i)limit(?:ed)?\s+to\s+(\d+)\s*tokens`),
		regexp.MustCompile(`(?i)maximum of\s+(\d+)\s*tokens`),
		regexp.MustCompile(`(?i)limit\s+(\d+)\s*tokens`),
	}
)

// parseErrorMaxTools extracts an explicit tool-count limit from the provider
// error text, e.g. "'tools': maximum number of items is 128".
func parseErrorMaxTools(err error) int {
	if err == nil {
		return 0
	}
	s := strings.ToLower(err.Error())
	if !strings.Contains(s, "tool") && !strings.Contains(s, "function") {
		return 0
	}
	if !strings.Contains(s, "maximum") && !strings.Contains(s, "up to") {
		return 0
	}
	m := reMaxToolsLimit.FindStringSubmatch(s)
	if len(m) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// parseErrorTokenLimit extracts an explicit token limit from the provider error
// text, e.g. "Limit 12000, Requested 52000" or "maximum context length is 8192".
func parseErrorTokenLimit(err error) int {
	if err == nil {
		return 0
	}
	s := err.Error()
	for _, re := range reTokenLimit {
		m := re.FindStringSubmatch(s)
		if len(m) < 2 {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		if n > 0 {
			return n
		}
	}
	return 0
}
