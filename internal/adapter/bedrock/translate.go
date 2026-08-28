package bedrock

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brdoc "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// translate.go is freerouter's OWN clean OpenAI ↔ Bedrock Converse mapping. It shares NO code
// with forge (forge translates from the Anthropic Messages shape; freerouter translates from
// the OpenAI chat shape — its product surface). It is a PURE, STATELESS translator: it reads
// no credential, computes no cost, and stores nothing. Token counts on the Converse response
// are RELAYED into the OpenAI usage envelope, never priced (that is the meter's, at egress).

// ── OpenAI wire fragments we parse out of the (raw-JSON) adapter.ChatRequest ──────────────

// oaContentPart is one element of an OpenAI multipart `content` array.
type oaContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
}

// oaToolCall is one element of an assistant message's `tool_calls` array.
type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// oaTool is one element of the request `tools` array (OpenAI function-tool shape).
type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// ── OpenAI → Converse (request) ───────────────────────────────────────────────────────────

// buildConverseFields translates an OpenAI chat request into the SDK-shaped Converse fields
// shared by the buffered and streaming request builders (system / inference-config / messages
// / tool-config). It reshapes nothing about metering — it is a wire mapping only.
func buildConverseFields(in adapter.ChatRequest) (system []brtypes.SystemContentBlock, msgs []brtypes.Message, ic *brtypes.InferenceConfiguration, tc *brtypes.ToolConfiguration, err error) {
	system, msgs, err = messagesToConverse(in.Messages)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ic = inferenceConfig(in)
	if len(in.Tools) > 0 {
		tc, err = toolsToConverse(in.Tools, in.ToolChoice)
		if err != nil {
			return nil, nil, nil, nil, err
		}
	}
	return system, msgs, ic, tc, nil
}

// buildConverseInput assembles the non-streaming SDK ConverseInput for the resolved bedrock id.
func buildConverseInput(modelID string, in adapter.ChatRequest) (*bedrockruntime.ConverseInput, error) {
	system, msgs, ic, tc, err := buildConverseFields(in)
	if err != nil {
		return nil, err
	}
	return &bedrockruntime.ConverseInput{
		ModelId:         aws.String(modelID),
		System:          system,
		Messages:        msgs,
		InferenceConfig: ic,
		ToolConfig:      tc,
	}, nil
}

// buildConverseStreamInput assembles the streaming SDK ConverseStreamInput, reusing the same
// field construction as the buffered path (no duplicated translation logic).
func buildConverseStreamInput(modelID string, in adapter.ChatRequest) (*bedrockruntime.ConverseStreamInput, error) {
	system, msgs, ic, tc, err := buildConverseFields(in)
	if err != nil {
		return nil, err
	}
	return &bedrockruntime.ConverseStreamInput{
		ModelId:         aws.String(modelID),
		System:          system,
		Messages:        msgs,
		InferenceConfig: ic,
		ToolConfig:      tc,
	}, nil
}

// inferenceConfig maps OpenAI sampling params to Bedrock's InferenceConfiguration. Returns nil
// when no param is set (Bedrock treats an absent config as model defaults).
func inferenceConfig(in adapter.ChatRequest) *brtypes.InferenceConfiguration {
	ic := &brtypes.InferenceConfiguration{}
	set := false
	if in.MaxTokens != nil {
		v := int32(*in.MaxTokens)
		ic.MaxTokens = &v
		set = true
	}
	if in.Temperature != nil {
		v := float32(*in.Temperature)
		ic.Temperature = &v
		set = true
	}
	if in.TopP != nil {
		v := float32(*in.TopP)
		ic.TopP = &v
		set = true
	}
	if stops := parseStop(in.Stop); len(stops) > 0 {
		ic.StopSequences = stops
		set = true
	}
	if !set {
		return nil
	}
	return ic
}

// parseStop decodes the OpenAI `stop` field, which is a string OR a []string, into a slice.
func parseStop(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		if one == "" {
			return nil
		}
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return many
	}
	return nil
}

// messagesToConverse maps OpenAI messages to Bedrock system blocks + a user/assistant message
// list. OpenAI has four roles (system/user/assistant/tool); Bedrock Converse accepts only
// user/assistant, carries the system prompt out-of-band, and represents a tool result as a
// toolResult content block on a USER message. Consecutive messages that map to the same
// Bedrock role are merged into one message so the result satisfies Bedrock's strict
// role-alternation requirement.
func messagesToConverse(in []adapter.Message) ([]brtypes.SystemContentBlock, []brtypes.Message, error) {
	var system []brtypes.SystemContentBlock
	var msgs []brtypes.Message

	appendBlocks := func(role brtypes.ConversationRole, blocks []brtypes.ContentBlock) {
		if len(blocks) == 0 {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, blocks...)
			return
		}
		msgs = append(msgs, brtypes.Message{Role: role, Content: blocks})
	}

	for i, m := range in {
		switch m.Role {
		case "system", "developer":
			text, err := plainText(m.Content)
			if err != nil {
				return nil, nil, fmt.Errorf("message[%d] (system): %w", i, err)
			}
			if text != "" {
				system = append(system, &brtypes.SystemContentBlockMemberText{Value: text})
			}

		case "tool":
			// An OpenAI tool result → a Bedrock toolResult block on a user turn.
			text, err := plainText(m.Content)
			if err != nil {
				return nil, nil, fmt.Errorf("message[%d] (tool): %w", i, err)
			}
			block := &brtypes.ContentBlockMemberToolResult{
				Value: brtypes.ToolResultBlock{
					ToolUseId: aws.String(m.ToolCallID),
					Content:   []brtypes.ToolResultContentBlock{&brtypes.ToolResultContentBlockMemberText{Value: text}},
					Status:    brtypes.ToolResultStatusSuccess,
				},
			}
			appendBlocks(brtypes.ConversationRoleUser, []brtypes.ContentBlock{block})

		case "user":
			blocks, err := contentToBlocks(m.Content)
			if err != nil {
				return nil, nil, fmt.Errorf("message[%d] (user): %w", i, err)
			}
			appendBlocks(brtypes.ConversationRoleUser, blocks)

		case "assistant":
			blocks, err := contentToBlocks(m.Content)
			if err != nil {
				return nil, nil, fmt.Errorf("message[%d] (assistant): %w", i, err)
			}
			// Assistant tool-call turn → toolUse content blocks.
			if len(m.ToolCalls) > 0 {
				tcs, err := toolUseBlocks(m.ToolCalls)
				if err != nil {
					return nil, nil, fmt.Errorf("message[%d] (assistant tool_calls): %w", i, err)
				}
				blocks = append(blocks, tcs...)
			}
			appendBlocks(brtypes.ConversationRoleAssistant, blocks)

		default:
			return nil, nil, fmt.Errorf("message[%d]: unsupported role %q", i, m.Role)
		}
	}
	return system, msgs, nil
}

// plainText extracts a plain-text body from an OpenAI content value (a JSON string, or a
// multipart array whose text parts are concatenated). Non-text parts are ignored here (used
// for system/tool text where only text is meaningful).
func plainText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []oaContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", fmt.Errorf("content is neither string nor part array: %w", err)
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" || (p.Type == "" && p.Text != "") {
			b.WriteString(p.Text)
		}
	}
	return b.String(), nil
}

// contentToBlocks maps an OpenAI content value to Bedrock content blocks: a scalar string →
// one text block; a multipart array → text blocks + image blocks (data-URI images only).
func contentToBlocks(raw json.RawMessage) ([]brtypes.ContentBlock, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: s}}, nil
	}
	var parts []oaContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, fmt.Errorf("content is neither string nor part array: %w", err)
	}
	blocks := make([]brtypes.ContentBlock, 0, len(parts))
	for _, p := range parts {
		switch {
		case p.Type == "text" || (p.Type == "" && p.Text != ""):
			blocks = append(blocks, &brtypes.ContentBlockMemberText{Value: p.Text})
		case p.Type == "image_url" && p.ImageURL != nil:
			img, err := dataURIToImageBlock(p.ImageURL.URL)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, &brtypes.ContentBlockMemberImage{Value: img})
		default:
			return nil, fmt.Errorf("unsupported content part type %q", p.Type)
		}
	}
	return blocks, nil
}

// dataURIToImageBlock parses a `data:image/<fmt>;base64,<bytes>` URI into a Bedrock image
// block. Bedrock Converse requires raw image bytes and a known format; remote http(s) image
// URLs are not supported by Converse and are rejected (the caller would have to pre-fetch).
func dataURIToImageBlock(uri string) (brtypes.ImageBlock, error) {
	if !strings.HasPrefix(uri, "data:") {
		return brtypes.ImageBlock{}, fmt.Errorf("image_url must be a data: URI (Converse has no remote-URL image support)")
	}
	comma := strings.IndexByte(uri, ',')
	if comma < 0 {
		return brtypes.ImageBlock{}, fmt.Errorf("malformed data URI (no comma)")
	}
	meta, data := uri[5:comma], uri[comma+1:]
	if !strings.Contains(meta, ";base64") {
		return brtypes.ImageBlock{}, fmt.Errorf("only base64 data URIs are supported")
	}
	mediaType := strings.SplitN(meta, ";", 2)[0]
	format, err := mediaTypeToImageFormat(mediaType)
	if err != nil {
		return brtypes.ImageBlock{}, err
	}
	rawBytes, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return brtypes.ImageBlock{}, fmt.Errorf("invalid base64 image data: %w", err)
	}
	return brtypes.ImageBlock{
		Format: format,
		Source: &brtypes.ImageSourceMemberBytes{Value: rawBytes},
	}, nil
}

func mediaTypeToImageFormat(mediaType string) (brtypes.ImageFormat, error) {
	switch mediaType {
	case "image/png":
		return brtypes.ImageFormatPng, nil
	case "image/jpeg", "image/jpg":
		return brtypes.ImageFormatJpeg, nil
	case "image/gif":
		return brtypes.ImageFormatGif, nil
	case "image/webp":
		return brtypes.ImageFormatWebp, nil
	default:
		return "", fmt.Errorf("unsupported image media type %q for Bedrock", mediaType)
	}
}

// toolUseBlocks maps an OpenAI assistant `tool_calls` array to Bedrock toolUse content blocks.
func toolUseBlocks(raw json.RawMessage) ([]brtypes.ContentBlock, error) {
	var calls []oaToolCall
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil, fmt.Errorf("decode tool_calls: %w", err)
	}
	blocks := make([]brtypes.ContentBlock, 0, len(calls))
	for _, c := range calls {
		input, err := argsToDocument(c.Function.Arguments)
		if err != nil {
			return nil, fmt.Errorf("tool_call %q input: %w", c.Function.Name, err)
		}
		blocks = append(blocks, &brtypes.ContentBlockMemberToolUse{
			Value: brtypes.ToolUseBlock{
				ToolUseId: aws.String(c.ID),
				Name:      aws.String(c.Function.Name),
				Input:     input,
			},
		})
	}
	return blocks, nil
}

// toolsToConverse maps the OpenAI `tools` + `tool_choice` fields to a Bedrock ToolConfiguration.
func toolsToConverse(toolsRaw, toolChoiceRaw json.RawMessage) (*brtypes.ToolConfiguration, error) {
	var tools []oaTool
	if err := json.Unmarshal(toolsRaw, &tools); err != nil {
		return nil, fmt.Errorf("decode tools: %w", err)
	}
	sdkTools := make([]brtypes.Tool, 0, len(tools))
	for _, t := range tools {
		if t.Type != "" && t.Type != "function" {
			return nil, fmt.Errorf("unsupported tool type %q", t.Type)
		}
		schema := t.Function.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		schemaDoc, err := rawToDocument(schema)
		if err != nil {
			return nil, fmt.Errorf("tool %q schema: %w", t.Function.Name, err)
		}
		sdkTools = append(sdkTools, &brtypes.ToolMemberToolSpec{
			Value: brtypes.ToolSpecification{
				Name:        aws.String(t.Function.Name),
				Description: aws.String(t.Function.Description),
				InputSchema: &brtypes.ToolInputSchemaMemberJson{Value: schemaDoc},
			},
		})
	}
	tc := &brtypes.ToolConfiguration{Tools: sdkTools}
	choice, err := toolChoiceToConverse(toolChoiceRaw)
	if err != nil {
		return nil, err
	}
	tc.ToolChoice = choice
	return tc, nil
}

// toolChoiceToConverse maps OpenAI `tool_choice` (a string "auto"|"none"|"required" OR an
// object {"type":"function","function":{"name":...}}) to a Bedrock ToolChoice. "none" and an
// absent choice both leave the choice unset (nil).
func toolChoiceToConverse(raw json.RawMessage) (brtypes.ToolChoice, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto", "":
			return &brtypes.ToolChoiceMemberAuto{Value: brtypes.AutoToolChoice{}}, nil
		case "required", "any":
			return &brtypes.ToolChoiceMemberAny{Value: brtypes.AnyToolChoice{}}, nil
		case "none":
			return nil, nil
		default:
			return nil, fmt.Errorf("unknown tool_choice %q", s)
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("decode tool_choice: %w", err)
	}
	if obj.Type == "function" && obj.Function.Name != "" {
		return &brtypes.ToolChoiceMemberTool{Value: brtypes.SpecificToolChoice{Name: aws.String(obj.Function.Name)}}, nil
	}
	return nil, fmt.Errorf("unsupported tool_choice object %s", string(raw))
}

// ── Converse → OpenAI (response) ──────────────────────────────────────────────────────────

// converseToResponse maps a buffered Converse output to an OpenAI chat.completion response.
// It relays the token envelope only (no cost), stamps model (Bedrock does not echo it), and
// maps stop_reason → finish_reason.
func converseToResponse(out *bedrockruntime.ConverseOutput, model string, created int64, id string) (adapter.ChatResponse, error) {
	msg, err := outputMessage(out)
	if err != nil {
		return adapter.ChatResponse{}, err
	}
	resp := adapter.ChatResponse{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []adapter.Choice{{
			Index:        0,
			Message:      msg,
			FinishReason: mapStopReason(out.StopReason, len(msg.ToolCalls) > 0),
		}},
	}
	if out.Usage != nil {
		pt := int(aws.ToInt32(out.Usage.InputTokens))
		ct := int(aws.ToInt32(out.Usage.OutputTokens))
		resp.Usage = &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct}
	}
	return resp, nil
}

// outputMessage folds the Converse output message's content blocks into one OpenAI assistant
// message: text blocks concatenate into content; toolUse blocks become an OpenAI tool_calls array.
func outputMessage(out *bedrockruntime.ConverseOutput) (adapter.Message, error) {
	msg := adapter.Message{Role: "assistant"}
	if out.Output == nil {
		msg.Content = adapter.TextContent("")
		return msg, nil
	}
	om, ok := out.Output.(*brtypes.ConverseOutputMemberMessage)
	if !ok {
		msg.Content = adapter.TextContent("")
		return msg, nil
	}
	var text strings.Builder
	var toolCalls []oaToolCall
	for _, block := range om.Value.Content {
		switch b := block.(type) {
		case *brtypes.ContentBlockMemberText:
			text.WriteString(b.Value)
		case *brtypes.ContentBlockMemberToolUse:
			args, err := documentToArgs(b.Value.Input)
			if err != nil {
				return adapter.Message{}, fmt.Errorf("tool_use input: %w", err)
			}
			var tc oaToolCall
			tc.ID = aws.ToString(b.Value.ToolUseId)
			tc.Type = "function"
			tc.Function.Name = aws.ToString(b.Value.Name)
			tc.Function.Arguments = args
			toolCalls = append(toolCalls, tc)
		case *brtypes.ContentBlockMemberReasoningContent:
			// Reasoning trace: not part of the OpenAI content body — dropped here (a later
			// outcome can surface it as a reasoning delta if the product needs it).
		default:
			// Unknown block kind: skip rather than fail the whole completion.
		}
	}
	msg.Content = adapter.TextContent(text.String())
	if len(toolCalls) > 0 {
		raw, err := json.Marshal(toolCalls)
		if err != nil {
			return adapter.Message{}, err
		}
		msg.ToolCalls = raw
	}
	return msg, nil
}

// mapStopReason maps a Bedrock stop reason to an OpenAI finish_reason. tool_use → tool_calls,
// max_tokens → length, content_filtered → content_filter, everything else → stop.
func mapStopReason(sr brtypes.StopReason, hasToolCalls bool) string {
	switch sr {
	case brtypes.StopReasonToolUse:
		return "tool_calls"
	case brtypes.StopReasonMaxTokens:
		return "length"
	case brtypes.StopReasonContentFiltered, brtypes.StopReasonGuardrailIntervened:
		return "content_filter"
	case brtypes.StopReasonEndTurn, brtypes.StopReasonStopSequence:
		return "stop"
	default:
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	}
}

// ── document helpers (Bedrock tool input is a smithy document, not raw JSON) ──────────────

// rawToDocument wraps a JSON raw message as a smithy document for a tool schema / input.
func rawToDocument(raw json.RawMessage) (brdoc.Interface, error) {
	if len(raw) == 0 {
		return brdoc.NewLazyDocument(map[string]interface{}{}), nil
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("invalid JSON for document: %w", err)
	}
	return brdoc.NewLazyDocument(v), nil
}

// argsToDocument wraps an OpenAI tool-call `arguments` STRING (JSON text) as a smithy document.
func argsToDocument(args string) (brdoc.Interface, error) {
	if strings.TrimSpace(args) == "" {
		return brdoc.NewLazyDocument(map[string]interface{}{}), nil
	}
	return rawToDocument(json.RawMessage(args))
}

// documentToArgs marshals a Bedrock tool-use input document back to a JSON STRING, the shape
// OpenAI tool_calls[].function.arguments requires.
func documentToArgs(doc brdoc.Interface) (string, error) {
	if doc == nil {
		return "{}", nil
	}
	b, err := doc.MarshalSmithyDocument()
	if err != nil {
		return "", fmt.Errorf("marshal tool input document: %w", err)
	}
	return string(b), nil
}
