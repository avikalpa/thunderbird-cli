//go:build linux

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// The holder must be another process: a process never conflicts with its own
// locks. It does what TB_HOLD_MODE says, reports, and waits to be released.
func TestRecoverHolderProcess(t *testing.T) {
	path := os.Getenv("TB_HOLD_PATH")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		os.Exit(1)
	}
	if os.Getenv("TB_HOLD_MODE") == "lock" {
		lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
			os.Exit(1)
		}
	}
	fmt.Println("held")
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

func holdInAnotherProcess(t *testing.T, mode, path string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecoverHolderProcess$")
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "TB_HOLD_MODE="+mode, "TB_HOLD_PATH="+path)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Wait() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("holder: %q %v", line, err)
	}
}

func TestRecoverRefusesAHeldFolder(t *testing.T) {
	profileDir := func(fx queryFixture) string { return filepath.Dir(filepath.Dir(filepath.Dir(fx.inbox))) }
	cases := map[string]struct {
		hold func(t *testing.T, fx queryFixture)
		want string
	}{
		"profile lock taken": {func(t *testing.T, fx queryFixture) {
			holdInAnotherProcess(t, "lock", filepath.Join(profileDir(fx), ".parentlock"))
		}, "profile lock"},
		"folder open": {func(t *testing.T, fx queryFixture) { holdInAnotherProcess(t, "open", fx.trash()) }, "has the folder or its index open"},
		"index open":  {func(t *testing.T, fx queryFixture) { holdInAnotherProcess(t, "open", fx.trash()+".msf") }, "has the folder or its index open"},
		"lock link of a live process": {func(t *testing.T, fx queryFixture) {
			symlink(t, "127.0.1.1:+"+strconv.Itoa(os.Getppid()), filepath.Join(profileDir(fx), "lock"))
		}, "locked by running process"},
		"lock link of another host": {func(t *testing.T, fx queryFixture) {
			symlink(t, "203.0.113.7:+1", filepath.Join(profileDir(fx), "lock"))
		}, "another host"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fx := recoverFixture(t, standardLost()...)
			unchanged := snapshot(t, fx.trash())
			tc.hold(t, fx)
			rep, err := fx.recover(t, recoverRequest{Apply: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) || rep.Backup != "" {
				t.Fatalf("want %q, got %v %+v", tc.want, err, rep)
			}
			unchanged()
		})
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func TestStaleLockLinkDoesNotBlock(t *testing.T) {
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	if why := lockLinkHeld("127.0.1.1:+" + strconv.Itoa(dead.Process.Pid)); why != "" {
		t.Fatal(why)
	}
}

// While the repair runs, a client starting up finds the profile taken.
func TestRecoverHoldsTheProfileLockWhileWriting(t *testing.T) {
	fx := recoverFixture(t, standardLost()...)
	lockFile := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(fx.inbox))), ".parentlock")
	orig := recoverBeforeSwapFn
	t.Cleanup(func() { recoverBeforeSwapFn = orig })
	tried := false
	recoverBeforeSwapFn = func(string) error {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRecoverHolderProcess$")
		cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0", "TB_HOLD_MODE=lock", "TB_HOLD_PATH="+lockFile)
		if err := cmd.Run(); err == nil {
			t.Error("another process could take the profile lock mid-repair")
		}
		tried = true
		return nil
	}
	if _, err := fx.recover(t, recoverRequest{Apply: true}); err != nil || !tried {
		t.Fatal(err, tried)
	}
}
