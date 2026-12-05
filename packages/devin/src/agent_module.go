package devin

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	codec "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin/codec"
	sdk "github.com/yetone/magpie/pkg/extension"
)

//go:embed magpie-agent.json
var agentDeclaration []byte

//go:embed desktop-agent.json
var desktopAgentDeclaration []byte

//go:embed desktop-registry-agent.json
var desktopRegistryAgentDeclaration []byte

const (
	AgentID        = "devin-native"
	DesktopAgentID = "devin-desktop"
)

type agentOwner struct {
	manifest sdk.Manifest
}

type agentOptions struct {
	Gateway        string                   `json:"gateway"`
	Key            string                   `json:"key"`
	Launcher       string                   `json:"launcher,omitempty"`
	PortalEndpoint string                   `json:"portalEndpoint,omitempty"`
	PortalKey      string                   `json:"portalKey,omitempty"`
	OwnedFiles     []sdk.ActionSettingFile  `json:"ownedFiles,omitempty"`
	Models         json.RawMessage          `json:"models"`
	Field          string                   `json:"field,omitempty"`
	Value          string                   `json:"value,omitempty"`
	Previous       json.RawMessage          `json:"previous,omitempty"`
	PriorModels    json.RawMessage          `json:"priorModels,omitempty"`
	DecisionModels []sdk.AgentDecisionModel `json:"decisionModels,omitempty"`
}

func NewAgent(options ModuleOptions) (sdk.Module, error) {
	return newAgent(options, agentDeclaration)
}

func NewDesktopAgent(options ModuleOptions) (sdk.Module, error) {
	return newDesktopAgent(options, agentDeclaration, desktopAgentDeclaration)
}

func newAgent(options ModuleOptions, declaration []byte) (sdk.Module, error) {
	var manifest sdk.Manifest
	if err := json.Unmarshal(declaration, &manifest); err != nil {
		return sdk.Module{}, err
	}
	return newAgentManifest(options, manifest)
}

func newDesktopAgent(options ModuleOptions, declaration, desktopDeclaration []byte) (sdk.Module, error) {
	var manifest sdk.Manifest
	if err := json.Unmarshal(declaration, &manifest); err != nil {
		return sdk.Module{}, err
	}
	var desktop sdk.AgentDescriptor
	if err := decodeParams(desktopDeclaration, &desktop); err != nil {
		return sdk.Module{}, err
	}
	if desktop.ID != DesktopAgentID || desktop.Launch == nil || desktop.Launch.Model != "" || len(desktop.Fields) != 0 {
		return sdk.Module{}, agentFailure("Invalid Devin Desktop agent declaration")
	}
	if runtime.GOOS != "darwin" {
		desktop.Launch.ManagedProfile = false
	} else {
		desktop = sdk.AgentDescriptor{}
		if err := decodeParams(desktopRegistryAgentDeclaration, &desktop); err != nil {
			return sdk.Module{}, err
		}
		index := slices.IndexFunc(manifest.Agents, func(agent sdk.AgentDescriptor) bool { return agent.ID == AgentID })
		if index < 0 || manifest.Agents[index].Launch == nil {
			return sdk.Module{}, agentFailure("Missing Devin CLI agent declaration")
		}
		cli := &manifest.Agents[index]
		cli.Name = "Devin CLI"
		cli.Launch.Executable = "desktop-portal"
		cli.Launch.Args = map[string]string{"--magpie-mode": "cli"}
		// The host scans plain tokens across argv, including prompt text.
		// Keep command parsing and the local sign-in in the CLI launcher.
		cli.Launch.Plain = nil
	}
	manifest.Contract.Version.Minor = sdk.AgentLaunchExecutableAPIMinor
	if runtime.GOOS == "darwin" {
		manifest.Contract.Version.Minor = sdk.AgentExternalRegistryAPIMinor
	}
	manifest.Compatibility.HostAPI = fmt.Sprintf("^1.%d", manifest.Contract.Version.Minor)
	manifest.Agents = append(manifest.Agents, desktop)
	return newAgentManifest(options, manifest)
}

func newAgentManifest(options ModuleOptions, manifest sdk.Manifest) (sdk.Module, error) {
	module, err := NewModule(options)
	if err != nil {
		return sdk.Module{}, err
	}
	manifest.Entry = module.Manifest.Entry
	owner := &agentOwner{manifest: manifest}
	module.Manifest = manifest
	module.Handlers[sdk.MethodAgentInspect] = owner.inspect
	module.Handlers[sdk.MethodAgentPlan] = owner.plan
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.HTTPFactory == nil {
		options.HTTPFactory = defaultHTTPFactory
	}
	provider := &providerOwner{options: options}
	module.Actions = make(map[string]sdk.Handler)
	for _, declaration := range manifest.AccountOperations {
		module.Actions[declaration.Action] = provider.accountOperation
		module.Inbounds = append(module.Inbounds, codec.AccountAdapter{Kind: codec.AccountKind(declaration.ID)})
	}
	module.Inbounds = append(module.Inbounds, &pairedAdapter{desktop: true})
	_, agentAssignments := manifest.AccountOperation(string(codec.ModelAssignment))
	if task, found := manifest.AccountTask(ProviderID, cacheTaskID); found {
		module.Actions[task.Action] = provider.cacheTask
	}
	start := module.Start
	module.Start = func(ctx context.Context, configuration sdk.ModuleContext) (sdk.ModuleReady, func(), error) {
		if len(configuration.Config.Values) > 0 {
			var values map[string]json.RawMessage
			if err := decodeParams(configuration.Config.Values, &values); err != nil || values == nil {
				return sdk.ModuleReady{}, nil, agentFailure("Invalid Devin retry configuration")
			}
			if err := manifest.ValidateModuleConfig(configuration.Config.Values); err != nil {
				return sdk.ModuleReady{}, nil, agentFailure("Invalid Devin retry configuration")
			}
			delete(values, sdk.FinalRetryCountSetting)
			delete(values, sdk.FinalRetryWaitSetting)
			var err error
			configuration.Config.Values, err = json.Marshal(values)
			if err != nil {
				return sdk.ModuleReady{}, nil, agentFailure("Invalid Devin provider configuration")
			}
		}
		ready, dispose, err := start(ctx, configuration)
		if err == nil {
			state, ok := ready.State.(*providerState)
			if !ok {
				return sdk.ModuleReady{}, dispose, agentFailure("Missing Devin agent provider state")
			}
			state.agentAssignments = manifest.Contract.Has(sdk.NativeAccountOperations) && agentAssignments
			state.inferenceHandoff = manifest.Contract.Has(sdk.RequestInferenceTransportHandoff)
			state.richQuota = true
			_, state.cacheTasks = manifest.AccountTask(ProviderID, cacheTaskID)
		}
		return ready, dispose, err
	}
	return module, module.Validate()
}

func agentFailure(message string) error {
	return &sdk.Error{Code: "invalid_params", Message: message, Outcome: "not-started"}
}

func (owner *agentOwner) binding(id string, value *sdk.AgentBindingSnapshot) (sdk.AgentDescriptor, error) {
	index := slices.IndexFunc(owner.manifest.Agents, func(agent sdk.AgentDescriptor) bool {
		return agent.ID == id
	})
	if index < 0 || value == nil {
		return sdk.AgentDescriptor{}, agentFailure("Devin requires its current host-owned agent binding")
	}
	descriptor := owner.manifest.Agents[index]
	if sdk.ValidateAgentBindingSnapshot(owner.manifest, descriptor, value) != nil {
		return sdk.AgentDescriptor{}, agentFailure("Devin requires its current host-owned agent binding")
	}
	if value.Values["model"] != "" {
		if _, err := nativeAgentModel(value.Values["model"]); err != nil {
			return sdk.AgentDescriptor{}, err
		}
	}
	return descriptor, nil
}

func agentHasModelField(descriptor sdk.AgentDescriptor) bool {
	return slices.ContainsFunc(descriptor.Fields, func(field sdk.AgentField) bool {
		return field.Key == "model"
	})
}

func nativeAgentModel(value string) (string, error) {
	value = strings.TrimPrefix(value, "magpie/")
	if value == "" || len(value) > 8192 || strings.HasPrefix(value, "-") ||
		strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") ||
		strings.ContainsFunc(value, func(char rune) bool { return unicode.IsSpace(char) || unicode.IsControl(char) }) {
		return "", agentFailure("Select an explicit gateway model for Devin")
	}
	return value, nil
}

func agentLoopback(value string) bool {
	address, err := url.Parse(value)
	if err != nil || address.Scheme != "http" && address.Scheme != "https" ||
		address.Host == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" ||
		address.Path != "" && address.Path != "/" {
		return false
	}
	host := address.Hostname()
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

// Desktop's local launcher requires an explicit HTTP host and port.
func desktopGatewayOrigin(value string) bool {
	if strings.ContainsAny(value, "?#%") || strings.ContainsFunc(value, func(char rune) bool {
		return unicode.IsSpace(char) || unicode.IsControl(char)
	}) {
		return false
	}
	address, err := url.Parse(value)
	if err != nil || address.Scheme != "http" || address.User != nil || address.Path != "" {
		return false
	}
	host, port, err := net.SplitHostPort(address.Host)
	if err != nil || address.Host != net.JoinHostPort(host, port) || strings.Trim(port, "0123456789") != "" {
		return false
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && !ip.Is4In6() && ip.IsLoopback()
}

func (owner *agentOwner) inspect(ctx context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var request sdk.AgentInspectRequest
	if err := decodeParams(call.Params, &request); err != nil {
		return nil, err
	}
	descriptor, err := owner.binding(request.ID, request.Binding)
	if err != nil {
		return nil, err
	}
	detail := "Selected model from the current host-owned Devin agent binding"
	switch request.ID {
	case AgentID:
		detail = "Native Connect chat/catalog and selected-account bootstrap with session identifiers"
		if slices.Contains(descriptor.ConfigFiles, cliProfileCredentialPath) {
			detail = "Standalone Devin CLI using its existing profile and a host-owned portal"
		} else if runtime.GOOS == "darwin" && owner.manifest.Contract.Version.Minor >= sdk.AgentProfileExecutableAPIMinor {
			detail = "Standalone Devin CLI with its own Magpie profile and local model catalog"
		}
	case DesktopAgentID:
		detail = "Private Devin Desktop profile launcher through the local portal"
		if len(descriptor.ConfigFiles) != 0 {
			current, err := desktopRegistrySnapshot(request.Settings)
			if err != nil {
				return nil, err
			}
			if request.Binding.Connected {
				var options agentOptions
				if err := decodeParams(request.Options, &options); err != nil {
					return nil, err
				}
				entry, err := devinLocalRegistryEntry(options.Launcher)
				if err != nil {
					return nil, err
				}
				if _, err := desktopRegistryFiles(current, sdk.ActionSettingFile{}, entry, true, true); err != nil {
					return nil, agentFailure(err.Error())
				}
			}
			detail = "Reopen Devin Desktop to switch Devin Local in its existing profile"
		}
	}
	return sdk.AgentInspectResult{Connected: request.Binding.Connected, Values: request.Binding.Clone().Values,
		Detail: detail}, nil
}

func (owner *agentOwner) plan(ctx context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var request sdk.AgentPlanRequest
	if err := decodeParams(call.Params, &request); err != nil {
		return nil, err
	}
	descriptor, err := owner.binding(request.ID, request.Binding)
	if err != nil {
		return nil, err
	}
	options := agentOptions{DecisionModels: []sdk.AgentDecisionModel{}}
	if err := decodeParams(request.Options, &options); err != nil {
		return nil, err
	}
	if err := sdk.ValidateAgentDecisionModels(owner.manifest, options.DecisionModels); err != nil {
		return nil, agentFailure("Invalid Devin agent decision catalog")
	}
	hasModel := agentHasModelField(descriptor)
	change := &sdk.AgentBindingChange{Revision: request.Binding.Revision, Connected: request.Binding.Connected,
		Values: request.Binding.Clone().Values}
	switch request.Action {
	case "connect":
		change.Connected = true
	case "set":
		if !hasModel {
			return nil, agentFailure("Devin agent has no configurable fields")
		}
		if options.Field != "model" {
			return nil, agentFailure("Devin supports only the model field")
		}
		model, err := nativeAgentModel(options.Value)
		if err != nil {
			return nil, err
		}
		change.Values["model"], change.Connected = model, true
	case "sync":
	case "disconnect":
		change.Connected = false
	default:
		return nil, agentFailure("Unsupported Devin agent action")
	}
	stockCLI := request.ID == AgentID && slices.Contains(descriptor.ConfigFiles, cliProfileCredentialPath)
	usesPortal := stockCLI
	if usesPortal && request.Binding.Connected && len(options.OwnedFiles) == 0 {
		return nil, agentFailure("Devin CLI requires its applied profile snapshots")
	}
	if change.Connected {
		validGateway := agentLoopback
		if request.ID == DesktopAgentID || descriptor.Launch != nil && descriptor.Launch.Executable == "desktop-portal" {
			validGateway = desktopGatewayOrigin
		}
		if !usesPortal && !validGateway(options.Gateway) {
			return nil, agentFailure("Devin launch requires a loopback gateway origin")
		}
		if hasModel {
			model, err := nativeAgentModel(change.Values["model"])
			if err != nil {
				return nil, err
			}
			change.Values["model"] = model
		}
	}
	if err := sdk.ValidateAgentBindingChange(owner.manifest, descriptor, request.Binding, request.Action, change); err != nil {
		return nil, agentFailure("Devin native agent change does not match the host binding")
	}
	files := []sdk.FileChange{}
	if usesPortal && (change.Connected || request.Binding.Connected) {
		var settings sdk.ActionSettings
		if err := decodeParams(request.Settings, &settings); err != nil {
			return nil, agentFailure("Devin CLI requires its checked profile snapshots")
		}
		current, err := cliProfileSettings(settings.Files)
		if err != nil {
			return nil, agentFailure(err.Error())
		}
		var previous cliProfileSnapshots
		var owned *cliProfileSnapshots
		if len(options.OwnedFiles) != 0 {
			if !request.Binding.Connected {
				return nil, agentFailure("The Devin CLI profile requires an active owned binding")
			}
			applied, err := cliProfileSettings(options.OwnedFiles)
			if err != nil {
				return nil, agentFailure(err.Error())
			}
			var before []sdk.ActionSettingFile
			if json.Unmarshal(options.Previous, &before) != nil {
				return nil, agentFailure("Devin CLI requires its original profile snapshots")
			}
			previous, err = cliProfileSettings(before)
			if err != nil {
				return nil, agentFailure(err.Error())
			}
			owned = &applied
		}
		if change.Connected && options.Key != "" && options.Key == options.PortalKey {
			return nil, agentFailure("Devin CLI portal and gateway keys must be distinct")
		}
		files, err = cliProfileFiles(current, previous, owned, change.Connected, options.PortalEndpoint, options.PortalKey)
		if err != nil {
			return nil, agentFailure(err.Error())
		}
	}
	if request.ID == DesktopAgentID && len(descriptor.ConfigFiles) != 0 {
		if !change.Connected && !request.Binding.Connected {
			return sdk.AgentPlan{Files: files, Binding: change}, nil
		}
		current, err := desktopRegistrySnapshot(request.Settings)
		if err != nil {
			return nil, err
		}
		var previous sdk.ActionSettingFile
		if request.Action == "disconnect" && request.Binding.Connected {
			var before []sdk.ActionSettingFile
			if err := json.Unmarshal(options.Previous, &before); err != nil {
				return nil, agentFailure("Devin Desktop requires its previous local registry snapshot")
			}
			previous, err = desktopRegistrySetting(before)
			if err != nil {
				return nil, err
			}
		}
		var entry json.RawMessage
		if request.Action == "disconnect" {
			owned, err := desktopRegistrySetting(options.OwnedFiles)
			if err != nil || !owned.Exists {
				return nil, agentFailure("Devin Desktop requires its applied local registry snapshot")
			}
			registry, err := parseDesktopRegistry(owned.Body)
			if err != nil || registry.entry == nil {
				return nil, agentFailure("the applied Devin Local registry entry is unavailable")
			}
			entry = registry.entry
		} else {
			entry, err = devinLocalRegistryEntry(options.Launcher)
		}
		if err != nil {
			return nil, err
		}
		files, err = desktopRegistryFiles(current, previous, entry, change.Connected, request.Binding.Connected)
		if err != nil {
			return nil, agentFailure(err.Error())
		}
	}
	return sdk.AgentPlan{Files: files, Binding: change}, nil
}
