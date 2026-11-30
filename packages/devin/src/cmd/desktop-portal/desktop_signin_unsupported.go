//go:build !darwin && !linux

package main

import (
	"errors"
	"os"
	"os/exec"
)

func detachDesktopSignInLease(*exec.Cmd) {}

func ignoreDesktopSignInSignals() {}

func holdDesktopSignIn(string) (*os.File, func() error, error) {
	return nil, nil, errors.New("switching the local Devin sign-in is unavailable on this platform")
}

func recoverDesktopSignIn(string) error {
	return errors.New("recovering the local Devin sign-in is unavailable on this platform")
}
