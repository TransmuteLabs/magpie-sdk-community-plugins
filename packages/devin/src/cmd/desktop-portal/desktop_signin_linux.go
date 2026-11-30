package main

import "golang.org/x/sys/unix"

func renameDesktopSignIn(from, to int) error {
	return unix.Renameat2(from, desktopSignInName, to, desktopSignInName, unix.RENAME_NOREPLACE)
}
