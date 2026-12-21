package breaking

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/duxet/dcum/internal/compose"
)

// event is a server-sent event of a streamed message.
type event struct {
	name string
	data any
}

// turn returns the events of a streamed message with the given content
// blocks, each a text block if it's a string, or else a tool_use block with
// the given input.
func turn(stopReason string, blocks ...any) []event {
	events := []event{{"message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
			"content": []any{}, "stop_reason": nil,
			"usage": map[string]any{"input_tokens": 1000, "output_tokens": 1},
		},
	}}}
	for i, b := range blocks {
		if text, ok := b.(string); ok {
			events = append(events,
				event{"content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "text", "text": ""}}},
				event{"content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": text}}},
			)
		} else {
			input, _ := json.Marshal(b)
			events = append(events,
				event{"content_block_start", map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", i), "name": "report", "input": map[string]any{}}}},
				event{"content_block_delta", map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}}},
			)
		}
		events = append(events, event{"content_block_stop", map[string]any{"type": "content_block_stop", "index": i}})
	}
	delta := map[string]any{"stop_reason": stopReason, "stop_sequence": nil}
	if stopReason == "refusal" {
		delta["stop_details"] = map[string]any{"type": "refusal", "category": "cyber", "explanation": "It looked risky."}
	}
	return append(events,
		event{"message_delta", map[string]any{"type": "message_delta", "delta": delta, "usage": map[string]any{"output_tokens": 200}}},
		event{"message_stop", map[string]any{"type": "message_stop"}},
	)
}

// fakeClaude answers each request to the Messages API with the next of
// turns, and records the requests.
type fakeClaude struct {
	mu       sync.Mutex
	turns    [][]event
	requests []map[string]any
	headers  []http.Header
	status   int // answer every request with this status, if set
}

func (f *fakeClaude) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.headers = append(f.headers, r.Header.Clone())
	status := f.status
	var events []event
	if len(f.turns) > 0 {
		events, f.turns = f.turns[0], f.turns[1:]
	}
	f.mu.Unlock()

	if status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		data, _ := json.Marshal(e.data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.name, data)
	}
}

func newTestAnalyzer(t *testing.T, fake *fakeClaude) *Analyzer {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	a := newAnalyzer(newClaude("claude-opus-5-5", "", option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)),
		filepath.Join(t.TempDir(), "cache.json"))
	a.setup = func(path, service string) (string, error) {
		return service + ":\n  image: traefik:v2.11.2\n", nil
	}
	a.findNotes = func(context.Context, Request) Notes {
		return Notes{Source: "https://github.com/traefik/traefik", Releases: []Release{{Tag: "v3.0.0", URL: "https://github.com/traefik/traefik/releases/tag/v3.0.0", Body: "Removed the v2 syntax."}}}
	}
	return a
}

var testRequest = Request{Image: "traefik", From: "v2.11.2", To: "v3.0.0", Service: "proxy", File: "/srv/compose.yaml"}

var breakingReport = map[string]any{
	"risk":    "breaking",
	"summary": "The v2 router syntax this service uses is gone.",
	"findings": []any{map[string]any{
		"change": "v3.0.0 removed the v2 syntax.",
		"impact": "The traefik.http.routers labels use HostRegexp with v2 syntax.",
		"action": "Rewrite the rules before upgrading.",
		"source": "https://github.com/traefik/traefik/releases/tag/v3.0.0",
	}},
	"sources": []any{"https://github.com/traefik/traefik/releases/tag/v3.0.0"},
}

func TestCheckContinuesPausedTurnsAndCaches(t *testing.T) {
	fake := &fakeClaude{turns: [][]event{
		turn("pause_turn", "Looking for the migration guide."),
		turn("tool_use", breakingReport),
	}}
	a := newTestAnalyzer(t, fake)

	report, err := a.Check(context.Background(), testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if report.Risk != RiskBreaking || len(report.Findings) != 1 || report.Findings[0].Action != "Rewrite the rules before upgrading." {
		t.Errorf("unexpected report: %+v", report)
	}
	if report.Model != "claude-opus-5-5" || report.InputTokens != 2000 || report.OutputTokens != 400 {
		t.Errorf("expected the model and the tokens of both requests, got %s, %d and %d", report.Model, report.InputTokens, report.OutputTokens)
	}

	if len(fake.requests) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(fake.requests))
	}
	first := fake.requests[0]
	if first["model"] != "claude-opus-5-5" || first["fallbacks"] != "default" {
		t.Errorf("expected claude-opus-5-5 with default fallbacks, got model %v and fallbacks %v", first["model"], first["fallbacks"])
	}
	if beta := fake.headers[0].Get("anthropic-beta"); !strings.Contains(beta, "server-side-fallback-2026-07-01") {
		t.Errorf("expected the fallback beta header, got %q", beta)
	}
	var toolTypes []string
	for _, tool := range first["tools"].([]any) {
		m := tool.(map[string]any)
		toolTypes = append(toolTypes, fmt.Sprint(m["type"], "/", m["name"], "/", m["strict"]))
	}
	if got := strings.Join(toolTypes, " "); got != "web_search_20260318/web_search/<nil> web_fetch_20260318/web_fetch/<nil> <nil>/report/true" {
		t.Errorf("unexpected tools: %s", got)
	}
	text := fmt.Sprint(first["messages"])
	for _, want := range []string{"Current version: v2.11.2", "New version: v3.0.0", "image: traefik:v2.11.2", "Removed the v2 syntax.", "releases/tag/v3.0.0"} {
		if !strings.Contains(text, want) {
			t.Errorf("expected %q in the prompt: %s", want, text)
		}
	}
	// The paused turn goes back as it was, with no message after it.
	messages := fake.requests[1]["messages"].([]any)
	if len(messages) != 2 || messages[1].(map[string]any)["role"] != "assistant" {
		t.Errorf("expected the prompt and the paused turn, got %v", messages)
	}

	// The same update of the same definition comes from the cache, also
	// after starting again.
	if _, err := a.Check(context.Background(), testRequest); err != nil {
		t.Fatal(err)
	}
	again := newAnalyzer(newClaude("claude-opus-5-5", "", option.WithBaseURL("http://127.0.0.1:1")), a.cache.path)
	again.setup, again.findNotes = a.setup, a.findNotes
	cached, err := again.Check(context.Background(), testRequest)
	if err != nil || cached.Summary != report.Summary {
		t.Errorf("expected the cached report, got %+v, %v", cached, err)
	}
	if len(fake.requests) != 2 {
		t.Errorf("expected no more requests, got %d", len(fake.requests))
	}
	// A changed definition is checked again.
	a.setup = func(path, service string) (string, error) { return "changed", nil }
	a.Check(context.Background(), testRequest) // the fake has no answer left
	if len(fake.requests) == 2 {
		t.Error("expected a new request for a changed definition")
	}
}

func TestCheckAsksForTheReport(t *testing.T) {
	fake := &fakeClaude{turns: [][]event{
		turn("end_turn", "Nothing here affects this service."),
		turn("tool_use", map[string]any{"risk": "none", "summary": "Nothing affects it.", "findings": []any{}, "sources": []any{}}),
	}}
	a := newTestAnalyzer(t, fake)

	report, err := a.Check(context.Background(), testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if report.Risk != RiskNone {
		t.Errorf("expected risk none, got %+v", report)
	}
	messages := fake.requests[1]["messages"].([]any)
	if len(messages) != 3 || !strings.Contains(fmt.Sprint(messages[2]), "Call the report tool") {
		t.Errorf("expected the answer and a request for the report, got %v", messages)
	}
}

func TestCheckErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		fake *fakeClaude
		want string
	}{
		{"refusal", &fakeClaude{turns: [][]event{turn("refusal")}}, "Claude declined to review this update: It looked risky."},
		{"no report", &fakeClaude{turns: [][]event{turn("end_turn", "Hm."), turn("end_turn", "Hm.")}}, "Claude didn't report its findings"},
		{"cut off", &fakeClaude{turns: [][]event{turn("max_tokens", "...")}}, "cut off"},
		{"unknown risk", &fakeClaude{turns: [][]event{turn("tool_use", map[string]any{"risk": "maybe", "summary": "", "findings": []any{}, "sources": []any{}})}}, `unknown risk "maybe"`},
		{"credentials", &fakeClaude{status: http.StatusUnauthorized}, "ANTHROPIC_API_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAnalyzer(t, tc.fake)
			_, err := a.Check(context.Background(), testRequest)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("expected an error with %q, got %v", tc.want, err)
			}
			if _, statErr := os.Stat(a.cache.path); statErr == nil {
				t.Error("expected failed checks not to be cached")
			}
		})
	}
}

func TestPromptWithoutNotes(t *testing.T) {
	p := prompt(testRequest, "proxy: {}\n", Notes{Source: "https://github.com/traefik/traefik", Problem: "GitHub answered 403 Forbidden"})
	if !strings.Contains(p, "The project's source is https://github.com/traefik/traefik.") || !strings.Contains(p, "403 Forbidden") {
		t.Errorf("expected the source and the problem in the prompt:\n%s", p)
	}
	p = prompt(testRequest, "proxy: {}\n", Notes{})
	if !strings.Contains(p, "doesn't say where its source is") {
		t.Errorf("expected the prompt to say there's no source:\n%s", p)
	}
}

func TestFallbacksOnlyForModelsThatHaveThem(t *testing.T) {
	fake := &fakeClaude{turns: [][]event{turn("tool_use", breakingReport)}}
	a := newTestAnalyzer(t, fake)
	a.model.(*claude).model = "claude-haiku-4-5"
	if _, err := a.Check(context.Background(), testRequest); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.requests[0]["fallbacks"]; ok || strings.Contains(fake.headers[0].Get("anthropic-beta"), "fallback") {
		t.Errorf("expected no fallbacks for claude-haiku-4-5, got %v", fake.requests[0]["fallbacks"])
	}
}

func TestCacheKeysOfModels(t *testing.T) {
	keys := map[string]bool{}
	for _, m := range []model{
		newClaude("claude-opus-5-5", ""),
		newClaude("claude-sonnet-5-5", ""),
		newClaude("claude-opus-5-5", "https://gateway.example.com"),
		newOpenAI("claude-opus-5-5", "", ""),
		newOpenAI("qwen3", "http://localhost:11434/v1", ""),
		newOpenAI("qwen3", "http://localhost:1234/v1", ""),
	} {
		keys[newAnalyzer(m, "").cacheKey(testRequest, "proxy: {}\n")] = true
	}
	if len(keys) != 6 {
		t.Errorf("expected each model to have its own cache keys, got %d keys for 6 models", len(keys))
	}
}

func TestNewAnalyzer(t *testing.T) {
	if _, err := NewAnalyzer(Options{Provider: "gemini", Model: "x"}); err == nil || !strings.Contains(err.Error(), `unknown provider "gemini"`) {
		t.Errorf("expected an error for an unknown provider, got %v", err)
	}
	if _, err := NewAnalyzer(Options{Provider: ProviderOpenAI}); err == nil {
		t.Error("expected an error without a model")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	a, err := NewAnalyzer(Options{Provider: ProviderOpenAI, Model: "qwen3", BaseURL: "http://localhost:11434/v1/"})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := a.model.(*openAI); !ok || m.baseURL != "http://localhost:11434/v1" {
		t.Errorf("expected an OpenAI-compatible model at http://localhost:11434/v1, got %#v", a.model)
	}
	a, err = NewAnalyzer(Options{Model: "claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := a.model.(*claude); !ok {
		t.Errorf("expected Claude by default, got %#v", a.model)
	}
}

func TestPromptHasTheChangelogLink(t *testing.T) {
	want := "The changelog link of the service, for the new version, is https://traefik.io/changes/3."
	for name, notes := range map[string]Notes{
		"with releases": {Changelog: "https://traefik.io/changes/3", Source: "https://github.com/traefik/traefik", Releases: []Release{{Tag: "v3.0.0"}}},
		"alone":         {Changelog: "https://traefik.io/changes/3"},
	} {
		if p := prompt(testRequest, "proxy: {}\n", notes); !strings.Contains(p, want) {
			t.Errorf("%s: expected the changelog link in the prompt:\n%s", name, p)
		}
	}
	if p := prompt(testRequest, "proxy: {}\n", Notes{}); strings.Contains(p, "changelog link") {
		t.Errorf("expected no changelog link without one:\n%s", p)
	}
}

func TestRequestForLinksTheChangelogOfTheNewVersion(t *testing.T) {
	const releases = "https://github.com/immich-app/immich/releases/tag/v${major}.${minor}.${patch}"
	for name, tc := range map[string]struct {
		labels map[string]string
		want   string
	}{
		"changelog":   {map[string]string{"wud.link.changelog": releases}, "https://github.com/immich-app/immich/releases/tag/v1.120.0"},
		"template":    {map[string]string{"wud.link.template": releases}, "https://github.com/immich-app/immich/releases/tag/v1.120.0"},
		"no label":    {nil, ""},
		"not a page":  {map[string]string{"wud.link.changelog": "file:///etc/passwd"}, ""},
		"wrong usage": {map[string]string{"wud.link.changelog": "https://example.com/${version}"}, ""},
	} {
		img := compose.ContainerImage{ServiceName: "immich", CurrentVersion: "v1.110.0", NewVersion: "v1.120.0", Labels: tc.labels}
		if got := RequestFor(img).Changelog; got != tc.want {
			t.Errorf("%s: got changelog %q, want %q", name, got, tc.want)
		}
	}
}
