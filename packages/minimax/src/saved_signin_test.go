package minimax

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestSavedSignInVerifiesRegionalAccountWithoutOAuth(t *testing.T) {
	const (
		startingTime = int64(1790000000000)
		profileID    = "fixture-real-user"
		profileEmail = "verified@example.invalid"
		accountClaim = "fixture-account-claim"
		refreshToken = "fixture-private-refresh"
	)
	jwt := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"account_id":"fixture-account-claim","sub":"fixture-sub","scope":"agent.default"}`)) + ".fixture"
	for _, item := range []struct {
		name, provider, realUserID, uid, token string
		profileStatus                          int
		expiredStart, expiredFinish            bool
		start, accepted                        bool
		reads                                  int32
	}{
		{name: "china", provider: China, realUserID: profileID, uid: profileID, start: true, accepted: true, reads: 1},
		{name: "global", provider: Global, realUserID: profileID, uid: profileID, start: true, accepted: true, reads: 1},
		{name: "verified uid without realUserID", provider: Global, uid: profileID, start: true, accepted: true, reads: 1},
		{name: "legacy uid from same token", provider: China, uid: accountClaim, token: jwt, start: true, accepted: true, reads: 1},
		{name: "explicit mismatched user", provider: Global, realUserID: accountClaim, uid: accountClaim, token: jwt, start: true, reads: 1},
		{name: "uid does not match live profile or token", provider: China, uid: "different-user", token: jwt, start: true, reads: 1},
		{name: "contradictory saved ids", provider: Global, realUserID: profileID, uid: accountClaim},
		{name: "missing saved identity", provider: Global},
		{name: "expired at start", provider: China, realUserID: profileID, uid: profileID, expiredStart: true},
		{name: "expired before verification", provider: Global, realUserID: profileID, uid: profileID, expiredFinish: true, start: true},
		{name: "wrong region token refused", provider: Global, realUserID: profileID, uid: profileID, profileStatus: http.StatusUnauthorized, start: true, reads: 1},
	} {
		t.Run(item.name, func(t *testing.T) {
			var now atomic.Int64
			now.Store(startingTime)
			expires := startingTime + 60_000
			if item.expiredStart {
				expires = startingTime
			}
			access := item.token
			if access == "" {
				access = "fixture-private-access"
			}
			site := DefaultSites()[item.provider]
			var requests atomic.Int32
			transport := coreDoer(func(request *http.Request) (*http.Response, error) {
				requests.Add(1)
				if request.Method != http.MethodGet || request.URL.Path != "/v1/api/user/info" ||
					request.URL.Scheme+"://"+request.URL.Host != site.Agent || request.URL.Query().Get("lang") != site.Lang ||
					request.URL.Query().Get("user_id") != "0" || request.Header.Get("Authorization") != "Bearer "+access {
					t.Error("import did not use the exact regional read-only identity request")
					return coreResponse(http.StatusBadRequest, `{}`, "application/json"), nil
				}
				if item.profileStatus != 0 {
					return coreResponse(item.profileStatus, `{}`, "application/json"), nil
				}
				return coreResponse(http.StatusOK, fmt.Sprintf(`{"data":{"user_info":{"real_user_id":%q,"email":%q}}}`, profileID, profileEmail), "application/json"), nil
			})
			fixture := newCoreHarness(t, NewModule(coreOptions(&now, transport)))
			scope := sdk.Scope{Provider: item.provider}
			record := map[string]any{"type": "oauth", "access": access, "refresh": refreshToken,
				"expires": expires, "uid": item.uid, "accountId": "stale@example.invalid", "email": "stale@example.invalid"}
			if item.realUserID != "" {
				record["realUserID"] = item.realUserID
			}
			started, _ := fixture.invoke(sdk.MethodAuthStart, scope, sdk.AuthStartRequest{
				Method: sdk.SavedSignInMethod, Input: raw(map[string]string{"record": string(raw(record))}),
			}, nil)
			if requests.Load() != 0 {
				t.Fatal("preparing the private continuation contacted MiniMax")
			}
			if !item.start {
				if started.Error == nil || started.Error.Code != "reauthorization_required" || len(started.Result) != 0 {
					t.Fatalf("invalid saved record did not fail closed: %v", started.Error)
				}
				return
			}
			var challenge sdk.AuthStartResult
			if started.Error != nil || json.Unmarshal(started.Result, &challenge) != nil || len(challenge.Continuation) == 0 ||
				challenge.URL != "" || challenge.UserCode != "" || challenge.PollAfterMs != 0 ||
				strings.Contains(string(started.Result), access) || strings.Contains(string(started.Result), refreshToken) {
				t.Fatalf("saved preparation returned an interactive or credential-bearing challenge: %v", started.Error)
			}
			finish := sdk.AuthFinishRequest{Continuation: challenge.Continuation}
			other := Global
			if item.provider == Global {
				other = China
			}
			foreign, _ := fixture.invoke(sdk.MethodAuthFinish, sdk.Scope{Provider: other}, finish, nil)
			if foreign.Error == nil || len(foreign.Result) != 0 || requests.Load() != 0 {
				t.Fatal("a foreign provider completed or dispatched a saved sign-in")
			}
			if item.expiredFinish {
				now.Store(expires)
			}
			finished, _ := fixture.invoke(sdk.MethodAuthFinish, scope, finish, nil)
			if requests.Load() != item.reads {
				t.Fatalf("saved sign-in sent %d requests, want %d", requests.Load(), item.reads)
			}
			if item.accepted {
				var result sdk.AuthResult
				var credentials Credentials
				if finished.Error != nil || json.Unmarshal(finished.Result, &result) != nil ||
					json.Unmarshal(result.Credentials, &credentials) != nil || result.Pending || result.ExpiresAt != expires ||
					result.ID != accountID(item.provider, profileID) || result.Name != profileEmail ||
					credentials.ID != result.ID || credentials.Site != item.provider || credentials.UserID != profileID ||
					credentials.Access != access || credentials.Refresh != refreshToken || credentials.ExpiresAt != expires {
					t.Fatalf("saved sign-in did not preserve exact tokens and verified account: %v", finished.Error)
				}
				if item.token == jwt && (credentials.Subject != accountClaim || credentials.SubjectKind != "account_id") {
					t.Fatal("import lost the same token subject evidence as device sign-in")
				}
			} else if finished.Error == nil || finished.Error.Code != "reauthorization_required" || len(finished.Result) != 0 ||
				strings.Contains(finished.Error.Message, access) || strings.Contains(finished.Error.Message, refreshToken) {
				t.Fatalf("unverified saved sign-in did not fail closed: %v", finished.Error)
			}
			replay, _ := fixture.invoke(sdk.MethodAuthFinish, scope, finish, nil)
			if replay.Error == nil || len(replay.Result) != 0 || requests.Load() != item.reads {
				t.Fatal("a consumed saved sign-in continuation was replayed")
			}
		})
	}
}
