package main

import (
	devin "github.com/TransmuteLabs/magpie-sdk-plugin-protocol-devin"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/extension/native"
)

var stockCLIProfile string

func init() {
	var module sdk.Module
	var err error
	if stockCLIProfile == "enabled" {
		module, err = devin.NewStockCLIAgent(devin.ModuleOptions{}, true)
	} else {
		module, err = devin.NewDesktopAgent(devin.ModuleOptions{})
	}
	if err != nil {
		panic(err)
	}
	if err := native.Register(module); err != nil {
		panic(err)
	}
}

func main() {}
