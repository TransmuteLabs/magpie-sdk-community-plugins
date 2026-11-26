package minimax

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/yetone/magpie/pkg/extension"
)

type savedMiniMaxFlow struct {
	Credentials     Credentials
	ExpectedUser    string
	SubjectFallback bool
	Deadline        int64
}

func savedSignInError(message string) error {
	return &sdk.Error{Code: "reauthorization_required", Message: message, Outcome: "not-started"}
}

func savedSignInScope(call sdk.Call) bool {
	return call.Scope.Account == "" && call.Scope.Generation == 0 && !nonempty(call.Auth)
}

func (owner *module) savedSignInStart(ctx context.Context, call sdk.Call, stream *sdk.Stream, site Site, input json.RawMessage) (sdk.AuthStartResult, error) {
	if !savedSignInScope(call) {
		return sdk.AuthStartResult{}, denied("MiniMax saved sign-in cannot replace a selected account")
	}
	var fields struct {
		Record string `json:"record"`
	}
	var record struct {
		Type       string `json:"type"`
		Access     string `json:"access"`
		Refresh    string `json:"refresh"`
		Expires    int64  `json:"expires"`
		UID        string `json:"uid"`
		RealUserID string `json:"realUserID"`
	}
	if !utf8.Valid(input) || decode(input, &fields) != nil || len(fields.Record) > 64<<10 ||
		decode(json.RawMessage(fields.Record), &record) != nil || record.Type != "oauth" ||
		!validSavedToken(record.Access) || !validSavedToken(record.Refresh) {
		return sdk.AuthStartResult{}, savedSignInError("MiniMax saved sign-in has no usable OAuth credentials")
	}
	now := owner.options.Now()
	if record.Expires <= now.UnixMilli() {
		return sdk.AuthStartResult{}, savedSignInError("MiniMax saved access token expired before import")
	}
	expectedUser := strings.TrimSpace(record.RealUserID)
	subjectFallback := expectedUser == ""
	savedUID := strings.TrimSpace(record.UID)
	if subjectFallback {
		expectedUser = savedUID
	}
	if expectedUser == "" || len(expectedUser) > 256 || savedUID != "" && savedUID != expectedUser {
		return sdk.AuthStartResult{}, savedSignInError("MiniMax saved sign-in has no consistent user identity")
	}
	credentials := Credentials{Site: site.ID, Access: record.Access, Refresh: record.Refresh, ExpiresAt: record.Expires}
	if claims := tokenClaims(record.Access); claims != nil {
		scopes := claims["scope"]
		if scopes == nil {
			scopes = claims["scp"]
		}
		if scopes != nil && !hasAgentScope(scopes) {
			return sdk.AuthStartResult{}, savedSignInError("MiniMax saved token does not grant the agent scope")
		}
		for _, kind := range []string{"account_id", "sub"} {
			if subject := text(claims[kind]); subject != "" {
				credentials.Subject, credentials.SubjectKind = subject, kind
				break
			}
		}
	}
	flow := savedMiniMaxFlow{Credentials: credentials, ExpectedUser: expectedUser,
		SubjectFallback: subjectFallback, Deadline: min(record.Expires, now.Add(10*time.Minute).UnixMilli())}
	state := raw(flow)
	if len(state) > 64<<10 {
		return sdk.AuthStartResult{}, savedSignInError("MiniMax saved sign-in exceeds the import size limit")
	}
	id := strings.ReplaceAll(randomID(), "-", "")
	if err := swapSavedSignIn(ctx, stream, id, "0", state); err != nil {
		return sdk.AuthStartResult{}, err
	}
	return sdk.AuthStartResult{Continuation: raw(continuation{ID: id, Method: sdk.SavedSignInMethod})}, nil
}

func validSavedToken(token string) bool {
	return token != "" && len(token) <= 32768 && strings.IndexFunc(token, func(char rune) bool {
		return char <= ' ' || char >= 127
	}) < 0
}

func swapSavedSignIn(ctx context.Context, stream *sdk.Stream, id, version string, state json.RawMessage) error {
	var result sdk.StateCASResult
	if err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{Key: "saved." + id, Version: version, Value: state}, &result); err != nil {
		return err
	}
	if !result.Swapped {
		return &sdk.Error{Code: "conflict", Message: "MiniMax saved sign-in continuation changed"}
	}
	return nil
}

func (owner *module) savedSignInFinish(ctx context.Context, call sdk.Call, stream *sdk.Stream, site Site, id string) (sdk.AuthResult, error) {
	if !savedSignInScope(call) {
		return sdk.AuthResult{}, denied("MiniMax saved sign-in cannot replace a selected account")
	}
	var stored sdk.StateValue
	var flow savedMiniMaxFlow
	if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: "saved." + id}, &stored); err != nil {
		return sdk.AuthResult{}, err
	}
	if !stored.Found || decode(stored.Value, &flow) != nil || flow.Credentials.Site != site.ID || flow.ExpectedUser == "" {
		return sdk.AuthResult{}, denied("MiniMax saved sign-in continuation is unavailable for this region")
	}
	if err := swapSavedSignIn(ctx, stream, id, stored.Version, json.RawMessage(`{}`)); err != nil {
		return sdk.AuthResult{}, err
	}
	now := owner.options.Now().UnixMilli()
	if now >= flow.Deadline {
		return sdk.AuthResult{}, savedSignInError("MiniMax saved sign-in expired before verification")
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Duration(flow.Deadline-now)*time.Millisecond)
	defer cancel()
	credentials := flow.Credentials
	client := &SelectedClient{owner: owner, site: site, credentials: credentials, call: call, stream: stream}
	profile, err := client.identity(checkCtx)
	if checkCtx.Err() != nil {
		return sdk.AuthResult{}, checkCtx.Err()
	}
	if err != nil || (profile.UserID != flow.ExpectedUser && !(flow.SubjectFallback && credentials.Subject == flow.ExpectedUser)) {
		return sdk.AuthResult{}, savedSignInError("MiniMax could not verify the saved user in the selected region")
	}
	if owner.options.Now().UnixMilli() >= flow.Deadline {
		return sdk.AuthResult{}, savedSignInError("MiniMax saved sign-in expired during verification")
	}
	credentials.ID = accountID(site.ID, profile.UserID)
	credentials.UserID, credentials.Email, credentials.Name = profile.UserID, profile.Email, profile.Name
	return authResult(credentials), nil
}
