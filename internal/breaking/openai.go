package breaking

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultOpenAIURL is where OpenAI's API is.
const DefaultOpenAIURL = "https://api.openai.com/v1"

// Limits of one check with an OpenAI-compatible API.
const (
	openAIMaxRequests = maxFetches + 4 // reading pages and asking for the report included
	openAIMaxRetries  = 2
	maxErrorLength    = 300
)

// retryDelay is how long to wait before the first retry of a request that
// failed for a while, like one that was rate limited. Tests shorten it.
var retryDelay = time.Second

// openAI asks a model through an API compatible with OpenAI's Chat
// Completions, which most providers and local model servers offer. Such
// models can't search the web, so dcum reads the pages they ask for.
type openAI struct {
	client  *http.Client
	model   string
	baseURL string
	apiKey  string
}

// newOpenAI returns a model of the API at baseURL, OpenAI's if it's empty.
// Without apiKey, OpenAI's API is called with OPENAI_API_KEY, and any other
// with no key: local servers don't need one, and OPENAI_API_KEY isn't sent
// anywhere but OpenAI.
func newOpenAI(model, baseURL, apiKey string) *openAI {
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		baseURL = DefaultOpenAIURL
	}
	if apiKey == "" && isOpenAI(baseURL) {
		apiKey = os.Getenv("OPENAI_API_KEY")
	}
	return &openAI{client: &http.Client{}, model: model, baseURL: baseURL, apiKey: apiKey}
}

func isOpenAI(baseURL string) bool {
	u, err := url.Parse(baseURL)
	return err == nil && strings.EqualFold(u.Hostname(), "api.openai.com")
}

func (o *openAI) id() string {
	return ProviderOpenAI + "\x00" + o.model + "\x00" + o.baseURL
}

// host names the API in messages.
func (o *openAI) host() string {
	if u, err := url.Parse(o.baseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return o.baseURL
}

var openAISystemPrompt = systemPrompt(`If the release notes aren't included, or don't cover every version in between, use the fetch_page tool to read the project's own release notes, changelog or upgrade guide. You can't search the web, and fetch_page only reads URLs that appear in this conversation: the project's source or changelog link, the links in the release notes, and the links on pages you read. For a major upgrade, look for an upgrade or migration guide among them.`)

type chatTool struct {
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// openAITools are the tools of a check. Strict schemas aren't asked for,
// because not every compatible API supports them, so reports are checked
// when they come. Their schemas leave out additionalProperties, which only
// strict schemas need, and which some compatible APIs reject.
var openAITools = []chatTool{
	{Type: "function", Function: chatFunction{
		Name:        "fetch_page",
		Description: "Read a web page that appears in this conversation, such as a link in the release notes. Returns its text, with links written like [text](url).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "The URL of the page."},
			},
			"required": []string{"url"},
		},
	}},
	{Type: "function", Function: chatFunction{
		Name:        reportToolName,
		Description: reportToolDescription,
		Parameters: looseSchema(map[string]any{
			"type":       "object",
			"properties": reportProperties,
			"required":   reportRequired,
		}),
	}},
}

// looseSchema returns a copy of a JSON schema without additionalProperties.
func looseSchema(schema map[string]any) map[string]any {
	loose := make(map[string]any, len(schema))
	for key, value := range schema {
		if key == "additionalProperties" {
			continue
		}
		if m, ok := value.(map[string]any); ok {
			value = looseSchema(m)
		}
		loose[key] = value
	}
	return loose
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Tools    []chatTool    `json:"tools"`
}

type chatMessage struct {
	Role string `json:"role"`
	// Content is null in an answer that only calls tools.
	Content *string `json:"content"`
	// ToolCalls are sent back as they came, with any fields a provider
	// added to them.
	ToolCalls  []json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string            `json:"tool_call_id,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   *string           `json:"content"`
			Refusal   string            `json:"refusal"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
	} `json:"usage"`
}

type toolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name string `json:"name"`
		// Arguments is a string of JSON, or with some servers the JSON
		// itself.
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

// arguments returns the JSON of a tool call's arguments.
func (c toolCall) arguments() []byte {
	var s string
	if err := json.Unmarshal(c.Function.Arguments, &s); err == nil {
		return []byte(s)
	}
	return c.Function.Arguments
}

func text(s string) *string { return &s }

// ask sends the prompt to the model, reads the pages it asks for, and
// returns the report it calls the report tool with.
func (o *openAI) ask(ctx context.Context, prompt string) (Report, error) {
	pages := newPageFetcher()
	pages.remember(prompt)
	messages := []chatMessage{
		{Role: "system", Content: text(openAISystemPrompt)},
		{Role: "user", Content: text(prompt)},
	}
	report := Report{Model: o.model}
	usage := func(found Report) Report {
		found.Model, found.InputTokens, found.OutputTokens = report.Model, report.InputTokens, report.OutputTokens
		return found
	}
	askedForReport := false
	var invalid error
	for range openAIMaxRequests {
		resp, err := o.send(ctx, messages)
		if err != nil {
			return Report{}, err
		}
		report.InputTokens += resp.Usage.PromptTokens
		report.OutputTokens += resp.Usage.CompletionTokens
		if len(resp.Choices) == 0 {
			return Report{}, fmt.Errorf("%s sent no answer", o.model)
		}
		choice := resp.Choices[0]
		msg := choice.Message
		switch {
		case msg.Refusal != "":
			return Report{}, fmt.Errorf("%s declined to review this update: %s", o.model, msg.Refusal)
		case choice.FinishReason == "length":
			return Report{}, fmt.Errorf("the answer of %s was too long and got cut off", o.model)
		}

		if len(msg.ToolCalls) == 0 {
			content := ""
			if msg.Content != nil {
				content = *msg.Content
			}
			// Some models write the report out instead of calling the tool.
			if data := reportInText(content); data != nil {
				if found, err := parseReport(data); err == nil {
					return usage(found), nil
				}
			}
			if askedForReport {
				break
			}
			askedForReport = true
			messages = append(messages,
				chatMessage{Role: "assistant", Content: text(content)},
				chatMessage{Role: "user", Content: text("Call the report tool with your findings.")})
			continue
		}

		messages = append(messages, chatMessage{Role: "assistant", Content: msg.Content, ToolCalls: msg.ToolCalls})
		for _, raw := range msg.ToolCalls {
			var call toolCall
			if err := json.Unmarshal(raw, &call); err != nil {
				return Report{}, fmt.Errorf("reading a tool call of %s: %w", o.model, err)
			}
			var result string
			switch call.Function.Name {
			case reportToolName:
				found, err := parseReport(call.arguments())
				if err == nil {
					return usage(found), nil
				}
				// Weaker models sometimes get the schema wrong, and fix it
				// when told what's wrong.
				invalid = err
				result = fmt.Sprintf("The report is invalid: %v. Call the report tool again.", err)
			case "fetch_page":
				var input struct {
					URL string `json:"url"`
				}
				if err := json.Unmarshal(call.arguments(), &input); err != nil {
					result = "Call fetch_page with a url."
				} else {
					result = pages.fetch(ctx, input.URL)
				}
			default:
				result = fmt.Sprintf("There's no tool named %s.", call.Function.Name)
			}
			messages = append(messages, chatMessage{Role: "tool", ToolCallID: call.ID, Content: text(result)})
		}
	}
	if invalid != nil {
		return Report{}, fmt.Errorf("%s sent an invalid report: %w", o.model, invalid)
	}
	return Report{}, fmt.Errorf("%s didn't report its findings", o.model)
}

// send sends the conversation, and retries a request that failed for a
// while, like one that was rate limited.
func (o *openAI) send(ctx context.Context, messages []chatMessage) (chatResponse, error) {
	body, err := json.Marshal(chatRequest{Model: o.model, Messages: messages, Tools: openAITools})
	if err != nil {
		return chatResponse{}, err
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.baseURL+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return chatResponse{}, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "dcum")
		if o.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+o.apiKey)
		}
		resp, err := o.client.Do(req)
		if err != nil {
			return chatResponse{}, fmt.Errorf("couldn't reach %s: %w", o.host(), err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return chatResponse{}, fmt.Errorf("reading the answer of %s: %w", o.host(), err)
		}
		if resp.StatusCode == http.StatusOK {
			var answer chatResponse
			if err := json.Unmarshal(data, &answer); err != nil {
				return chatResponse{}, fmt.Errorf("reading the answer of %s: %w", o.host(), err)
			}
			return answer, nil
		}
		if attempt < openAIMaxRetries && retryable(resp.StatusCode) {
			delay := retryDelay << attempt
			if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 && seconds <= 60 {
				delay = time.Duration(seconds) * time.Second
			}
			select {
			case <-ctx.Done():
				return chatResponse{}, ctx.Err()
			case <-time.After(delay):
			}
			continue
		}
		return chatResponse{}, o.explain(resp.StatusCode, data)
	}
}

func retryable(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// explain turns an error answer of the API into one that says what to do.
func (o *openAI) explain(status int, body []byte) error {
	detail := errorMessage(body)
	switch status {
	case http.StatusUnauthorized:
		if o.apiKey == "" {
			if isOpenAI(o.baseURL) {
				return fmt.Errorf("%s needs an API key: set OPENAI_API_KEY or breaking_changes.api_key", o.host())
			}
			return fmt.Errorf("%s needs an API key: set breaking_changes.api_key", o.host())
		}
		return fmt.Errorf("%s didn't accept the API key: %s", o.host(), detail)
	case http.StatusForbidden:
		return fmt.Errorf("the API key isn't allowed to use %s: %s", o.model, detail)
	case http.StatusNotFound:
		return fmt.Errorf("%s has no model %s, or breaking_changes.base_url is wrong: %s", o.host(), o.model, detail)
	case http.StatusTooManyRequests:
		return fmt.Errorf("too many requests to %s, or its quota was reached; try again later: %s", o.host(), detail)
	}
	return fmt.Errorf("%s answered %d: %s", o.host(), status, detail)
}

// errorMessage returns the message of an error answer: OpenAI's
// {"error": {"message": ...}}, the {"error": "..."} of some servers, or the
// start of the answer.
func errorMessage(body []byte) string {
	var answer struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	message := ""
	if err := json.Unmarshal(body, &answer); err == nil {
		var detail struct {
			Message string `json:"message"`
		}
		switch {
		case json.Unmarshal(answer.Error, &detail) == nil && detail.Message != "":
			message = detail.Message
		case json.Unmarshal(answer.Error, &message) == nil && message != "":
		default:
			message = answer.Message
		}
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		return "no details"
	}
	if len(message) > maxErrorLength {
		message = strings.ToValidUTF8(message[:maxErrorLength], "") + "…"
	}
	return message
}
