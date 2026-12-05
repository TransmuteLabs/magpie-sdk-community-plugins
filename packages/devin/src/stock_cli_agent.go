package devin

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	sdk "github.com/yetone/magpie/pkg/extension"
)

//go:embed stock-cli-profile.json
var stockCLIDeclaration []byte

func stockCLIDescribe(manifest sdk.Manifest) (sdk.Manifest, error) {
	var stock struct {
		Version string
		API     int
		Agent   sdk.AgentDescriptor
		Service sdk.ServiceDescriptor
		Action  sdk.ActionDescriptor
	}
	if err := json.Unmarshal(stockCLIDeclaration, &stock); err != nil {
		return sdk.Manifest{}, err
	}
	index := slices.IndexFunc(manifest.Agents, func(agent sdk.AgentDescriptor) bool { return agent.ID == AgentID })
	if index < 0 || stock.Agent.ID != AgentID {
		return sdk.Manifest{}, agentFailure("Missing Devin CLI profile declaration")
	}
	manifest.Agents[index] = stock.Agent
	removedActions := make(map[string]bool)
	removedInbounds := make(map[string]bool)
	manifest.AccountOperations = slices.DeleteFunc(slices.Clone(manifest.AccountOperations), func(operation sdk.AccountOperationDescriptor) bool {
		if operation.Agent != stock.Agent.ID {
			return false
		}
		removedActions[operation.Action] = true
		removedInbounds[(codec.AccountAdapter{Kind: codec.AccountKind(operation.ID)}).ID()] = true
		return true
	})
	for _, operation := range manifest.AccountOperations {
		delete(removedActions, operation.Action)
	}
	manifest.Actions = slices.DeleteFunc(slices.Clone(manifest.Actions), func(action sdk.ActionDescriptor) bool {
		return removedActions[action.ID]
	})
	manifest.Inbounds = slices.DeleteFunc(slices.Clone(manifest.Inbounds), func(inbound sdk.InboundDescriptor) bool {
		return removedInbounds[inbound.ID]
	})
	if len(manifest.AccountOperations) == 0 {
		manifest.AccountOperations = nil
		manifest.Contract.Capabilities = slices.DeleteFunc(slices.Clone(manifest.Contract.Capabilities), func(capability sdk.Capability) bool {
			return capability == sdk.NativeAccountOperations
		})
	}
	manifest.Version = stock.Version
	manifest.Contract.Version.Minor = stock.API
	manifest.Compatibility.HostAPI = fmt.Sprintf("^1.%d", stock.API)
	manifest.Services = append(manifest.Services, stock.Service)
	manifest.Actions = append(manifest.Actions, stock.Action)
	return manifest, manifest.Validate()
}

// NewStockCLIAgent constructs the opt-in distribution with a host-managed
// portal. Existing distributions keep their original launch descriptors.
func NewStockCLIAgent(options ModuleOptions, desktop bool) (sdk.Module, error) {
	var manifest sdk.Manifest
	if desktop {
		module, err := NewDesktopAgent(options)
		if err != nil {
			return sdk.Module{}, err
		}
		manifest = module.Manifest
	} else if err := json.Unmarshal(agentDeclaration, &manifest); err != nil {
		return sdk.Module{}, err
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return sdk.Module{}, agentFailure("The stock Devin CLI profile requires Linux or macOS")
	}
	manifest, err := stockCLIDescribe(manifest)
	if err != nil {
		return sdk.Module{}, err
	}
	return newAgentManifest(options, manifest)
}

func StockCLIPortalManifest() (sdk.Manifest, error) {
	var manifest sdk.Manifest
	if err := json.Unmarshal(agentDeclaration, &manifest); err != nil {
		return sdk.Manifest{}, err
	}
	manifest, err := stockCLIDescribe(manifest)
	if err != nil {
		return sdk.Manifest{}, err
	}
	return sdk.ServiceManifest(manifest, "devin-cli-portal")
}
