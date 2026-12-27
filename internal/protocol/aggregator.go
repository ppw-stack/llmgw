package protocol

import (
	"encoding/json"
	"strings"
)

// Aggregator collects a stream of normalized IREvents into a single completed
// IRResponse. It tracks whether a proper terminal event was observed so a
// truncated upstream stream is never mistaken for a successful response.
type Aggregator struct {
	id         string
	model      string
	parts      []aggPart
	toolSlots  map[int]int // toolIndex -> index in parts
	stopReason StopReason
	usage      IRUsage
	complete   bool
	streamErr  *StreamEventError
}

type aggPart struct {
	partType  PartType
	text      strings.Builder
	signature strings.Builder
	toolID    string
	toolName  string
	toolArgs  strings.Builder
}

// NewAggregator creates an empty stream aggregator seeded with the logical
// client model name.
func NewAggregator(clientModel string) *Aggregator {
	return &Aggregator{
		model:     clientModel,
		toolSlots: make(map[int]int),
	}
}

// Consume folds one IREvent into the aggregated response.
func (a *Aggregator) Consume(ev IREvent) {
	switch ev.Type {
	case EventMessageStart:
		if ev.ID != "" {
			a.id = ev.ID
		}
		if a.model == "" && ev.Model != "" {
			a.model = ev.Model
		}
		a.usage.Merge(ev.Usage)

	case EventThinkingDelta:
		if ev.Thinking == "" {
			return
		}
		p := a.ensureTail(PartThinking)
		p.text.WriteString(ev.Thinking)

	case EventThinkingSignature:
		if ev.Signature == "" {
			return
		}
		p := a.ensureTail(PartThinking)
		p.signature.WriteString(ev.Signature)

	case EventTextDelta:
		if ev.Text == "" {
			return
		}
		p := a.ensureTail(PartText)
		p.text.WriteString(ev.Text)

	case EventToolCallStart:
		idx := ev.ToolIndex
		slot, exists := a.toolSlots[idx]
		if !exists {
			slot = len(a.parts)
			a.parts = append(a.parts, aggPart{partType: PartToolUse})
			a.toolSlots[idx] = slot
		}
		if ev.ToolID != "" {
			a.parts[slot].toolID = ev.ToolID
		}
		if ev.ToolName != "" {
			a.parts[slot].toolName = ev.ToolName
		}

	case EventToolCallDelta:
		idx := ev.ToolIndex
		slot, exists := a.toolSlots[idx]
		if !exists {
			slot = len(a.parts)
			a.parts = append(a.parts, aggPart{partType: PartToolUse})
			a.toolSlots[idx] = slot
		}
		if ev.ToolID != "" && a.parts[slot].toolID == "" {
			a.parts[slot].toolID = ev.ToolID
		}
		if ev.ToolName != "" && a.parts[slot].toolName == "" {
			a.parts[slot].toolName = ev.ToolName
		}
		if ev.ArgumentsDelta != "" {
			a.parts[slot].toolArgs.WriteString(ev.ArgumentsDelta)
		}

	case EventUsage:
		a.usage.Merge(ev.Usage)

	case EventMessageEnd:
		a.complete = true
		if ev.StopReason != StopUnknown {
			a.stopReason = ev.StopReason
		}
		a.usage.Merge(ev.Usage)

	case EventError:
		a.streamErr = &StreamEventError{
			Type:    ev.ErrType,
			Message: ev.ErrMessage,
		}
	}
}

func (a *Aggregator) ensureTail(pt PartType) *aggPart {
	if n := len(a.parts); n > 0 && a.parts[n-1].partType == pt {
		return &a.parts[n-1]
	}
	a.parts = append(a.parts, aggPart{partType: pt})
	return &a.parts[len(a.parts)-1]
}

// Build validates completion and returns the assembled IRResponse.
func (a *Aggregator) Build() (*IRResponse, error) {
	if a.streamErr != nil {
		return nil, a.streamErr
	}
	if !a.complete {
		return nil, ErrTruncatedStream
	}
	id := a.id
	if id == "" {
		id = randomID("msg_")
	}
	parts := make([]IRContentPart, 0, len(a.parts))
	hasToolUse := false
	for i := range a.parts {
		p := &a.parts[i]
		switch p.partType {
		case PartThinking:
			if p.text.Len() == 0 && p.signature.Len() == 0 {
				continue
			}
			parts = append(parts, IRContentPart{
				Type:      PartThinking,
				Thinking:  p.text.String(),
				Signature: p.signature.String(),
			})
		case PartText:
			parts = append(parts, IRContentPart{
				Type: PartText,
				Text: p.text.String(),
			})
		case PartToolUse:
			hasToolUse = true
			toolID := p.toolID
			if toolID == "" {
				toolID = randomID("call_")
			}
			parts = append(parts, IRContentPart{
				Type:      PartToolUse,
				ToolID:    toolID,
				ToolName:  p.toolName,
				ToolInput: normalizeJSONObject([]byte(p.toolArgs.String())),
			})
		}
	}
	stop := a.stopReason
	if hasToolUse && (stop == StopUnknown || stop == StopEndTurn) {
		stop = StopToolUse
	}
	if stop == StopUnknown {
		stop = StopEndTurn
	}
	return &IRResponse{
		ID:         id,
		Model:      a.model,
		Parts:      parts,
		StopReason: stop,
		Usage:      a.usage,
	}, nil
}

// NormalizeToolInputJSON exposes object normalization for callers assembling
// tool payloads.
func NormalizeToolInputJSON(raw []byte) json.RawMessage {
	return normalizeJSONObject(raw)
}
