package protocol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/pw/llmgw/internal/config"
	"github.com/tidwall/gjson"
)

// maxAggregatedStreamBytes caps total SSE data bytes buffered during
// AggregateStream so a runaway upstream cannot exhaust gateway memory.
const maxAggregatedStreamBytes int64 = 64 << 20

// StreamDecoder decodes upstream SSE frames into normalized IREvents.
type StreamDecoder interface {
	Decode(frame SSEFrame, emit func(IREvent))
	Finish(emit func(IREvent))
}

// StreamEncoder encodes normalized IREvents into client-facing SSE frames.
type StreamEncoder interface {
	Encode(ev IREvent) error
	Written() int64
	Usage() IRUsage
}

// IngressWire maps an ingress protocol and endpoint kind to its wire format.
// Endpoints that do not participate in translation (images, embeddings,
// count_tokens) return ok=false.
func IngressWire(protocol, endpoint string) (WireProtocol, bool) {
	switch protocol {
	case config.ProtocolAnthropic:
		if endpoint == "" {
			return WireAnthropic, true
		}
		return "", false
	case config.ProtocolOpenAI:
		switch endpoint {
		case "":
			return WireOpenAIChat, true
		case "responses":
			return WireOpenAIResponses, true
		default:
			return "", false
		}
	default:
		return "", false
	}
}

// UpstreamWire maps an instance endpoint protocol to its translated upstream
// wire format.
func UpstreamWire(protocol string) (WireProtocol, bool) {
	switch protocol {
	case config.ProtocolOpenAI:
		return WireOpenAIChat, true
	case config.ProtocolAnthropic:
		return WireAnthropic, true
	default:
		return "", false
	}
}

// TranslateRequest converts a client request body from one wire protocol to
// another while substituting upstreamModel and optionally forcing stream=true.
func TranslateRequest(from, to WireProtocol, rawBody []byte, upstreamModel string, forceStream bool) ([]byte, error) {
	req, err := DecodeRequest(from, rawBody)
	if err != nil {
		return nil, err
	}
	return EncodeRequest(to, req, upstreamModel, forceStream)
}

// DecodeRequest decodes rawBody from the specified wire protocol into IR.
func DecodeRequest(from WireProtocol, rawBody []byte) (*IRRequest, error) {
	switch from {
	case WireOpenAIChat:
		return DecodeChatRequest(rawBody)
	case WireAnthropic:
		return DecodeAnthropicRequest(rawBody)
	case WireOpenAIResponses:
		return DecodeResponsesRequest(rawBody)
	default:
		return nil, fmt.Errorf("unsupported ingress wire protocol %q", from)
	}
}

// EncodeRequest encodes req into the specified upstream wire protocol.
func EncodeRequest(to WireProtocol, req *IRRequest, upstreamModel string, forceStream bool) ([]byte, error) {
	switch to {
	case WireOpenAIChat:
		return EncodeChatRequest(req, upstreamModel, forceStream)
	case WireAnthropic:
		return EncodeAnthropicRequest(req, upstreamModel, forceStream)
	default:
		return nil, fmt.Errorf("unsupported upstream wire protocol %q", to)
	}
}

// EncodeResponse encodes a completed IRResponse into the specified client wire
// protocol JSON body.
func EncodeResponse(to WireProtocol, resp *IRResponse, clientModel string) ([]byte, error) {
	switch to {
	case WireOpenAIChat:
		return EncodeChatResponse(resp, clientModel)
	case WireAnthropic:
		return EncodeAnthropicResponse(resp, clientModel)
	case WireOpenAIResponses:
		return EncodeResponsesResponse(resp, clientModel)
	default:
		return nil, fmt.Errorf("unsupported response wire protocol %q", to)
	}
}

// NewStreamDecoder returns a decoder for the upstream wire protocol.
func NewStreamDecoder(upstream WireProtocol) (StreamDecoder, error) {
	switch upstream {
	case WireOpenAIChat:
		return NewChatStreamDecoder(), nil
	case WireAnthropic:
		return NewAnthropicStreamDecoder(), nil
	default:
		return nil, fmt.Errorf("unsupported upstream stream protocol %q", upstream)
	}
}

// NewStreamEncoder returns an encoder for the client wire protocol.
func NewStreamEncoder(client WireProtocol, w io.Writer, flush func(), clientModel string, onFirstByte func()) (StreamEncoder, error) {
	switch client {
	case WireOpenAIChat:
		return NewChatStreamEncoder(w, flush, clientModel, onFirstByte), nil
	case WireAnthropic:
		return NewAnthropicStreamEncoder(w, flush, clientModel, onFirstByte), nil
	case WireOpenAIResponses:
		return NewResponsesStreamEncoder(w, flush, clientModel, onFirstByte), nil
	default:
		return nil, fmt.Errorf("unsupported client stream protocol %q", client)
	}
}

// StreamTranslate reads upstream SSE frames, translates them through IR, and
// writes client-protocol SSE frames to w. It returns the observed usage,
// total written bytes, whether the upstream terminated cleanly, and any read
// or write error.
func StreamTranslate(
	ctx context.Context,
	w http.ResponseWriter,
	body io.ReadCloser,
	upstream, client WireProtocol,
	clientModel string,
	idle time.Duration,
	onFirstByte func(),
) (IRUsage, int64, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dec, err := NewStreamDecoder(upstream)
	if err != nil {
		return IRUsage{}, 0, false, err
	}
	var flush func()
	if f, ok := w.(http.Flusher); ok {
		flush = f.Flush
	}
	enc, err := NewStreamEncoder(client, w, flush, clientModel, onFirstByte)
	if err != nil {
		return IRUsage{}, 0, false, err
	}

	stopCancel := context.AfterFunc(ctx, func() { _ = body.Close() })
	defer stopCancel()

	sse := NewSSEReader(body, idle)
	defer sse.Close()

	var (
		writeErr error
		ended    bool
	)
	emit := func(ev IREvent) {
		if writeErr != nil {
			return
		}
		if ev.Type == EventMessageEnd {
			ended = true
		}
		if err := enc.Encode(ev); err != nil {
			writeErr = err
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return enc.Usage(), enc.Written(), ended, err
		}
		frame, err := sse.Next()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return enc.Usage(), enc.Written(), ended, ctxErr
			}
			if errors.Is(err, io.EOF) {
				dec.Finish(emit)
				return enc.Usage(), enc.Written(), ended, writeErr
			}
			return enc.Usage(), enc.Written(), ended, err
		}
		dec.Decode(frame, emit)
		if writeErr != nil {
			return enc.Usage(), enc.Written(), ended, writeErr
		}
	}
}

// AggregateStream reads an upstream SSE stream and folds it into a single
// completed IRResponse. If the stream ends without a clean completion marker,
// ErrTruncatedStream is returned so the caller can failover or return 502.
// If the total SSE payload exceeds maxAggregatedStreamBytes, ErrResponseTooLarge
// is returned.
func AggregateStream(ctx context.Context, body io.ReadCloser, upstream WireProtocol, clientModel string, idle time.Duration) (*IRResponse, error) {
	return aggregateStream(ctx, body, upstream, clientModel, idle, maxAggregatedStreamBytes)
}

func aggregateStream(ctx context.Context, body io.ReadCloser, upstream WireProtocol, clientModel string, idle time.Duration, maxBytes int64) (*IRResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dec, err := NewStreamDecoder(upstream)
	if err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = body.Close() })
	defer stopCancel()

	agg := NewAggregator(clientModel)
	sse := NewSSEReader(body, idle)
	defer sse.Close()

	var totalBytes int64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		frame, err := sse.Next()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if errors.Is(err, io.EOF) {
				dec.Finish(agg.Consume)
				return agg.Build()
			}
			return nil, err
		}
		totalBytes += int64(len(frame.Data))
		if maxBytes > 0 && totalBytes > maxBytes {
			return nil, ErrResponseTooLarge
		}
		dec.Decode(frame, agg.Consume)
	}
}

// ExtractUpstreamErrorMessage extracts a concise human-readable error message
// from an OpenAI, Anthropic, or WorkBuddy JSON error response so a translated
// request can present errors in the client's native error schema.
func ExtractUpstreamErrorMessage(raw []byte) string {
	trimmed := trimSpaceBytes(raw)
	if len(trimmed) == 0 {
		return "upstream request failed"
	}
	if gjson.ValidBytes(trimmed) {
		for _, path := range []string{"error.message", "message", "msg", "displayMsg.en", "displayMsg.zh"} {
			if v := strings.TrimSpace(gjson.GetBytes(trimmed, path).String()); v != "" {
				return v
			}
		}
	}
	s := strings.TrimSpace(string(trimmed))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}
