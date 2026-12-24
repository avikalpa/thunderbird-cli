//go:build linux

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Mozilla marks a profile in use two ways: a write lock on .parentlock and a
// "lock" symlink naming the host and process.

// fileHolders reports who else may be using the profile or these files.
func fileHolders(profile Profile, files []string, checkProfileLock bool) []string {
	var out []string
	if target, err := os.Readlink(filepath.Join(profile.AbsolutePath, "lock")); err == nil {
		if why := lockLinkHeld(target); why != "" {
			out = append(out, why)
		}
	}
	if checkProfileLock {
		if f, err := os.Open(filepath.Join(profile.AbsolutePath, ".parentlock")); err == nil {
			lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
			if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock); err != nil {
				out = append(out, fmt.Sprintf("cannot test the profile lock: %v", err))
			} else if lock.Type != syscall.F_UNLCK {
				out = append(out, fmt.Sprintf("process %d holds the profile lock", lock.Pid))
			}
			f.Close()
		}
	}
	return append(out, openBy(files)...)
}

// lockLinkHeld reads a "lock" symlink target such as "127.0.1.1:+1234". A link
// left behind by a dead process on this host does not count.
func lockLinkHeld(target string) string {
	host, rest, ok := strings.Cut(target, ":")
	pid, err := strconv.Atoi(strings.TrimPrefix(rest, "+"))
	if !ok || err != nil || pid <= 0 {
		return fmt.Sprintf("the profile has a lock tb cannot read (%q)", target)
	}
	if !localAddress(host) {
		return fmt.Sprintf("the profile is locked by another host (%s)", host)
	}
	if err := syscall.Kill(pid, 0); err == nil || errors.Is(err, syscall.EPERM) {
		return fmt.Sprintf("the profile is locked by running process %d", pid)
	}
	return ""
}

func localAddress(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// openBy lists other processes holding one of the files open. Processes of
// other users cannot be inspected; the profile lock covers a mail client.
func openBy(files []string) []string {
	var want []os.FileInfo
	for _, f := range files {
		if info, err := os.Stat(f); err == nil {
			want = append(want, info)
		}
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return []string{fmt.Sprintf("cannot list processes: %v", err)}
	}
	var out []string
	self := os.Getpid()
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil || pid == self {
			continue
		}
		dir := filepath.Join("/proc", p.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			info, err := os.Stat(filepath.Join(dir, fd.Name()))
			if err != nil {
				continue
			}
			held := false
			for _, w := range want {
				held = held || os.SameFile(info, w)
			}
			if held {
				out = append(out, fmt.Sprintf("process %d has the folder or its index open", pid))
				break
			}
		}
	}
	return out
}

// holdProfile takes the lock a mail client takes. The lock goes when release
// is called, or if this process closes any other handle on the same file.
func holdProfile(profile Profile) (func(), error) {
	f, err := os.OpenFile(filepath.Join(profile.AbsolutePath, ".parentlock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot lock the profile: %w", err)
	}
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot lock the profile, something else holds it: %w", err)
	}
	return func() { f.Close() }, nil
}

func preserveOwnerAndMode(f *os.File, info os.FileInfo) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		now, err := f.Stat()
		if err != nil {
			return err
		}
		if cur, ok := now.Sys().(*syscall.Stat_t); ok && (cur.Uid != st.Uid || cur.Gid != st.Gid) {
			if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
				return err
			}
		}
	}
	// After the chown, which may clear bits.
	return f.Chmod(info.Mode() & (os.ModePerm | os.ModeSetgid))
}
