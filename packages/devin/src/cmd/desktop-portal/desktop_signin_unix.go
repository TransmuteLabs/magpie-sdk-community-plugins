//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func detachDesktopSignInLease(command *exec.Cmd) {
	// Desktop can kill the whole ACP process group before the sign-in returns.
	// The lease process follows the inherited pipe independently of that group.
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func ignoreDesktopSignInSignals() {
	signal.Ignore(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

const (
	desktopSignInName   = "credentials.toml"
	desktopSignInBackup = ".magpie-desktop-signin"
)

// holdDesktopSignIn moves only the standalone CLI sign-in out of Devin's
// default lookup path. The same inode returns once the last local agent exits.
func holdDesktopSignIn(data string) (*os.File, func() error, error) {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return nil, nil, fmt.Errorf("prepare Devin's data directory: %w", err)
	}
	dir, err := unix.Open(data, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open Devin's data directory: %w", err)
	}
	fail := func(err error) (*os.File, func() error, error) {
		return nil, nil, errors.Join(err, unix.Close(dir))
	}
	if err := desktopSignInEntry(dir, unix.S_IFDIR, false); err != nil {
		return fail(err)
	}
	if err := unix.Mkdirat(dir, desktopSignInBackup, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return fail(fmt.Errorf("create the private Devin sign-in backup directory: %w", err))
	}
	backup, err := unix.Openat(dir, desktopSignInBackup,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(fmt.Errorf("open the private Devin sign-in backup directory: %w", err))
	}
	closeDirs := func() error { return errors.Join(unix.Close(backup), unix.Close(dir)) }
	if err := desktopSignInEntry(backup, unix.S_IFDIR, true); err != nil {
		return nil, nil, errors.Join(err, closeDirs())
	}
	control, err := desktopSignInLock(backup, "control")
	if err != nil {
		return nil, nil, errors.Join(err, closeDirs())
	}
	lease, err := desktopSignInLock(backup, "active")
	if err != nil {
		return nil, nil, errors.Join(err, control.Close(), closeDirs())
	}
	closeControl := func() error { return errors.Join(control.Close(), closeDirs()) }
	closeAll := func() error { return errors.Join(lease.Close(), closeControl()) }
	if err := unix.Flock(int(control.Fd()), unix.LOCK_EX); err != nil {
		return nil, nil, errors.Join(err, closeAll())
	}
	fd := int(lease.Fd())
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	first := err == nil
	if err != nil && !errors.Is(err, unix.EWOULDBLOCK) {
		return nil, nil, errors.Join(err, closeAll())
	}
	if first {
		if err := parkDesktopSignIn(dir, backup); err != nil {
			return nil, nil, errors.Join(err, closeAll())
		}
	}
	if err := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB); err != nil {
		if first {
			err = errors.Join(err, restoreDesktopSignIn(dir, backup))
		}
		return nil, nil, errors.Join(err, closeAll())
	}
	release := func() (result error) {
		defer func() { result = errors.Join(result, closeControl()) }()
		if err := unix.Flock(int(control.Fd()), unix.LOCK_EX); err != nil {
			return errors.Join(err, lease.Close())
		}
		// Closing preserves any inherited reference to the shared lease.
		if err := lease.Close(); err != nil {
			return err
		}
		probe, err := desktopSignInLock(backup, "active")
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, probe.Close()) }()
		if err := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
			return nil
		} else if err != nil {
			return err
		}
		return restoreDesktopSignIn(dir, backup)
	}
	present, err := desktopSignInExists(dir)
	if err != nil || present {
		return nil, nil, errors.Join(errors.New("the standalone Devin sign-in changed during launch"), err, release())
	}
	if _, err := desktopSignInExists(backup); err != nil {
		return nil, nil, errors.Join(err, release())
	}
	if err := unix.Flock(int(control.Fd()), unix.LOCK_UN); err != nil {
		return nil, nil, errors.Join(err, release())
	}
	return lease, release, nil
}

// Recover a parked file after both the local agent and its lease owner are gone.
// An active owner performs the same restore when its last child exits.
func recoverDesktopSignIn(data string) error {
	dir, err := unix.Open(data, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	backup, err := unix.Openat(dir, desktopSignInBackup,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(backup)
	if err := desktopSignInEntry(dir, unix.S_IFDIR, false); err != nil {
		return err
	}
	if err := desktopSignInEntry(backup, unix.S_IFDIR, true); err != nil {
		return err
	}
	control, err := desktopSignInLock(backup, "control")
	if err != nil {
		return err
	}
	defer control.Close()
	if err := unix.Flock(int(control.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	lease, err := desktopSignInLock(backup, "active")
	if err != nil {
		return err
	}
	defer lease.Close()
	if err := unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) {
		return nil
	} else if err != nil {
		return err
	}
	// A fresh sign-in can coexist with the preserved backup. Disconnect still
	// succeeds and the original remains available for deliberate recovery.
	if err := restoreDesktopSignIn(dir, backup); !errors.Is(err, unix.EEXIST) {
		return err
	}
	return nil
}

func desktopSignInEntry(fd int, kind uint32, private bool) error {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return err
	}
	if uint32(info.Mode)&unix.S_IFMT != kind || info.Uid != uint32(os.Geteuid()) ||
		uint32(info.Mode)&0o022 != 0 || private && uint32(info.Mode)&0o077 != 0 ||
		kind == unix.S_IFREG && info.Nlink != 1 {
		return errors.New("Devin sign-in storage has unexpected ownership or permissions")
	}
	return nil
}

func desktopSignInLock(dir int, name string) (*os.File, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	if err := desktopSignInEntry(fd, unix.S_IFREG, true); err != nil {
		return nil, errors.Join(err, unix.Close(fd))
	}
	return os.NewFile(uintptr(fd), name), nil
}

func desktopSignInExists(dir int) (bool, error) {
	var info unix.Stat_t
	err := unix.Fstatat(dir, desktopSignInName, &info, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case errors.Is(err, unix.ENOENT):
		return false, nil
	case err != nil:
		return false, err
	case uint32(info.Mode)&unix.S_IFMT != unix.S_IFREG || info.Uid != uint32(os.Geteuid()) || info.Nlink != 1:
		return false, errors.New("the standalone Devin sign-in is not an owned regular file")
	default:
		return true, nil
	}
}

func parkDesktopSignIn(dir, backup int) error {
	original, err := desktopSignInExists(dir)
	if err != nil || !original {
		return err
	}
	if err := renameDesktopSignIn(dir, backup); err != nil {
		return fmt.Errorf("could not set aside the standalone Devin sign-in without replacing a backup: %w", err)
	}
	return nil
}

func restoreDesktopSignIn(dir, backup int) error {
	saved, err := desktopSignInExists(backup)
	if err != nil || !saved {
		return err
	}
	if err := renameDesktopSignIn(backup, dir); err != nil {
		return fmt.Errorf("the original Devin sign-in remains in %s because it could not be restored safely: %w",
			desktopSignInBackup, err)
	}
	return nil
}
