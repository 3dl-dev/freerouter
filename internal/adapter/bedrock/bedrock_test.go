package bedrock

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brdoc "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// GROUND SOURCE (always-on, deterministic): the Bedrock adapter is exercised through a FAKE
// ConverseAPI / ConverseStreamAPI (scripted SDK responses) — no AWS network. The fakes capture
// the SDK input the adapter built, so the tests assert BOTH directions of freerouter's own
// OpenAI↔Converse translation: the OpenAI→Converse request mapping (roles, system, tools,
// inference config) and the Converse→OpenAI response mapping (text, tool_calls, usage,
// finish_reason). The real external Converse call lives in bedrock_live_test.go behind
// `-tags livevendor`.

// --- fakes -------------------------------------------------------------------------------

type fakeConverse struct {
	gotInput *bedrockruntime.ConverseInput
	out      *bedrockruntime.ConverseOutput
	err      error
}

func (f *fakeConverse) Converse(_ context.Context, in *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	f.gotInput = in
	if f.err != nil {
		return nil, f.err
	}
	return f.out, nil
}

// scriptedStreamReader implements bedrockruntime.ConverseStreamOutputReader, replaying a fixed
// slice of SDK events over a channel (the shape NewConverseStreamEventStream reads from).
type scriptedStreamReader struct {
	events chan brtypes.ConverseStreamOutput
	err    error
}

func newScriptedStreamReader(events []brtypes.ConverseStreamOutput) *scriptedStreamReader {
	ch := make(chan brtypes.ConverseStreamOutput, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return &scriptedStreamReader{events: ch}
}

func (r *scriptedStreamReader) Events() <-chan brtypes.ConverseStreamOutput { return r.events }
func (r *scriptedStreamReader) Close() error                                { return nil }
func (r *scriptedStreamReader) Err() error                                  { return r.err }

type fakeStream struct {
	gotInput *bedrockruntime.ConverseStreamInput
	events   []brtypes.ConverseStreamOutput
	err      error
}

func (f *fakeStream) ConverseStream(_ context.Context, in *bedrockruntime.ConverseStreamInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamEventStream, error) {
	f.gotInput = in
	if f.err != nil {
		return nil, f.err
	}
	reader := newScriptedStreamReader(f.events)
	return bedrockruntime.NewConverseStreamEventStream(func(es *bedrockruntime.ConverseStreamEventStream) {
		es.Reader = reader
	}), nil
}

var testNow = time.Unix(1782826230, 0)

func newTestAdapter(c ConverseAPI, s ConverseStreamAPI) *Adapter {
	return &Adapter{converse: c, stream: s, now: func() time.Time { return testNow }}
}

// --- non-streaming Chat -------------------------------------------------------------------

func TestChat_PlainText(t *testing.T) {
	fc := &fakeConverse{out: &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonEndTurn,
		Usage:      &brtypes.TokenUsage{InputTokens: aws.Int32(11), OutputTokens: aws.Int32(7), TotalTokens: aws.Int32(18)},
		Metrics:    &brtypes.ConverseMetrics{},
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role:    brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "pong"}},
		}},
	}}
	a := newTestAdapter(fc, nil)

	maxTok := 64
	resp, err := a.Chat(context.Background(), adapter.ChatRequest{
		Model:     "bedrock/claude-opus-4-8",
		MaxTokens: &maxTok,
		Messages: []adapter.Message{
			{Role: "system", Content: adapter.TextContent("Be terse.")},
			{Role: "user", Content: adapter.TextContent("Reply with exactly the word: pong")},
		},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	// OpenAI→Converse request mapping.
	if got := aws.ToString(fc.gotInput.ModelId); got != "us.anthropic.claude-opus-4-8" {
		t.Errorf("upstream modelId = %q, want resolved bedrock id", got)
	}
	if len(fc.gotInput.System) != 1 {
		t.Fatalf("system blocks = %d, want 1 (openai system role → converse system)", len(fc.gotInput.System))
	}
	if sb, ok := fc.gotInput.System[0].(*brtypes.SystemContentBlockMemberText); !ok || sb.Value != "Be terse." {
		t.Errorf("system[0] = %+v, want text 'Be terse.'", fc.gotInput.System[0])
	}
	if len(fc.gotInput.Messages) != 1 || fc.gotInput.Messages[0].Role != brtypes.ConversationRoleUser {
		t.Fatalf("messages mapping wrong: %+v", fc.gotInput.Messages)
	}
	if fc.gotInput.InferenceConfig == nil || aws.ToInt32(fc.gotInput.InferenceConfig.MaxTokens) != 64 {
		t.Errorf("inference config max_tokens not mapped: %+v", fc.gotInput.InferenceConfig)
	}

	// Converse→OpenAI response mapping.
	if resp.Object != "chat.completion" {
		t.Errorf("object = %q", resp.Object)
	}
	if resp.Model != "bedrock/claude-opus-4-8" {
		t.Errorf("resp.Model = %q, want the request model stamped (bedrock does not echo it)", resp.Model)
	}
	if len(resp.Choices) != 1 || string(resp.Choices[0].Message.Content) != `"pong"` {
		t.Fatalf("assistant content wrong: %s", string(resp.Choices[0].Message.Content))
	}
	if resp.Choices[0].FinishReason != "stop" {
		t.Errorf("finish_reason = %q, want stop (end_turn→stop)", resp.Choices[0].FinishReason)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 11 || resp.Usage.CompletionTokens != 7 || resp.Usage.TotalTokens != 18 {
		t.Errorf("relayed usage wrong: %+v", resp.Usage)
	}
	// No metering fields leaked.
	raw, _ := json.Marshal(resp)
	for _, forbidden := range []string{`"cost"`, `"is_byok"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("response contains %s — metering leaked into the adapter", forbidden)
		}
	}
}

func TestChat_ToolUse(t *testing.T) {
	fc := &fakeConverse{out: &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonToolUse,
		Usage:      &brtypes.TokenUsage{InputTokens: aws.Int32(20), OutputTokens: aws.Int32(12), TotalTokens: aws.Int32(32)},
		Metrics:    &brtypes.ConverseMetrics{},
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role: brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberToolUse{Value: brtypes.ToolUseBlock{
				ToolUseId: aws.String("tooluse_abc"),
				Name:      aws.String("get_weather"),
				Input:     brdoc.NewLazyDocument(map[string]interface{}{"city": "SF"}),
			}}},
		}},
	}}
	a := newTestAdapter(fc, nil)

	tools := json.RawMessage(`[{"type":"function","function":{"name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}]`)
	resp, err := a.Chat(context.Background(), adapter.ChatRequest{
		Model:      "bedrock/nova-pro",
		Messages:   []adapter.Message{{Role: "user", Content: adapter.TextContent("weather in SF?")}},
		Tools:      tools,
		ToolChoice: json.RawMessage(`"required"`),
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	// Request: tools mapped to Converse ToolConfiguration, tool_choice "required" → any.
	if fc.gotInput.ToolConfig == nil || len(fc.gotInput.ToolConfig.Tools) != 1 {
		t.Fatalf("tool config not mapped: %+v", fc.gotInput.ToolConfig)
	}
	ts, ok := fc.gotInput.ToolConfig.Tools[0].(*brtypes.ToolMemberToolSpec)
	if !ok || aws.ToString(ts.Value.Name) != "get_weather" {
		t.Errorf("tool spec name wrong: %+v", fc.gotInput.ToolConfig.Tools[0])
	}
	if _, ok := fc.gotInput.ToolConfig.ToolChoice.(*brtypes.ToolChoiceMemberAny); !ok {
		t.Errorf("tool_choice 'required' should map to Any, got %T", fc.gotInput.ToolConfig.ToolChoice)
	}

	// Response: toolUse block → OpenAI tool_calls; stop_reason tool_use → finish_reason tool_calls.
	if resp.Choices[0].FinishReason != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", resp.Choices[0].FinishReason)
	}
	if len(resp.Choices[0].Message.ToolCalls) == 0 {
		t.Fatal("no tool_calls on the assistant message")
	}
	var calls []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(resp.Choices[0].Message.ToolCalls, &calls); err != nil {
		t.Fatalf("decode tool_calls: %v", err)
	}
	if len(calls) != 1 || calls[0].ID != "tooluse_abc" || calls[0].Function.Name != "get_weather" || calls[0].Type != "function" {
		t.Fatalf("tool_call mapping wrong: %+v", calls)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("tool_call arguments not JSON: %q (%v)", calls[0].Function.Arguments, err)
	}
	if args["city"] != "SF" {
		t.Errorf("tool_call arguments = %v, want city=SF", args)
	}
}

func TestChat_MaxTokensFinishReason(t *testing.T) {
	fc := &fakeConverse{out: &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonMaxTokens,
		Usage:      &brtypes.TokenUsage{InputTokens: aws.Int32(5), OutputTokens: aws.Int32(64), TotalTokens: aws.Int32(69)},
		Metrics:    &brtypes.ConverseMetrics{},
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role:    brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "truncated..."}},
		}},
	}}
	a := newTestAdapter(fc, nil)
	resp, err := a.Chat(context.Background(), adapter.ChatRequest{
		Model:    "bedrock/llama-3.3-70b",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("write an essay")}},
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Choices[0].FinishReason != "length" {
		t.Errorf("finish_reason = %q, want length (max_tokens→length)", resp.Choices[0].FinishReason)
	}
}

// --- streaming ChatStream -----------------------------------------------------------------

func TestChatStream_TextDeltas(t *testing.T) {
	events := []brtypes.ConverseStreamOutput{
		&brtypes.ConverseStreamOutputMemberMessageStart{Value: brtypes.MessageStartEvent{Role: brtypes.ConversationRoleAssistant}},
		&brtypes.ConverseStreamOutputMemberContentBlockDelta{Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: aws.Int32(0),
			Delta:             &brtypes.ContentBlockDeltaMemberText{Value: "Hello"},
		}},
		&brtypes.ConverseStreamOutputMemberContentBlockDelta{Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: aws.Int32(0),
			Delta:             &brtypes.ContentBlockDeltaMemberText{Value: " there."},
		}},
		&brtypes.ConverseStreamOutputMemberContentBlockStop{Value: brtypes.ContentBlockStopEvent{ContentBlockIndex: aws.Int32(0)}},
		&brtypes.ConverseStreamOutputMemberMessageStop{Value: brtypes.MessageStopEvent{StopReason: brtypes.StopReasonEndTurn}},
		&brtypes.ConverseStreamOutputMemberMetadata{Value: brtypes.ConverseStreamMetadataEvent{
			Usage: &brtypes.TokenUsage{InputTokens: aws.Int32(9), OutputTokens: aws.Int32(4), TotalTokens: aws.Int32(13)},
		}},
	}
	fs := &fakeStream{events: events}
	a := newTestAdapter(nil, fs)

	var content strings.Builder
	var sawRole, sawFinish bool
	var usage *adapter.Usage
	var chunks int
	err := a.ChatStream(context.Background(), adapter.ChatRequest{
		Model:    "bedrock/claude-sonnet-5",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("hi")}},
	}, func(c adapter.ChatChunk) error {
		chunks++
		if c.Object != "chat.completion.chunk" {
			t.Errorf("chunk object = %q", c.Object)
		}
		for _, ch := range c.Choices {
			if ch.Delta.Role == "assistant" {
				sawRole = true
			}
			content.WriteString(ch.Delta.Content)
			if ch.FinishReason != nil && *ch.FinishReason == "stop" {
				sawFinish = true
			}
		}
		if c.Usage != nil {
			usage = c.Usage
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if !sawRole {
		t.Error("never saw the assistant role-opening delta (messageStart)")
	}
	if content.String() != "Hello there." {
		t.Errorf("assembled content = %q, want 'Hello there.'", content.String())
	}
	if !sawFinish {
		t.Error("never saw a stop finish_reason (messageStop)")
	}
	if usage == nil || usage.PromptTokens != 9 || usage.CompletionTokens != 4 {
		t.Errorf("final usage chunk wrong: %+v (router settles against this)", usage)
	}
	// The streaming request carried the resolved upstream id.
	if aws.ToString(fs.gotInput.ModelId) != "us.anthropic.claude-sonnet-5" {
		t.Errorf("stream modelId = %q, want resolved bedrock id", aws.ToString(fs.gotInput.ModelId))
	}
}

func TestChatStream_ToolUseDeltas(t *testing.T) {
	events := []brtypes.ConverseStreamOutput{
		&brtypes.ConverseStreamOutputMemberMessageStart{Value: brtypes.MessageStartEvent{Role: brtypes.ConversationRoleAssistant}},
		&brtypes.ConverseStreamOutputMemberContentBlockStart{Value: brtypes.ContentBlockStartEvent{
			ContentBlockIndex: aws.Int32(0),
			Start: &brtypes.ContentBlockStartMemberToolUse{Value: brtypes.ToolUseBlockStart{
				ToolUseId: aws.String("tooluse_1"),
				Name:      aws.String("get_weather"),
			}},
		}},
		&brtypes.ConverseStreamOutputMemberContentBlockDelta{Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: aws.Int32(0),
			Delta:             &brtypes.ContentBlockDeltaMemberToolUse{Value: brtypes.ToolUseBlockDelta{Input: aws.String(`{"city":`)}},
		}},
		&brtypes.ConverseStreamOutputMemberContentBlockDelta{Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: aws.Int32(0),
			Delta:             &brtypes.ContentBlockDeltaMemberToolUse{Value: brtypes.ToolUseBlockDelta{Input: aws.String(`"SF"}`)}},
		}},
		&brtypes.ConverseStreamOutputMemberMessageStop{Value: brtypes.MessageStopEvent{StopReason: brtypes.StopReasonToolUse}},
		&brtypes.ConverseStreamOutputMemberMetadata{Value: brtypes.ConverseStreamMetadataEvent{
			Usage: &brtypes.TokenUsage{InputTokens: aws.Int32(15), OutputTokens: aws.Int32(8), TotalTokens: aws.Int32(23)},
		}},
	}
	a := newTestAdapter(nil, &fakeStream{events: events})

	var name, args strings.Builder
	var sawID, sawFinish bool
	err := a.ChatStream(context.Background(), adapter.ChatRequest{
		Model:    "bedrock/nova-pro",
		Messages: []adapter.Message{{Role: "user", Content: adapter.TextContent("weather?")}},
	}, func(c adapter.ChatChunk) error {
		for _, ch := range c.Choices {
			if len(ch.Delta.ToolCalls) > 0 {
				var tcs []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				}
				if err := json.Unmarshal(ch.Delta.ToolCalls, &tcs); err != nil {
					return err
				}
				for _, tc := range tcs {
					if tc.ID == "tooluse_1" {
						sawID = true
					}
					name.WriteString(tc.Function.Name)
					args.WriteString(tc.Function.Arguments)
				}
			}
			if ch.FinishReason != nil && *ch.FinishReason == "tool_calls" {
				sawFinish = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if !sawID {
		t.Error("never saw the tool_call id on the opening tool-use chunk")
	}
	if name.String() != "get_weather" {
		t.Errorf("assembled tool name = %q", name.String())
	}
	if args.String() != `{"city":"SF"}` {
		t.Errorf("assembled tool arguments = %q, want the reassembled JSON", args.String())
	}
	if !sawFinish {
		t.Error("never saw a tool_calls finish_reason")
	}
}

// TestDescriptor_SDKKeylessShape asserts the descriptor declares the SDK-driven, keyless-wire
// shape: empty BaseURL, Auth scheme "none" (so ApplyAuth is a no-op and the ctx credential is
// ignored), and static discovery. No secret / key_env is carried.
func TestDescriptor_SDKKeylessShape(t *testing.T) {
	d := (&Adapter{}).Descriptor()
	if d.Slug != Slug {
		t.Errorf("slug = %q, want %q", d.Slug, Slug)
	}
	if d.BaseURL != "" {
		t.Errorf("base_url = %q, want empty (SDK-driven, no HTTP root)", d.BaseURL)
	}
	if d.Auth.Scheme != "none" {
		t.Errorf("auth.scheme = %q, want none (credential is the SDK client)", d.Auth.Scheme)
	}
	if d.Auth.KeyEnv != "" {
		t.Errorf("auth.key_env = %q, want empty (no bearer on the wire)", d.Auth.KeyEnv)
	}
	if d.OpenAICompat.Discovery != "static" {
		t.Errorf("discovery = %q, want static (curated catalog)", d.OpenAICompat.Discovery)
	}
	raw, _ := json.Marshal(d)
	if strings.Contains(string(raw), "AKIA") || strings.Contains(string(raw), "aws_secret") {
		t.Errorf("descriptor appears to carry an AWS secret: %s", raw)
	}
}
