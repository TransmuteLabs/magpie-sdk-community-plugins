package zcode

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/protocol"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type catalogRelease struct {
	location     string
	account      string
	generation   uint64
	downloadedAt time.Time
	body         []byte
}

func (owner *module) modelCatalog(ctx context.Context, stream *sdk.Stream, scope sdk.Scope, plan, endpoint string) ([]sdk.Model, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	state, err := currentInstance(ctx)
	if err != nil {
		return nil, err
	}
	started := owner.options.Now()
	state.mu.Lock()
	state.catalogRead++
	read := state.catalogRead
	state.mu.Unlock()
	path := "/api/v1/client/configs?app_version=" + url.QueryEscape(ClientVersion) + "&platform=" + url.QueryEscape(platform())
	response, err := owner.vendorRequest(ctx, stream, http.MethodGet, owner.zcodeOrigin()+path, nil, nil)
	if err != nil {
		return nil, err
	}
	data, err := responseData(response)
	configs := mapObject(data["configs"])
	location, valid := configs["builtin_provider_config_json"].(string)
	if err != nil || !valid {
		if err == nil {
			state.mu.Lock()
			if state.catalogRead == read {
				state.catalogRelease = catalogRelease{}
			}
			state.mu.Unlock()
		}
		return nil, protocol.ErrInvalid
	}
	address, err := url.Parse(location)
	if err != nil || address.User != nil || address.Fragment != "" || address.Host == "" ||
		address.Scheme != "https" && !(address.Scheme == "http" && net.ParseIP(address.Hostname()).IsLoopback()) {
		return nil, unsupported("Provider configuration names an untrusted or malformed public resource")
	}
	state.mu.Lock()
	cached := state.catalogRelease
	if cached.location != location && state.catalogRead == read {
		state.catalogRelease = catalogRelease{}
	}
	state.mu.Unlock()
	now := owner.options.Now()
	if cached.location == location && cached.account == scope.Account && cached.generation == scope.Generation &&
		!now.Before(cached.downloadedAt) && now.Sub(cached.downloadedAt) < time.Hour {
		return configuredModels(cached.body, plan, endpoint)
	}
	public, err := owner.vendorRequest(ctx, stream, http.MethodGet, address.String(), nil, nil)
	if err != nil || public.Status < 200 || public.Status >= 300 {
		return nil, &sdk.Error{Code: "upstream", Message: "Provider configuration could not be read"}
	}
	models, err := resolveConfiguredModels(public.Data, plan, endpoint)
	if err != nil {
		return nil, err
	}
	if body, err := json.Marshal(public.Data); err == nil && len(body) <= 4<<20 {
		state.mu.Lock()
		if state.catalogRead == read && !state.closed && ctx.Err() == nil {
			state.catalogRelease = catalogRelease{location: location, account: scope.Account,
				generation: scope.Generation, downloadedAt: started, body: body}
		}
		state.mu.Unlock()
	}
	return models, nil
}

func (owner *module) discoveredModels(ctx context.Context, stream *sdk.Stream, scope sdk.Scope, account Credentials) ([]sdk.Model, error) {
	plan := "account:" + account.Site + "-" + account.Kind + "-coding-plan"
	endpoint := strings.TrimSuffix(owner.options.Endpoints.forAccount(account), "/v1/messages")
	if account.Kind == "start" {
		// Both Start sites share the ZAI catalog rule. The request envelope
		// still names the site of the selected sign-in.
		plan = "account:zai-start-plan"
	}
	models, err := owner.modelCatalog(ctx, stream, scope, plan, endpoint)
	if err != nil {
		return nil, err
	}
	if account.Kind == "start" {
		available, err := owner.startEntitlement(ctx, stream, account, false)
		if err != nil {
			return nil, err
		}
		filtered := make([]sdk.Model, 0, len(models))
		for _, model := range models {
			if available.Models[strings.ToLower(model.ID)] {
				model.Free = true
				filtered = append(filtered, model)
			}
		}
		filtered = appendGiftModels(filtered, models, available, false)
		return filtered, nil
	}
	available, err := owner.paidEntitlement(ctx, stream, account)
	if err != nil {
		return nil, err
	}
	if !available {
		if giftSession(account, owner.options.Now()) {
			if gift, err := owner.startEntitlement(ctx, stream, account, false); err == nil {
				free := appendGiftModels(nil, models, gift, false)
				return appendGiftModels(free, models, gift, true), nil
			}
		}
		return nil, unsupported("The selected paid entitlement is not currently available")
	}
	if giftSession(account, owner.options.Now()) {
		if gift, err := owner.startEntitlement(ctx, stream, account, false); err == nil {
			models = appendGiftModels(models, models, gift, true)
		}
	}
	return models, nil
}
