package commandcode

import (
	"context"
	"encoding/hex"
	"encoding/json"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func savedSignInRefused(message string) *sdk.Error {
	return &sdk.Error{Code: "reauthorization_required", Message: message, Outcome: "not-started"}
}

func savedSignInScope(call sdk.Call) bool {
	return call.Scope.Account == "" && call.Scope.Generation == 0 && len(call.Auth) == 0
}

func savedSignInStart(ctx context.Context, call sdk.Call, stream *sdk.Stream, input sdk.AuthStartRequest) (sdk.AuthStartResult, error) {
	if !savedSignInScope(call) || input.RedirectURI != "" {
		return sdk.AuthStartResult{}, invalid("Saved sign-in does not replace a selected account or use a redirect")
	}
	var fields struct {
		Record string `json:"record"`
	}
	var record struct {
		Type     string `json:"type"`
		Key      string `json:"key"`
		Metadata struct {
			UserID string `json:"userId"`
		} `json:"metadata"`
	}
	if decode(input.Input, &fields) != nil || len(fields.Record) > 16<<10 ||
		decode([]byte(fields.Record), &record) != nil || record.Type != "api" || validKey(record.Key) != nil {
		return sdk.AuthStartResult{}, savedSignInRefused("Command Code saved sign-in has no usable API key")
	}
	handle, err := opaque()
	if err != nil {
		return sdk.AuthStartResult{}, err
	}
	value, err := json.Marshal(credentials{Key: record.Key, UserID: record.Metadata.UserID})
	if err != nil {
		return sdk.AuthStartResult{}, err
	}
	if err := swapSavedSignIn(ctx, stream, handle, "0", value); err != nil {
		return sdk.AuthStartResult{}, err
	}
	return sdk.AuthStartResult{Continuation: json.RawMessage(`{"saved":"` + handle + `"}`)}, nil
}

func swapSavedSignIn(ctx context.Context, stream *sdk.Stream, handle, version string, value json.RawMessage) error {
	var result sdk.StateCASResult
	if err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{Key: "saved." + handle, Version: version, Value: value}, &result); err != nil {
		return err
	}
	if !result.Swapped {
		return &sdk.Error{Code: "conflict", Message: "Command Code saved sign-in continuation changed", Outcome: "not-started"}
	}
	return nil
}

func (controller *controller) savedSignInFinish(ctx context.Context, call sdk.Call, stream *sdk.Stream, handle string) (sdk.AuthResult, error) {
	if !savedSignInScope(call) || len(handle) != 64 {
		return sdk.AuthResult{}, invalid("Invalid Command Code saved sign-in continuation")
	}
	if _, err := hex.DecodeString(handle); err != nil {
		return sdk.AuthResult{}, invalid("Invalid Command Code saved sign-in continuation")
	}
	var state sdk.StateValue
	if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: "saved." + handle}, &state); err != nil {
		return sdk.AuthResult{}, err
	}
	var previous credentials
	if !state.Found || decode(state.Value, &previous) != nil || validKey(previous.Key) != nil {
		return sdk.AuthResult{}, savedSignInRefused("Command Code saved sign-in continuation is unavailable")
	}
	if err := swapSavedSignIn(ctx, stream, handle, state.Version, json.RawMessage(`{}`)); err != nil {
		return sdk.AuthResult{}, err
	}
	result, err := controller.validateKey(ctx, call, stream, previous.Key)
	if err != nil {
		return sdk.AuthResult{}, err
	}
	var verified credentials
	if decode(result.Credentials, &verified) != nil || previous.UserID != "" && previous.UserID != verified.UserID {
		return sdk.AuthResult{}, savedSignInRefused("Command Code could not verify the saved user")
	}
	return result, nil
}
