package breaking

import (
	"context"
	"errors"
	"fmt"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Limits of one check with Claude.
const (
	claudeMaxTokens   = 32_000
	claudeMaxRequests = 6 // continuing paused turns and asking for the report included
	// claudeMaxFetchTokens limits how much of a page Claude reads.
	claudeMaxFetchTokens = 60_000
)

// fallbackModels are the models that a request can ask to be answered by
// another model when they decline it. Other models reject the request.
var fallbackModels = map[string]bool{
	"claude-opus-5-5":   true,
	"claude-opus-5":     true,
	"claude-sonnet-5-5": true,
	"claude-fable-5":    true,
	"claude-fable-5-1":  true,
	"claude-fable-5-2":  true,
}

// claude asks a Claude model, which searches the web and reads pages
// itself, on Anthropic's side, when the release notes weren't included.
type claude struct {
	client  anthropic.Client
	model   string
	baseURL string
}

// newClaude returns a Claude model. Without options that set them, the
// client finds the credentials like other Claude API clients: in
// ANTHROPIC_API_KEY, or those saved by ant auth login.
func newClaude(model, baseURL string, opts ...option.RequestOption) *claude {
	return &claude{client: anthropic.NewClient(opts...), model: model, baseURL: baseURL}
}

func (c *claude) id() string {
	return ProviderAnthropic + "\x00" + c.model + "\x00" + c.baseURL
}

// claudeReportTool is how Claude returns its report. Web search results
// come with citations, which can't be combined with JSON outputs, so a
// strict tool takes the place of output_config.format.
var claudeReportTool = anthropic.BetaToolParam{
	Name:        reportToolName,
	Description: anthropic.String(reportToolDescription),
	Strict:      anthropic.Bool(true),
	InputSchema: anthropic.BetaToolInputSchemaParam{
		Properties:  reportProperties,
		Required:    reportRequired,
		ExtraFields: map[string]any{"additionalProperties": false},
	},
}

var claudeSystemPrompt = systemPrompt(`If the release notes aren't included, or don't cover every version in between, use web search and web fetch to find the project's own release notes, changelog or upgrade guide. For a major upgrade, look for an upgrade or migration guide. Prefer the project's own sources over third-party posts.`)

// ask sends the prompt to Claude and returns the report it calls the report
// tool with.
func (c *claude) ask(ctx context.Context, text string) (Report, error) {
	params := anthropic.BetaMessageNewParams{
		Model:     c.model,
		MaxTokens: claudeMaxTokens,
		System:    []anthropic.BetaTextBlockParam{{Text: claudeSystemPrompt}},
		Tools: []anthropic.BetaToolUnionParam{
			{OfWebSearchTool20260318: &anthropic.BetaWebSearchTool20260318Param{MaxUses: anthropic.Int(maxSearches)}},
			{OfWebFetchTool20260318: &anthropic.BetaWebFetchTool20260318Param{MaxUses: anthropic.Int(maxFetches), MaxContentTokens: anthropic.Int(claudeMaxFetchTokens)}},
			{OfTool: &claudeReportTool},
		},
		// Requests that continue a paused turn reuse the cached prompt.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		Messages:     []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(text))},
	}
	if fallbackModels[c.model] {
		// If the model declines to answer, another model answers instead.
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = append(params.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
	}

	report := Report{Model: c.model}
	askedForReport := false
	for range claudeMaxRequests {
		msg, err := c.send(ctx, params)
		if err != nil {
			return Report{}, err
		}
		usage := msg.Usage
		report.InputTokens += usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens
		report.OutputTokens += usage.OutputTokens

		switch msg.StopReason {
		case anthropic.BetaStopReasonRefusal:
			reason := "Claude declined to review this update"
			if msg.StopDetails.Explanation != "" {
				reason += ": " + msg.StopDetails.Explanation
			}
			return Report{}, errors.New(reason)
		case anthropic.BetaStopReasonMaxTokens:
			return Report{}, errors.New("Claude's answer was too long and got cut off")
		case anthropic.BetaStopReasonPauseTurn:
			// Searching took many steps. Send the turn back unchanged, and
			// Claude goes on where it stopped.
			params.Messages = append(params.Messages, msg.ToParam())
			if msg.Container.ID != "" {
				params.Container = anthropic.BetaMessageNewParamsContainerUnion{OfString: anthropic.String(msg.Container.ID)}
			}
			continue
		}

		found, ok, err := claudeReport(msg)
		if err != nil {
			return Report{}, err
		}
		if ok {
			found.Model, found.InputTokens, found.OutputTokens = report.Model, report.InputTokens, report.OutputTokens
			return found, nil
		}
		if askedForReport {
			break
		}
		// Claude answered in text instead of calling the tool.
		askedForReport = true
		params.Messages = append(params.Messages, msg.ToParam(),
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("Call the report tool with your findings.")))
	}
	return Report{}, errors.New("Claude didn't report its findings")
}

// send sends a request, streaming the answer so that a long one doesn't
// time out, and returns the whole message.
func (c *claude) send(ctx context.Context, params anthropic.BetaMessageNewParams) (anthropic.BetaMessage, error) {
	stream := c.client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var msg anthropic.BetaMessage
	for stream.Next() {
		if err := msg.Accumulate(stream.Current()); err != nil {
			return msg, err
		}
	}
	if err := stream.Err(); err != nil {
		return msg, explainClaude(err, c.model)
	}
	return msg, nil
}

// claudeReport returns the report that msg calls the report tool with, if
// it does.
func claudeReport(msg anthropic.BetaMessage) (Report, bool, error) {
	for _, block := range msg.Content {
		if block.Type != "tool_use" || block.Name != reportToolName {
			continue
		}
		report, err := parseReport(block.Input)
		if err != nil {
			return Report{}, false, fmt.Errorf("Claude sent an invalid report: %w", err)
		}
		return report, true, nil
	}
	return Report{}, false, nil
}

// explainClaude turns an error of the Claude API into one that says what
// to do.
func explainClaude(err error, model string) error {
	var apierr *anthropic.Error
	if !errors.As(err, &apierr) {
		return fmt.Errorf("couldn't reach Claude: %w", err)
	}
	switch {
	case apierr.StatusCode == 401:
		return errors.New("Claude didn't accept the credentials. Set ANTHROPIC_API_KEY, or sign in with ant auth login")
	case apierr.StatusCode == 403:
		return fmt.Errorf("the Claude API key isn't allowed to do this: %w", err)
	case apierr.StatusCode == 404:
		return fmt.Errorf("Claude has no model %s; set another with breaking_changes.model", model)
	case apierr.StatusCode == 429 || apierr.Type() == "rate_limit_error":
		return errors.New("too many requests to Claude, or its spend limit was reached; try again later")
	case apierr.StatusCode == 529 || apierr.Type() == "overloaded_error":
		return errors.New("Claude is overloaded; try again later")
	}
	return fmt.Errorf("Claude API error: %w", err)
}
