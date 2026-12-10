package zcode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/protocol"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// heldEvent is one execution event a deferred reply head has not published.
type heldEvent struct {
	event string
	value any
}

// replyHead opens a Messages reply. The zero value is eager and publishes
// every event as it is produced. A deferred head holds the acceptance
// receipt, the response headers, usage observations and the relay's frames
// that carry no output until the first output frame, so a reply that ends
// earlier can be handed to the host's next eligible selection while nothing
// was published. grant is the host's handoff grant. Only the ordinary paid
// Messages path defers. The hold keeps at most one relay frame limit of
// frames; past it the head publishes and the reply can no longer be handed off.
type replyHead struct {
	deferred  bool
	accepted  sdk.AcceptedEvent
	grant     sdk.ExecuteOptions
	held      []heldEvent
	heldBytes int
	open      bool
	relayed   int
	vendor    int
	sink      error
}

// holding reports whether the head still publishes nothing.
func (head *replyHead) holding() bool {
	return head.deferred && !head.open
}

// emit publishes one event unless a deferred head still holds it.
func (head *replyHead) emit(ctx context.Context, stream *sdk.Stream, event string, value any) error {
	if head.holding() {
		head.held = append(head.held, heldEvent{event: event, value: value})
		return nil
	}
	return head.publish(ctx, stream, event, value)
}

// frame relays one frame the vendor stream produced. A deferred head counts
// the output frames and holds the rest until the first output frame opens it.
// A frame the hold has no room for publishes the head first: a vendor that
// keeps sending frames without output cannot hold the reply past one relay
// frame limit.
func (head *replyHead) frame(ctx context.Context, stream *sdk.Stream, frame []byte) error {
	if !head.deferred {
		return head.publish(ctx, stream, "data", frame)
	}
	data := frameData(frame)
	kind, output := frameKind(data)
	if kind == "error" {
		head.vendor = vendorStatus(data)
	}
	if output {
		head.relayed++
	} else if head.holding() && head.heldBytes+len(frame) <= protocol.MaxEvent {
		head.heldBytes += len(frame)
		head.held = append(head.held, heldEvent{event: "data", value: frame})
		return nil
	}
	if err := head.flush(ctx, stream); err != nil {
		return err
	}
	return head.publish(ctx, stream, "data", frame)
}

// flush publishes a deferred head in its original order. A head that started
// publishing can no longer hand off, even when a publish fails midway.
func (head *replyHead) flush(ctx context.Context, stream *sdk.Stream) error {
	if !head.holding() {
		return nil
	}
	head.open = true
	if err := head.publish(ctx, stream, "accepted", head.accepted); err != nil {
		return err
	}
	held := head.held
	head.held, head.heldBytes = nil, 0
	for _, event := range held {
		if err := head.publish(ctx, stream, event.event, event.value); err != nil {
			return err
		}
	}
	return nil
}

// publish sends one event to the host, splitting a data frame into chunks
// the SDK accepts, and remembers the first failure.
func (head *replyHead) publish(ctx context.Context, stream *sdk.Stream, event string, value any) error {
	body, data := value.([]byte)
	if !data || event != "data" {
		if err := stream.Emit(ctx, event, value); err != nil {
			head.sink = err
			return err
		}
		return nil
	}
	for len(body) > 0 {
		count := min(len(body), sdk.MaxChunkBytes)
		if err := stream.Emit(ctx, event, body[:count]); err != nil {
			head.sink = err
			return err
		}
		body = body[count:]
	}
	return nil
}

// report sends the interruption diagnostic of a deferred head whose host
// channel is intact. reason is one of the closed interruption reasons.
func (head *replyHead) report(ctx context.Context, stream *sdk.Stream, reason string) {
	if !head.deferred || head.sink != nil {
		return
	}
	reportDiagnostic(ctx, stream, sdk.Diagnostic{Level: "warn", Code: "execute.interrupted." + reason, Phase: "execute",
		Status: head.vendor, Count: int64(head.relayed)})
}

// interrupt reports why a reply ended before the relay completed and returns
// the host handoff when nothing was published yet.
func (head *replyHead) interrupt(ctx context.Context, stream *sdk.Stream, reason string) *sdk.Error {
	head.report(ctx, stream, reason)
	if !head.deferred || head.sink != nil || head.open {
		return nil
	}
	return sdk.InferenceInterruptedHandoff(ctx, head.grant, head.relayed)
}

// fail ends a reply the relay cannot carry on from. A deferred head reports
// the interruption and hands the reply off while nothing was published;
// otherwise it publishes what it held and the caller returns failure.
func (head *replyHead) fail(ctx context.Context, stream *sdk.Stream, reason string, failure *sdk.Error) error {
	if handoff := head.interrupt(ctx, stream, reason); handoff != nil {
		return handoff
	}
	if err := head.flush(ctx, stream); err != nil {
		return err
	}
	return failure
}

// interruptReason maps a relay failure to its closed diagnostic reason.
func interruptReason(err error) string {
	switch {
	case errors.Is(err, protocol.ErrTruncated):
		return "truncated"
	case errors.Is(err, protocol.ErrStreamFailure):
		return "vendor_error"
	case errors.Is(err, protocol.ErrFrameTooLarge), errors.Is(err, bufio.ErrTooLong):
		return "frame_too_large"
	case errors.Is(err, protocol.ErrInvalid):
		return "invalid_frame"
	}
	return "transport"
}

// frameData joins the data lines of a relayed frame the way the relay does.
func frameData(frame []byte) []byte {
	var data []string
	for _, line := range strings.Split(strings.TrimSuffix(string(frame), "\n"), "\n") {
		if value, found := strings.CutPrefix(line, "data:"); found {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	return []byte(strings.Join(data, "\n"))
}

// frameKind reports the data type of a relayed frame and whether the frame
// carries output. A frame without a data payload carries none.
func frameKind(data []byte) (kind string, output bool) {
	if len(data) == 0 {
		return "", false
	}
	var value struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &value) != nil {
		return "", true
	}
	switch value.Type {
	case "message_start", "ping", "error":
		return value.Type, false
	}
	return value.Type, true
}

// vendorStatus returns the HTTP status the relay maps an error frame to, or 0
// when the frame carries no mapped status. The relay replaces an error frame
// with its normalized failure, which keeps the mapped code and error type.
func vendorStatus(data []byte) int {
	status, _, failed := protocol.Failure(data)
	if !failed || status == http.StatusBadGateway {
		return 0
	}
	return status
}

func streamResponse(ctx context.Context, response *http.Response, stream *sdk.Stream, renamed, observability bool, head replyHead, responseModel ...string) (any, error) {
	headers := responseHeaders(response.Header)
	usage := &executionUsage{rich: observability}
	usage.observeHeaders(response.Header)
	if usage.value() != nil {
		if err := head.emit(ctx, stream, "usage", usage.value()); err != nil {
			return nil, err
		}
	}
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if media == "text/event-stream" && response.StatusCode >= 200 && response.StatusCode < 300 {
		if err := head.emit(ctx, stream, "headers", sdk.HeadersEvent{Status: response.StatusCode, Headers: headers}); err != nil {
			return nil, err
		}
		err := protocol.RelaySSEObserved(response.Body, renamed, func(frame []byte) error {
			return head.frame(ctx, stream, frame)
		}, func(body []byte) error {
			if usage.observe(body) {
				return head.emit(ctx, stream, "usage", usage.value())
			}
			return nil
		}, responseModel...)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, head.fail(ctx, stream, interruptReason(err), &sdk.Error{Code: "stream_failed",
				Message: "ZCode stream failed or ended before message_stop; no retry was made", Outcome: "uncertain"})
		}
		if err := head.flush(ctx, stream); err != nil {
			return nil, err
		}
		return sdk.ExecuteResult{Status: response.StatusCode, Outcome: "completed", Usage: usage.value()}, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, protocol.MaxBody+1))
	if err != nil || len(body) > protocol.MaxBody {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		failure := &sdk.Error{Code: "upstream", Message: "ZCode response is incomplete or too large", Outcome: "uncertain"}
		if err == nil {
			// A reply read past MaxBody without a read error is deterministic: a
			// sibling selection would repeat the paid work for it, so it is not handed off.
			head.report(ctx, stream, "body")
			if err := head.flush(ctx, stream); err != nil {
				return nil, err
			}
			return nil, failure
		}
		return nil, head.fail(ctx, stream, "body", failure)
	}
	status := response.StatusCode
	usage.observe(body)
	if observability && usage.value() != nil {
		if err := head.emit(ctx, stream, "usage", usage.value()); err != nil {
			return nil, err
		}
	}
	if failureStatus, failure, failed := protocol.Failure(body); failed {
		if status >= 200 && status < 300 {
			status = failureStatus
		}
		body = failure
		headers.Set("Content-Type", "application/json")
	} else if status >= 200 && status < 300 {
		value, err := protocol.ReadObject(body)
		if err != nil || value["type"] != "message" {
			return nil, head.fail(ctx, stream, "invalid_frame", &sdk.Error{Code: "upstream",
				Message: "ZCode returned an invalid Messages response", Outcome: "uncertain"})
		}
		var message struct {
			Content []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(body, &message) != nil || message.Content == nil {
			return nil, head.fail(ctx, stream, "invalid_frame", &sdk.Error{Code: "upstream",
				Message: "ZCode returned an incomplete Messages response", Outcome: "uncertain"})
		}
		body, err = protocol.Restore(body, renamed, responseModel...)
		if err != nil {
			// Restore re-encodes a reply that already parsed, so it fails here only
			// past MaxBody: the vendor delivered this reply in full, and a sibling
			// selection would deliver the same one.
			failure := &sdk.Error{Code: "upstream", Message: "ZCode returned invalid tool content", Outcome: "uncertain"}
			head.report(ctx, stream, "body")
			if err := head.flush(ctx, stream); err != nil {
				return nil, err
			}
			return nil, failure
		}
		headers.Set("Content-Type", "application/json")
	}
	if err := head.flush(ctx, stream); err != nil {
		return nil, err
	}
	if err := head.emit(ctx, stream, "headers", sdk.HeadersEvent{Status: status, Headers: headers}); err != nil {
		return nil, err
	}
	if err := head.emit(ctx, stream, "data", body); err != nil {
		return nil, err
	}
	return sdk.ExecuteResult{Status: status, Outcome: "completed", Usage: usage.value()}, nil
}
