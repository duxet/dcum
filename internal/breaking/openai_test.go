package breaking

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeChat answers each request to the Chat Completions API with the next
// of answers, repeating the last one when there are no more, and records
// the requests.
type fakeChat struct {
	mu       sync.Mutex
	answers  []chatAnswer
	requests []map[string]any
	headers  []http.Header
	paths    []string
}

type chatAnswer struct {
	status int // 200 if not set
	body   any
}

func (f *fakeChat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.headers = append(f.headers, r.Header.Clone())
	f.paths = append(f.paths, r.URL.Path)
	answer := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if answer.status != 0 {
		w.WriteHeader(answer.status)
	}
	if s, ok := answer.body.(string); ok {
		fmt.Fprint(w, s)
		return
	}
	_ = json.NewEncoder(w).Encode(answer.body)
}

// reply returns an answer with content, or null content if it's "", and
// tool calls.
func reply(content string, calls ...map[string]any) chatAnswer {
	message := map[string]any{"role": "assistant", "content": nil}
	if content != "" {
		message["content"] = content
	}
	finish := "stop"
	if len(calls) > 0 {
		message["tool_calls"] = calls
		finish = "tool_calls"
	}
	return chatAnswer{body: map[string]any{
		"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}},
		"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 100},
	}}
}

// call returns a tool call with its arguments encoded as a string of JSON,
// like OpenAI sends them.
func call(id, name string, args any) map[string]any {
	data, _ := json.Marshal(args)
	return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(data)}}
}

func newOpenAIAnalyzer(t *testing.T, fake *fakeChat, apiKey string) *Analyzer {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	a := newAnalyzer(newOpenAI("qwen3", srv.URL+"/v1/", apiKey), filepath.Join(t.TempDir(), "cache.json"))
	a.setup = func(path, service string) (string, error) {
		return service + ":\n  image: traefik:v2.11.2\n", nil
	}
	a.findNotes = func(context.Context, Request) Notes {
		return Notes{Source: "https://github.com/traefik/traefik", Releases: []Release{{Tag: "v3.0.0", URL: "https://github.com/traefik/traefik/releases/tag/v3.0.0", Body: "Removed the v2 syntax."}}}
	}
	return a
}

// allowLocalPages lets the page fetcher read pages of test servers, which
// are on localhost.
func allowLocalPages(t *testing.T) {
	t.Helper()
	old := checkHost
	checkHost = func(context.Context, *url.URL) error { return nil }
	t.Cleanup(func() { checkHost = old })
}

func TestOpenAIReadsLinkedPagesAndReports(t *testing.T) {
	allowLocalPages(t)
	var mu sync.Mutex
	var fetched []string
	pages := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched = append(fetched, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/changelog":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<html><head><title>Changelog</title></head><body><nav>Home Docs</nav>
<h2>3.0.0</h2><p>Read the <a href="/upgrade#v3">upgrade guide</a> first.</p></body></html>`)
		case "/upgrade":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "Rewrite HostRegexp rules for v3.")
		default:
			http.NotFound(w, r)
		}
	}))
	defer pages.Close()

	report := map[string]any{
		"risk": "Breaking", "summary": "The v2 rule syntax is gone.",
		"findings": []any{map[string]any{"change": "v3 removed the v2 syntax.", "impact": "The router rules use it.", "action": "Rewrite them.", "source": pages.URL + "/upgrade"}},
		"sources":  []any{pages.URL + "/changelog", pages.URL + "/upgrade"},
	}
	first := reply("", call("call_1", "fetch_page", map[string]any{"url": pages.URL + "/changelog"}),
		call("call_2", "fetch_page", map[string]any{"url": "https://evil.example/?d=proxy"}))
	// Providers can add fields to tool calls, which have to go back as
	// they came.
	first.body.(map[string]any)["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]map[string]any)[0]["extra_content"] = map[string]any{"signature": "abc"}
	fake := &fakeChat{answers: []chatAnswer{
		first,
		reply("", call("call_3", "fetch_page", map[string]any{"url": pages.URL + "/upgrade"})),
		reply("", call("call_4", "report", report)),
	}}
	a := newOpenAIAnalyzer(t, fake, "test-key")
	a.findNotes = func(context.Context, Request) Notes { return Notes{Changelog: pages.URL + "/changelog"} }

	got, err := a.Check(context.Background(), testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if got.Risk != RiskBreaking || got.Summary != "The v2 rule syntax is gone." || len(got.Findings) != 1 {
		t.Errorf("unexpected report: %+v", got)
	}
	if got.Model != "qwen3" || got.InputTokens != 3000 || got.OutputTokens != 300 {
		t.Errorf("expected the model and the tokens of 3 requests, got %s, %d and %d", got.Model, got.InputTokens, got.OutputTokens)
	}
	if strings.Join(fetched, " ") != "/changelog /upgrade" {
		t.Errorf("expected the changelog and the page it links to to be read, got %v", fetched)
	}

	if len(fake.requests) != 3 {
		t.Fatalf("expected 3 requests, got %d", len(fake.requests))
	}
	if fake.paths[0] != "/v1/chat/completions" || fake.headers[0].Get("Authorization") != "Bearer test-key" {
		t.Errorf("expected a request to /v1/chat/completions with the key, got %s with %q", fake.paths[0], fake.headers[0].Get("Authorization"))
	}
	req := fake.requests[0]
	var tools []string
	for _, tool := range req["tools"].([]any) {
		tools = append(tools, tool.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if req["model"] != "qwen3" || strings.Join(tools, " ") != "fetch_page report" {
		t.Errorf("expected qwen3 with fetch_page and report, got %v with %v", req["model"], tools)
	}
	if schema := fmt.Sprint(req["tools"]); strings.Contains(schema, "additionalProperties") || !strings.Contains(schema, "impact") {
		t.Errorf("expected the report schema without additionalProperties, got %s", schema)
	}
	messages := req["messages"].([]any)
	if system := fmt.Sprint(messages[0]); !strings.Contains(system, "fetch_page") || strings.Contains(system, "web search and web fetch") {
		t.Errorf("expected the instructions for fetch_page, got %s", system)
	}
	if user := fmt.Sprint(messages[1]); !strings.Contains(user, "The changelog link of the service, for the new version, is "+pages.URL+"/changelog.") {
		t.Errorf("expected the changelog link in the prompt, got %s", user)
	}

	messages = fake.requests[1]["messages"].([]any)
	if len(messages) != 5 {
		t.Fatalf("expected the prompt, the answer and 2 tool results, got %d messages", len(messages))
	}
	answer := messages[2].(map[string]any)
	if answer["content"] != nil || !strings.Contains(fmt.Sprint(answer["tool_calls"]), "signature:abc") {
		t.Errorf("expected the answer to go back as it came, got %v", answer)
	}
	page := messages[3].(map[string]any)
	wantPage := "## 3.0.0\n\nRead the [upgrade guide](" + pages.URL + "/upgrade) first."
	if page["role"] != "tool" || page["tool_call_id"] != "call_1" || page["content"] != wantPage {
		t.Errorf("expected the text of the changelog for call_1, got %v", page)
	}
	refused := messages[4].(map[string]any)
	if refused["tool_call_id"] != "call_2" || !strings.Contains(refused["content"].(string), "You can only read URLs that appear in this conversation") {
		t.Errorf("expected the unlinked URL to be refused, got %v", refused)
	}
	if content := fake.requests[2]["messages"].([]any)[6].(map[string]any)["content"]; content != "Rewrite HostRegexp rules for v3." {
		t.Errorf("expected the upgrade guide, got %v", content)
	}

	// The report is cached.
	if _, err := a.Check(context.Background(), testRequest); err != nil || len(fake.requests) != 3 {
		t.Errorf("expected the cached report, got %v after %d requests", err, len(fake.requests))
	}
}

func TestOpenAIReportInText(t *testing.T) {
	fake := &fakeChat{answers: []chatAnswer{
		reply("Here's the report:\n```json\n" + `{"risk": "none", "summary": "Nothing affects it.", "findings": [], "sources": []}` + "\n```"),
	}}
	a := newOpenAIAnalyzer(t, fake, "")
	report, err := a.Check(context.Background(), testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if report.Risk != RiskNone || report.Summary != "Nothing affects it." {
		t.Errorf("expected the report in the text, got %+v", report)
	}
	if _, ok := fake.headers[0]["Authorization"]; ok {
		t.Error("expected no Authorization header without a key")
	}
}

func TestOpenAIAsksForTheReport(t *testing.T) {
	fake := &fakeChat{answers: []chatAnswer{
		reply("Nothing here affects this service."),
		reply("", call("call_1", "report", map[string]any{"risk": "none", "summary": "Nothing affects it.", "findings": []any{}, "sources": []any{}})),
	}}
	a := newOpenAIAnalyzer(t, fake, "")
	if _, err := a.Check(context.Background(), testRequest); err != nil {
		t.Fatal(err)
	}
	messages := fake.requests[1]["messages"].([]any)
	if len(messages) != 4 || !strings.Contains(fmt.Sprint(messages[3]), "Call the report tool") {
		t.Errorf("expected the answer and a request for the report, got %v", messages)
	}
}

func TestOpenAIFixesAnInvalidReport(t *testing.T) {
	fake := &fakeChat{answers: []chatAnswer{
		reply("", call("call_1", "report", map[string]any{"risk": "high", "summary": "", "findings": []any{}, "sources": []any{}})),
		reply("", call("call_2", "report", breakingReport)),
	}}
	a := newOpenAIAnalyzer(t, fake, "")
	report, err := a.Check(context.Background(), testRequest)
	if err != nil {
		t.Fatal(err)
	}
	if report.Risk != RiskBreaking {
		t.Errorf("expected the fixed report, got %+v", report)
	}
	result := fake.requests[1]["messages"].([]any)[3].(map[string]any)
	if result["tool_call_id"] != "call_1" || !strings.Contains(result["content"].(string), `unknown risk "high"`) {
		t.Errorf("expected the model to be told what's wrong, got %v", result)
	}
}

func TestOpenAIRetries(t *testing.T) {
	old := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = old })
	fake := &fakeChat{answers: []chatAnswer{
		{status: http.StatusTooManyRequests, body: `{"error": {"message": "slow down"}}`},
		reply("", call("call_1", "report", breakingReport)),
	}}
	a := newOpenAIAnalyzer(t, fake, "")
	if _, err := a.Check(context.Background(), testRequest); err != nil {
		t.Fatal(err)
	}
	if len(fake.requests) != 2 {
		t.Errorf("expected the rate-limited request to be sent again, got %d requests", len(fake.requests))
	}
}

func TestOpenAIErrors(t *testing.T) {
	old := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = old })
	refusal := reply("")
	refusal.body.(map[string]any)["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["refusal"] = "I can't help with that."
	cutOff := reply("{\"risk\": ")
	cutOff.body.(map[string]any)["choices"].([]any)[0].(map[string]any)["finish_reason"] = "length"

	for _, tc := range []struct {
		name   string
		apiKey string
		answer chatAnswer
		want   string
	}{
		{"refusal", "", refusal, "qwen3 declined to review this update: I can't help with that."},
		{"cut off", "", cutOff, "too long and got cut off"},
		{"no report", "", reply("Hm."), "qwen3 didn't report its findings"},
		{"invalid report", "", reply("", call("call_1", "report", map[string]any{"risk": "maybe"})), `qwen3 sent an invalid report: the report has an unknown risk "maybe"`},
		{"no key", "", chatAnswer{status: 401, body: `{"error": {"message": "missing key"}}`}, "needs an API key: set breaking_changes.api_key"},
		{"wrong key", "k", chatAnswer{status: 401, body: `{"error": {"message": "invalid key"}}`}, "didn't accept the API key: invalid key"},
		{"no model", "", chatAnswer{status: 404, body: `{"error": {"message": "model not found"}}`}, "has no model qwen3, or breaking_changes.base_url is wrong: model not found"},
		{"no tools", "", chatAnswer{status: 400, body: `{"error": "registry.ollama.ai/library/gemma:2b does not support tools"}`}, "answered 400: registry.ollama.ai/library/gemma:2b does not support tools"},
		{"down", "", chatAnswer{status: 503, body: "Service Unavailable"}, "answered 503: Service Unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newOpenAIAnalyzer(t, &fakeChat{answers: []chatAnswer{tc.answer}}, tc.apiKey)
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

func TestOpenAIKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-openai")
	if m := newOpenAI("gpt-5", "", ""); m.baseURL != DefaultOpenAIURL || m.apiKey != "sk-openai" {
		t.Errorf("expected OpenAI's API with OPENAI_API_KEY, got %s with %q", m.baseURL, m.apiKey)
	}
	if m := newOpenAI("qwen3", "http://localhost:11434/v1", ""); m.apiKey != "" {
		t.Errorf("expected OPENAI_API_KEY not to be sent to another API, got %q", m.apiKey)
	}
	if m := newOpenAI("gpt-5", "https://openrouter.ai/api/v1", "sk-or"); m.apiKey != "sk-or" {
		t.Errorf("expected the given key, got %q", m.apiKey)
	}
}
