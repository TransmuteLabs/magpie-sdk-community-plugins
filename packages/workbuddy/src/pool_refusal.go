package workbuddy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	sdk "github.com/yetone/magpie/pkg/extension"
)

const flashPoolStateKey = "quota.flash-pool"
const flashPoolErrorType = "rate_limit_exceeded"
const flashPoolErrorText = "usage limit reached"
const flashPoolResponseLimit = 64 << 10

func flashPoolRefusal(status int, model, encoding string, body []byte, now int64) (sdk.ExecuteResult, int64) {
	if status != http.StatusTooManyRequests || !windowModel(model, freeWindowAI) || len(body) > flashPoolResponseLimit {
		return sdk.ExecuteResult{}, 0
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
	case "gzip":
		decoded, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return sdk.ExecuteResult{}, 0
		}
		defer decoded.Close()
		body, err = io.ReadAll(io.LimitReader(decoded, flashPoolResponseLimit+1))
		if err != nil || len(body) > flashPoolResponseLimit {
			return sdk.ExecuteResult{}, 0
		}
	default:
		return sdk.ExecuteResult{}, 0
	}
	var reply struct {
		Error struct {
			Type    string
			Message string
		}
	}
	if json.Unmarshal(body, &reply) != nil || reply.Error.Type != flashPoolErrorType ||
		!strings.HasPrefix(strings.ToLower(reply.Error.Message), flashPoolErrorText) {
		return sdk.ExecuteResult{}, 0
	}
	reset, ok := windowReset(reply.Error.Message)
	if !ok || reset <= now || reset-now > freeWindowSpanMs {
		return sdk.ExecuteResult{}, 0
	}
	window := sdk.RequestFailureWindow{
		ID:      "workbuddy.flash-pool",
		Models:  freeWindowCard(freeWindowAI, 0, reset, true).Models,
		ResetAt: time.UnixMilli(reset).UTC().Format(time.RFC3339),
	}
	return sdk.RefusedExecution(sdk.RequestRecoveryRequest{
		Step: "workbuddy.flash-chat", Evidence: "rejected-before-effect",
		Facts: sdk.RequestFailureFacts{
			Status: status, Type: flashPoolErrorType, Message: flashPoolErrorText,
			Operation: sdk.MethodProviderExecute, Phase: "response", Complete: true,
		},
		Rules: []sdk.RequestFailureRule{{
			ID: "workbuddy.flash-quota", Status: []int{http.StatusTooManyRequests},
			Type: flashPoolErrorType, Contains: flashPoolErrorText,
			Operation: sdk.MethodProviderExecute, Phase: "response", Class: "quota", Scope: "model",
		}},
	}, []sdk.RequestFailureWindow{window}), reset
}

func flashPoolReset(ctx context.Context, stream *sdk.Stream) (sdk.StateValue, int64, error) {
	var state sdk.StateValue
	if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: flashPoolStateKey}, &state); err != nil {
		return sdk.StateValue{}, 0, err
	}
	if !state.Found && state.Version == "" {
		state.Version = "0"
	}
	version, err := sdk.ParseUsageRevision(state.Version)
	if err != nil {
		return sdk.StateValue{}, 0, err
	}
	if (state.Found && version == 0) || (!state.Found && version != 0) {
		return sdk.StateValue{}, 0, errors.New("invalid flash pool state version")
	}
	var reset int64
	if state.Found && json.Unmarshal(state.Value, &reset) != nil {
		reset = 0
	}
	return state, reset, nil
}

func rememberFlashPoolReset(ctx context.Context, stream *sdk.Stream, reset int64) {
	value, _ := json.Marshal(reset)
	for range 3 {
		state, held, err := flashPoolReset(ctx, stream)
		if err != nil || held >= reset {
			return
		}
		var written sdk.StateCASResult
		err = stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{
			Key: flashPoolStateKey, Version: state.Version, Value: value,
		}, &written)
		if err != nil || written.Swapped {
			return
		}
	}
}
