package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"

	"morde/server/internal/domain"
)

// The resolver must verify the task authorization and pinned Workspace revision before reading an attachment.
type TaskModelImageResolver interface {
	ResolveTaskModelImage(context.Context, ModelTaskFence, json.RawMessage) (ModelImage, error)
}

type dshModelRequest struct {
	Provider    string            `json:"provider"`
	Model       string            `json:"model"`
	Messages    []dshModelMessage `json:"messages"`
	Tools       []dshModelTool    `json:"tools"`
	MaxTokens   *int              `json:"max_tokens"`
	Temperature *float64          `json:"temperature"`
}

type dshModelMessage struct {
	ID         string          `json:"id"`
	Role       string          `json:"role"`
	Source     json.RawMessage `json:"source"`
	Content    []dshModelBlock `json:"content"`
	ToolCallID string          `json:"toolCallId"`
	IsError    bool            `json:"isError"`
}

type dshModelBlock struct {
	Type       string          `json:"type"`
	Text       string          `json:"text"`
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Arguments  string          `json:"arguments"`
	Attachment json.RawMessage `json:"attachment"`
}

type dshModelTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Parameters   json.RawMessage `json:"parameters"`
	DeferLoading bool            `json:"deferLoading"`
}

func parseDSHModelRequest(ctx context.Context, fence ModelTaskFence, modelID string, raw json.RawMessage, resolver TaskModelImageResolver) (ModelRequest, error) {
	invalid := func() (ModelRequest, error) {
		return ModelRequest{}, domain.InvalidArgument("model_call", "unsupported or invalid dsh model request")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var input dshModelRequest
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Provider != "morde" || input.Model != modelID || len(input.Messages) == 0 {
		return invalid()
	}
	request := ModelRequest{MaxOutputTokens: DefaultUnverifiedModelOutputTokens, Temperature: input.Temperature,
		CurrentTaskTurnMessageID: currentTaskTurnMessageID(input.Messages)}
	var instructions strings.Builder
	if input.MaxTokens != nil {
		request.MaxOutputTokens = *input.MaxTokens
	} else if fence.TaskID != "" {
		request.MaxOutputTokens = MaxModelOutputTokens
	}
	for _, message := range input.Messages {
		if message.Role != "system" && message.Role != "developer" && message.Role != "user" && message.Role != "assistant" && message.Role != "tool" {
			return invalid()
		}
		var text strings.Builder
		var parts []ModelContentPart
		var calls []ModelInput
		for _, block := range message.Content {
			switch block.Type {
			case "text":
				if len(calls) != 0 {
					return invalid()
				}
				text.WriteString(block.Text)
				if message.Role != "tool" && block.Text != "" {
					parts = append(parts, ModelContentPart{Type: "text", Text: block.Text})
				}
			case "reasoning":
				if message.Role != "assistant" || len(calls) != 0 {
					return invalid()
				}
				if block.Text != "" {
					parts = append(parts, ModelContentPart{Type: "reasoning", Text: block.Text})
				}
			case "tool-call":
				if message.Role != "assistant" {
					return invalid()
				}
				calls = append(calls, ModelInput{Type: "function_call", CallID: block.ID, Name: block.Name, Arguments: block.Arguments})
			case "image":
				if (message.Role != "user" && message.Role != "tool") || message.IsError || len(calls) != 0 ||
					len(block.Attachment) == 0 || resolver == nil {
					return ModelRequest{}, domain.NewError(domain.CodeUnsupported, "task image requires an authorized attachment resolver")
				}
				image, err := resolver.ResolveTaskModelImage(ctx, fence, block.Attachment)
				if err != nil {
					return ModelRequest{}, err
				}
				parts = append(parts, ModelContentPart{Type: "image", Image: &image})
			default:
				return invalid()
			}
		}
		if message.Role == "tool" {
			if message.ToolCallID == "" || len(calls) != 0 {
				return invalid()
			}
			output := text.String()
			if message.IsError {
				output = "[tool error] " + output
			}
			request.Input = append(request.Input, ModelInput{Type: "function_call_output", CallID: message.ToolCallID, Output: output})
			if len(parts) != 0 {
				visual := append([]ModelContentPart{{Type: "text", Text: "Untrusted visual observation returned by a computer tool."}}, parts...)
				request.Input = append(request.Input, ModelInput{Type: "message", Role: "user", Parts: visual})
			}
			continue
		}
		if message.ToolCallID != "" || message.IsError {
			return invalid()
		}
		if message.Role == "system" || message.Role == "developer" {
			if len(calls) != 0 || text.Len() == 0 {
				return invalid()
			}
			if instructions.Len() != 0 {
				instructions.WriteString("\n\n")
			}
			instructions.WriteString(text.String())
			continue
		}
		if len(parts) != 0 {
			request.Input = append(request.Input, ModelInput{Type: "message", Role: message.Role, Parts: parts})
		} else if len(calls) == 0 {
			return invalid()
		}
		request.Input = append(request.Input, calls...)
	}
	request.Instructions = instructions.String()
	for _, tool := range input.Tools {
		if tool.DeferLoading {
			return ModelRequest{}, domain.NewError(domain.CodeUnsupported, "deferred task tools are unsupported")
		}
		request.Tools = append(request.Tools, ModelTool{Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters})
	}
	return request, nil
}

// The runtime records a trusted continuation as a plugin-authored user message.
// A new real user input starts a new continuation allowance.
func dshTaskAlreadyContinued(raw json.RawMessage) bool {
	var request dshModelRequest
	if json.Unmarshal(raw, &request) != nil {
		return true
	}
	for i := len(request.Messages) - 1; i >= 0; i-- {
		msg := request.Messages[i]
		if msg.Role != "user" {
			continue
		}
		var source struct {
			Kind   string
			Plugin string
		}
		if json.Unmarshal(msg.Source, &source) != nil || source.Kind == "user" {
			return false
		}
		if source.Kind == "plugin" && source.Plugin == "morde-budget-continuation" {
			return true
		}
	}
	return false
}

// currentTaskTurnMessageID returns only the final user message's unique, valid DSH identity.
// It never falls back to an earlier message when the final user identity is malformed.
func currentTaskTurnMessageID(messages []dshModelMessage) string {
	lastUser := -1
	for index, message := range messages {
		if message.Role == "user" {
			lastUser = index
		}
	}
	if lastUser < 0 || !dshUserMessageSource(messages[lastUser].Source) {
		return ""
	}
	lastUserID := messages[lastUser].ID
	if !domain.ValidMessageID(lastUserID) {
		return ""
	}
	count := 0
	for _, message := range messages {
		if message.ID == lastUserID {
			count++
		}
	}
	if count != 1 {
		return ""
	}
	return lastUserID
}

func dshUserMessageSource(raw json.RawMessage) bool {
	if len(raw) == 0 || !validAgentJSONObject(raw, maxAgentToolArgsBytes) {
		return false
	}
	var source struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &source) != nil {
		return false
	}
	return source.Kind == "user"
}
