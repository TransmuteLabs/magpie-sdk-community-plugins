package zcode

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/TransmuteLabs/magpie-sdk-plugin-protocol-zcode/controller"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type moduleConfig struct {
	DataDir         string           `json:"dataDir,omitempty"`
	FreeFirst       *bool            `json:"freeFirst,omitempty"`
	NativeWorkspace *nativeWorkspace `json:"nativeWorkspace,omitempty"`
}

type instance struct {
	store           *controller.Store
	resetStore      *controller.Store
	lifetime        context.Context
	dataDir         string
	resetDataDir    string
	mu              sync.Mutex
	closed          bool
	freeFirst       bool
	startGuard      *startGuard
	giftRest        map[string]time.Time
	giftHints       map[string]giftHint
	codingPlanHolds map[codingPlanKey]time.Time
	catalogRelease  catalogRelease
	catalogRead     uint64
	nativeWorkspace *nativeWorkspace
	nativeRuns      map[string]*nativeActive
}

func (owner *module) start(ctx context.Context, state sdk.ModuleContext) (sdk.ModuleReady, func(), error) {
	if err := owner.options.Endpoints.validate(); err != nil {
		return sdk.ModuleReady{}, nil, invalid("Invalid ZCode transport endpoints")
	}
	var config moduleConfig
	if err := decode(state.Config.Values, &config); err != nil {
		return sdk.ModuleReady{}, nil, err
	}
	if config.NativeWorkspace != nil && !config.NativeWorkspace.valid() {
		return sdk.ModuleReady{}, nil, invalid("nativeWorkspace requires an explicit absolute clean path and workspace key")
	}
	value := &instance{lifetime: ctx, dataDir: config.DataDir, resetDataDir: state.DataDir, freeFirst: config.FreeFirst == nil || *config.FreeFirst}
	value.nativeWorkspace = config.NativeWorkspace
	value.nativeRuns = make(map[string]*nativeActive)
	value.startGuard = &startGuard{lanes: map[string]*startQueue{}, routes: map[string]*startRouteHold{}, now: owner.options.Now}
	value.giftRest = map[string]time.Time{}
	value.giftHints = map[string]giftHint{}
	value.codingPlanHolds = make(map[codingPlanKey]time.Time)
	if config.DataDir != "" || state.DataDir != "" {
		if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
			return sdk.ModuleReady{}, nil, unsupported("Durable ZCode controller locking is implemented for Linux and macOS")
		}
		for _, path := range []string{config.DataDir, state.DataDir} {
			if path != "" && (!filepath.IsAbs(path) || filepath.Clean(path) != path) {
				return sdk.ModuleReady{}, nil, invalid("Controller paths must be absolute clean directory paths")
			}
		}
	}
	return sdk.ModuleReady{State: value}, func() {
		value.mu.Lock()
		defer value.mu.Unlock()
		value.closed = true
		if value.store != nil {
			value.store.Close()
		}
		if value.resetStore != nil && value.resetStore != value.store {
			value.resetStore.Close()
		}
	}, nil
}

func (value *instance) resetPath() string {
	if value.dataDir != "" {
		return value.dataDir
	}
	return value.resetDataDir
}

func (value *instance) controller() (*controller.Store, error) {
	value.mu.Lock()
	defer value.mu.Unlock()
	return value.openController(&value.store, value.dataDir)
}

// A new host permanently binds the reset ledger to the existing explicit
// directory or to its own directory. Changing the lane/controller preference
// later cannot abandon a pending reset or its opt-in settings.
func (value *instance) resetController(ctx context.Context) (*controller.Store, error) {
	value.mu.Lock()
	defer value.mu.Unlock()
	if value.resetStore != nil {
		return value.openController(&value.resetStore, value.resetPath())
	}
	if value.resetDataDir == "" {
		return value.openController(&value.store, value.dataDir)
	}
	if value.closed || value.lifetime.Err() != nil {
		return nil, context.Canceled
	}
	anchor, err := controller.Open(value.resetDataDir)
	if err != nil {
		return nil, err
	}
	defer anchor.Close()
	var opened *controller.Store
	err = anchor.Locked(ctx, controller.Principal("zcode-reset", "directory"), func(tx *controller.Transaction) error {
		path := tx.Journal.ResetDirectory
		first := path == ""
		if first {
			path = value.dataDir
			if path == "" {
				path = filepath.Join(value.resetDataDir, "journal")
			}
			if value.dataDir != "" {
				if err := checkResetDirectorySeparation(path, value.resetDataDir); err != nil {
					return err
				}
			}
			opened, err = controller.Open(path)
		} else {
			opened, err = controller.OpenExisting(path)
		}
		if err != nil {
			return err
		}
		err = opened.Locked(ctx, controller.Principal("zcode-reset", "directory-marker"), func(marker *controller.Transaction) error {
			if marker.Journal.ResetDirectory == path {
				return nil
			}
			if !first || marker.Journal.ResetDirectory != "" {
				return controller.ErrJournal
			}
			marker.Journal.ResetDirectory = path
			return marker.Save()
		})
		if err != nil || !first {
			return err
		}
		tx.Journal.ResetDirectory = path
		return tx.Save()
	})
	if err != nil {
		if opened != nil {
			opened.Close()
		}
		return nil, err
	}
	value.resetStore = opened
	return opened, nil
}

// Resolve physical paths because a parent symlink on macOS can give a
// directory more than one absolute name. Losing a ledger must not also lose
// the independent record that tells us it was bound.
func checkResetDirectorySeparation(path, anchor string) error {
	ledger, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	physical, err := filepath.EvalSymlinks(anchor)
	if err != nil {
		return err
	}
	for {
		parent, err := os.Stat(physical)
		if err != nil {
			return err
		}
		if os.SameFile(ledger, parent) {
			return invalid("The configured reset directory cannot contain the host reset binding")
		}
		next := filepath.Dir(physical)
		if next == physical {
			return nil
		}
		physical = next
	}
}

func (value *instance) openController(target **controller.Store, path string) (*controller.Store, error) {
	if value.closed || value.lifetime.Err() != nil || path == "" {
		return nil, &sdk.Error{Code: "not_ready", Message: "Configure an explicit private dataDir before using native controls", Outcome: "not-started"}
	}
	if *target == nil {
		store, err := controller.Open(path)
		if err != nil {
			return nil, &sdk.Error{Code: "not_ready", Message: "The configured controller dataDir is not private or available", Outcome: "not-started"}
		}
		*target = store
	}
	return *target, nil
}

func currentInstance(ctx context.Context) (*instance, error) {
	state, found := sdk.ModuleContextFrom(ctx)
	value, valid := state.State.(*instance)
	if !found || !valid || value.lifetime.Err() != nil {
		return nil, &sdk.Error{Code: "not_ready", Message: "ZCode module instance is not active", Outcome: "not-started"}
	}
	return value, nil
}
