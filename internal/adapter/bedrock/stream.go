package bedrock

import (
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/3dl-dev/freerouter/internal/adapter"
)

// stream.go maps the Bedrock ConverseStream SDK event union into OpenAI chat.completion.chunk
// deltas, one (or zero) chunk per SDK event — freerouter's OWN streaming translation. Bedrock
// delivers a structured event stream (messageStart / contentBlockStart / contentBlockDelta /
// contentBlockStop / messageStop / metadata) rather than SSE `data:` frames; this collapses
// those into the OpenAI streaming shape the router relays to the client. The terminal metadata
// event carries the token usage the router Settles against — emitted on a final chunk with an
// empty choices array and a populated Usage envelope (relayed counts only; never priced).

// streamState carries the per-stream bookkeeping needed to translate events in isolation: the
// stable chunk id/model/created, and the Bedrock-block-index → OpenAI-tool-call-index mapping
// (OpenAI numbers tool calls in their own sequence, independent of Bedrock's content-block
// indices which also count text blocks).
type streamState struct {
	id          string
	model       string
	created     int64
	toolCallIdx map[int32]int // bedrock content-block index → OpenAI tool_call index
	nextToolIdx int
}

func newStreamState(model string, created int64) *streamState {
	return &streamState{
		id:          "chatcmpl-bedrock-" + fmt.Sprint(created),
		model:       model,
		created:     created,
		toolCallIdx: make(map[int32]int),
	}
}

// streamToolCallDelta is one element of an OpenAI streaming `delta.tool_calls` array. On the
// opening chunk it carries index/id/type/function.name; subsequent chunks carry only the
// index and an arguments fragment, which the client re-assembles.
type streamToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// chunk builds a single-choice chunk with the given delta (nil FinishReason for content chunks).
func (s *streamState) chunk(delta adapter.Delta, finish *string) adapter.ChatChunk {
	return adapter.ChatChunk{
		ID:      s.id,
		Object:  "chat.completion.chunk",
		Created: s.created,
		Model:   s.model,
		Choices: []adapter.ChunkChoice{{Index: 0, Delta: delta, FinishReason: finish}},
	}
}

// mapEvent converts one SDK event into zero or one OpenAI chunk. Unmapped event kinds (image /
// citation deltas, block stops) yield no chunk rather than an error.
func (s *streamState) mapEvent(ev brtypes.ConverseStreamOutput) ([]adapter.ChatChunk, error) {
	switch v := ev.(type) {
	case *brtypes.ConverseStreamOutputMemberMessageStart:
		return []adapter.ChatChunk{s.chunk(adapter.Delta{Role: "assistant"}, nil)}, nil

	case *brtypes.ConverseStreamOutputMemberContentBlockStart:
		idx := aws.ToInt32(v.Value.ContentBlockIndex)
		start, ok := v.Value.Start.(*brtypes.ContentBlockStartMemberToolUse)
		if !ok {
			return nil, nil // text blocks have no explicit start on Converse; nothing to emit
		}
		toolIdx := s.assignToolIndex(idx)
		var d streamToolCallDelta
		d.Index = toolIdx
		d.ID = aws.ToString(start.Value.ToolUseId)
		d.Type = "function"
		d.Function.Name = aws.ToString(start.Value.Name)
		raw, err := json.Marshal([]streamToolCallDelta{d})
		if err != nil {
			return nil, err
		}
		return []adapter.ChatChunk{s.chunk(adapter.Delta{ToolCalls: raw}, nil)}, nil

	case *brtypes.ConverseStreamOutputMemberContentBlockDelta:
		idx := aws.ToInt32(v.Value.ContentBlockIndex)
		switch delta := v.Value.Delta.(type) {
		case *brtypes.ContentBlockDeltaMemberText:
			if delta.Value == "" {
				return nil, nil
			}
			return []adapter.ChatChunk{s.chunk(adapter.Delta{Content: delta.Value}, nil)}, nil
		case *brtypes.ContentBlockDeltaMemberToolUse:
			toolIdx := s.assignToolIndex(idx)
			var d streamToolCallDelta
			d.Index = toolIdx
			d.Function.Arguments = aws.ToString(delta.Value.Input)
			raw, err := json.Marshal([]streamToolCallDelta{d})
			if err != nil {
				return nil, err
			}
			return []adapter.ChatChunk{s.chunk(adapter.Delta{ToolCalls: raw}, nil)}, nil
		default:
			return nil, nil // reasoning / citation deltas: not surfaced on the OpenAI stream yet
		}

	case *brtypes.ConverseStreamOutputMemberContentBlockStop:
		return nil, nil // OpenAI has no per-block stop event

	case *brtypes.ConverseStreamOutputMemberMessageStop:
		fr := mapStopReason(v.Value.StopReason, s.nextToolIdx > 0)
		return []adapter.ChatChunk{s.chunk(adapter.Delta{}, &fr)}, nil

	case *brtypes.ConverseStreamOutputMemberMetadata:
		if v.Value.Usage == nil {
			return nil, nil
		}
		pt := int(aws.ToInt32(v.Value.Usage.InputTokens))
		ct := int(aws.ToInt32(v.Value.Usage.OutputTokens))
		// Final chunk: relayed usage envelope, empty choices — the router reads this to Settle.
		return []adapter.ChatChunk{{
			ID:      s.id,
			Object:  "chat.completion.chunk",
			Created: s.created,
			Model:   s.model,
			Choices: []adapter.ChunkChoice{},
			Usage:   &adapter.Usage{PromptTokens: pt, CompletionTokens: ct, TotalTokens: pt + ct},
		}}, nil

	default:
		return nil, fmt.Errorf("bedrock: unsupported ConverseStream event %T", ev)
	}
}

// assignToolIndex maps a Bedrock content-block index to a stable OpenAI tool_call index,
// allocating the next ordinal the first time a given block index is seen.
func (s *streamState) assignToolIndex(blockIdx int32) int {
	if i, ok := s.toolCallIdx[blockIdx]; ok {
		return i
	}
	i := s.nextToolIdx
	s.toolCallIdx[blockIdx] = i
	s.nextToolIdx++
	return i
}
