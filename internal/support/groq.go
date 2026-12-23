package support

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	groqChatCompletionsURL = "https://api.groq.com/openai/v1/chat/completions"
	defaultGroqModel       = "openai/gpt-oss-120b"
	defaultReasoningEffort = "low"
)

// GroqClient calls Groq's OpenAI-compatible Chat Completions API with tool calling,
// minimal reasoning effort, and deterministic sampling (temperature=0, top_p=1, seed=42).
type GroqClient struct {
	apiKey          string
	model           string
	reasoningEffort string
	timeout         time.Duration
	httpClient      *http.Client
}

func NewGroqClient(apiKey, model, reasoningEffort string, timeout time.Duration) *GroqClient {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultGroqModel
	}
	effort := strings.ToLower(strings.TrimSpace(reasoningEffort))
	if effort == "" {
		effort = defaultReasoningEffort
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &GroqClient{
		apiKey:          strings.TrimSpace(apiKey),
		model:           model,
		reasoningEffort: effort,
		timeout:         timeout,
		httpClient:      &http.Client{Timeout: perRequestTimeout},
	}
}

type openAIRequest struct {
	Model           string          `json:"model"`
	Messages        []openAIMessage `json:"messages"`
	Tools           []openAITool    `json:"tools,omitempty"`
	ToolChoice      string          `json:"tool_choice,omitempty"`
	Temperature     float64         `json:"temperature"`
	TopP            float64         `json:"top_p"`
	Seed            int             `json:"seed"`
	MaxTokens       int             `json:"max_tokens,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
}

type openAIMessage struct {
	Role       string           `json:"role"`
	Content    string           `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Name       string           `json:"name,omitempty"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type openAIResponse struct {
	Choices []struct {
		FinishReason string        `json:"finish_reason"`
		Message      openAIMessage `json:"message"`
	} `json:"choices"`
}

func openAISupportTools() []openAITool {
	defs := supportToolDefs()
	out := make([]openAITool, 0, len(defs))
	for _, d := range defs {
		out = append(out, openAITool{
			Type: "function",
			Function: openAIFunction{
				Name:        d.Name,
				Description: d.Description,
				Parameters:  d.InputSchema,
			},
		})
	}
	return out
}

func (c *GroqClient) RunSupportLoop(ctx context.Context, question string, orderIDHint string, exec ToolExecutor) (*SubmittedAnswer, []ToolCallLog, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	userPrompt := question
	if orderIDHint != "" {
		userPrompt = fmt.Sprintf("Order ID: %s\nCustomer question: %s", orderIDHint, question)
	}

	messages := []openAIMessage{
		{Role: "system", Content: stableSystemPrompt},
		{Role: "user", Content: userPrompt},
	}
	tools := openAISupportTools()
	var callLogs []ToolCallLog

	for round := 0; round < maxToolRounds; round++ {
		reqBody := openAIRequest{
			Model:           c.model,
			Messages:        messages,
			Tools:           tools,
			ToolChoice:      "auto",
			Temperature:     0,
			TopP:            1,
			Seed:            42,
			MaxTokens:       1024,
			ReasoningEffort: c.reasoningEffort,
		}

		resp, err := c.callGroq(ctx, reqBody)
		if err != nil {
			return nil, callLogs, err
		}
		if len(resp.Choices) == 0 {
			return nil, callLogs, fmt.Errorf("groq returned empty choices")
		}

		msg := resp.Choices[0].Message
		messages = append(messages, msg)

		if len(msg.ToolCalls) == 0 {
			// Model returned plain text without calling submit_answer; caller will verify/fallback.
			txt := strings.TrimSpace(msg.Content)
			if txt == "" {
				return nil, callLogs, fmt.Errorf("groq returned empty response")
			}
			return nil, callLogs, fmt.Errorf("groq did not call submit_answer")
		}

		for _, tc := range msg.ToolCalls {
			name := tc.Function.Name
			argsRaw := json.RawMessage(tc.Function.Arguments)
			if len(argsRaw) == 0 {
				argsRaw = json.RawMessage(`{}`)
			}
			if name == "submit_answer" {
				var sub SubmittedAnswer
				if err := json.Unmarshal(argsRaw, &sub); err != nil {
					return nil, callLogs, fmt.Errorf("invalid submit_answer payload: %w", err)
				}
				return &sub, callLogs, nil
			}
			callLogs = append(callLogs, ToolCallLog{Name: name})
			result, execErr := exec(ctx, name, argsRaw)
			content := ""
			if execErr != nil {
				content = fmt.Sprintf(`{"error":%q}`, execErr.Error())
			} else if b, mErr := json.Marshal(result); mErr == nil {
				content = string(b)
			}
			messages = append(messages, openAIMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       name,
				Content:    content,
			})
		}
	}

	return nil, callLogs, fmt.Errorf("groq tool loop exceeded %d rounds", maxToolRounds)
}

func (c *GroqClient) callGroq(ctx context.Context, body openAIRequest) (*openAIResponse, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, groqChatCompletionsURL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("groq http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out openAIResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode groq response: %w", err)
	}
	return &out, nil
}
