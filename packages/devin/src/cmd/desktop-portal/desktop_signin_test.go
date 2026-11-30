//go:build darwin || linux

package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "--magpie-mode" && os.Args[2] == "desktop-signin-lease" {
		main()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "desktop-signin-test-launcher" {
		home, err := os.UserHomeDir()
		if err != nil {
			panic(err)
		}
		lease, release, err := startDesktopSignInLease(context.Background(), home)
		if err != nil {
			panic(err)
		}
		child := exec.Command("/bin/cat")
		child.Stdin = os.Stdin
		child.ExtraFiles = []*os.File{lease}
		if err := child.Start(); err != nil {
			panic(errors.Join(err, release()))
		}
		_, _ = os.Stdout.Write([]byte{1})
		if err := errors.Join(child.Wait(), release()); err != nil {
			panic(err)
		}
		return
	}
	os.Exit(m.Run())
}

func TestDesktopSignInRestoresAfterLauncherIsKilled(t *testing.T) {
	for _, mode := range []struct {
		name  string
		group bool
	}{{"launcher only", false}, {"Desktop process group", true}} {
		t.Run(mode.name, func(t *testing.T) {
			checkDesktopSignInAfterKill(t, mode.group)
		})
	}
}

func checkDesktopSignInAfterKill(t *testing.T, group bool) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "data", "devin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	original := filepath.Join(dir, desktopSignInName)
	createTestSignIn(t, original, "original")
	before, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	childInput, gate, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer childInput.Close()
	defer gate.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "desktop-signin-test-launcher")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Env = []string{"HOME=" + home, "XDG_DATA_HOME=" + filepath.Dir(dir)}
	command.Stdin, command.Stderr = childInput, os.Stderr
	ready, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	var marker [1]byte
	if _, err := io.ReadFull(ready, marker[:]); err != nil || marker[0] != 1 {
		t.Fatalf("launcher did not start its child: %v", err)
	}
	assertTestSignInMissing(t, original)
	if group {
		err = unix.Kill(-command.Process.Pid, unix.SIGKILL)
	} else {
		err = command.Process.Kill()
	}
	if err != nil {
		t.Fatal(err)
	}
	waitErr := command.Wait()
	waited = true
	if waitErr == nil {
		t.Fatal("launcher survived the kill")
	}
	if !group {
		assertTestSignInMissing(t, original)
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		after, err := os.Stat(original)
		if err == nil {
			if !os.SameFile(before, after) || before.Mode() != after.Mode() {
				t.Fatal("sign-in was restored with different file identity or permissions")
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("original sign-in stayed parked after the child exited")
		case <-ticker.C:
		}
	}
	assertTestSignIn(t, original, "original")
}

func TestDesktopSignInRestoresOriginalAfterLastLease(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, desktopSignInName)
	createTestSignIn(t, original, "original")
	before, err := os.Stat(original)
	if err != nil {
		t.Fatal(err)
	}
	first := testDesktopSignInLease(t, dir)
	second := testDesktopSignInLease(t, dir)
	assertTestSignInMissing(t, original)
	first()
	assertTestSignInMissing(t, original)
	second()
	after, err := os.Stat(original)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
		t.Fatalf("sign-in file identity not restored: %v", err)
	}
	assertTestSignIn(t, original, "original")
}

func TestDesktopSignInKeepsNewSignInAndOriginalBackup(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, desktopSignInName)
	createTestSignIn(t, original, "original")
	_, release, err := holdDesktopSignIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	createTestSignIn(t, original, "new")
	if err := release(); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("restore over concurrent sign-in: %v", err)
	}
	_, release, err = holdDesktopSignIn(dir)
	if err == nil {
		t.Fatal(errors.Join(errors.New("accepted two distinct sign-in files"), release()))
	}
	assertTestSignIn(t, original, "new")
	assertTestSignIn(t, filepath.Join(dir, desktopSignInBackup, desktopSignInName), "original")
}

func TestDesktopSignInLeavesBackupWhileChildHoldsInheritedLease(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, desktopSignInName)
	createTestSignIn(t, original, "original")
	lease, release, err := holdDesktopSignIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := unix.Dup(int(lease.Fd()))
	if err != nil {
		t.Fatal(errors.Join(err, release()))
	}
	releaseErr := release()
	_, missing := os.Lstat(original)
	if err := unix.Close(inherited); err != nil || releaseErr != nil {
		t.Fatal(errors.Join(err, releaseErr))
	}
	if !errors.Is(missing, fs.ErrNotExist) {
		t.Fatalf("released the child's inherited lock: %v", missing)
	}
	testDesktopSignInLease(t, dir)()
	assertTestSignIn(t, original, "original")
}

func TestDesktopSignInRecoversAfterLauncherExit(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, desktopSignInName)
	backup := filepath.Join(dir, desktopSignInBackup)
	if err := os.Mkdir(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	createTestSignIn(t, filepath.Join(backup, desktopSignInName), "original")
	release := testDesktopSignInLease(t, dir)
	assertTestSignInMissing(t, original)
	release()
	assertTestSignIn(t, original, "original")
}

func TestDesktopSignInDisconnectRecoversOnlyAnInactiveBackup(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, desktopSignInName)
	createTestSignIn(t, original, "original")
	release := testDesktopSignInLease(t, dir)
	if err := recoverDesktopSignIn(dir); err != nil {
		t.Fatal(err)
	}
	assertTestSignInMissing(t, original)
	release()
	backup := filepath.Join(dir, desktopSignInBackup, desktopSignInName)
	if err := os.Rename(original, backup); err != nil {
		t.Fatal(err)
	}
	if err := recoverDesktopSignIn(dir); err != nil {
		t.Fatal(err)
	}
	assertTestSignIn(t, original, "original")
	createTestSignIn(t, backup, "previous")
	if err := recoverDesktopSignIn(dir); err != nil {
		t.Fatal(err)
	}
	assertTestSignIn(t, original, "original")
	assertTestSignIn(t, backup, "previous")
}

func TestDesktopSignInDisconnectWithoutBackup(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "devin")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(data, 0o775); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{data, link, filepath.Join(dir, "missing")} {
		if err := recoverDesktopSignIn(candidate); err != nil {
			t.Fatalf("recover with no backup at %s: %v", candidate, err)
		}
	}
}

func TestDesktopSignInRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, desktopSignInName)
	target := filepath.Join(dir, "unrelated")
	createTestSignIn(t, target, "unrelated")
	if err := os.Symlink(target, original); err != nil {
		t.Fatal(err)
	}
	_, release, err := holdDesktopSignIn(dir)
	if err == nil {
		t.Fatal(errors.Join(errors.New("accepted symlink as sign-in file"), release()))
	}
	assertTestSignIn(t, target, "unrelated")
}

func testDesktopSignInLease(t *testing.T, dir string) func() {
	t.Helper()
	_, release, err := holdDesktopSignIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	done := false
	closeLease := func() {
		if !done {
			done = true
			if err := release(); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(closeLease)
	return closeLease
}

func createTestSignIn(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertTestSignInMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected absent sign-in file: %v", err)
	}
}

func assertTestSignIn(t *testing.T, path, expected string) {
	t.Helper()
	if body, err := os.ReadFile(path); err != nil || string(body) != expected {
		t.Fatalf("sign-in bytes did not match: %q, %v", body, err)
	}
}
