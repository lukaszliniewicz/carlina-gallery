//go:build linux

package mcpbridge

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func readConnectionFile(absPath string) ([]byte, error) {
	if !filepath.IsAbs(absPath) {
		return nil, errConnectionFile
	}
	before, err := os.Lstat(absPath)
	if err != nil || !privateConnectionFile(before) {
		return nil, errConnectionFile
	}
	fd, err := syscall.Open(absPath, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errConnectionFile
	}
	file := os.NewFile(uintptr(fd), "mcp-connection")
	defer file.Close()

	opened, err := file.Stat()
	if err != nil || !privateConnectionFile(opened) || !os.SameFile(before, opened) || opened.Size() < 0 || opened.Size() > maxConnectionBytes {
		return nil, errConnectionFile
	}
	after, err := os.Lstat(absPath)
	if err != nil || !privateConnectionFile(after) || !os.SameFile(opened, after) {
		return nil, errConnectionFile
	}
	contents, err := io.ReadAll(io.LimitReader(file, maxConnectionBytes+1))
	if err != nil || len(contents) > maxConnectionBytes {
		return nil, errConnectionFile
	}
	final, err := os.Lstat(absPath)
	if err != nil || !privateConnectionFile(final) || !os.SameFile(opened, final) {
		return nil, errConnectionFile
	}
	return contents, nil
}

func writeConnectionFile(absPath string, contents []byte) (result error) {
	if !filepath.IsAbs(absPath) {
		return errConnectionFile
	}
	fd, err := syscall.Open(absPath, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errConnectionFile
	}
	file := os.NewFile(uintptr(fd), "mcp-connection")
	created, statErr := file.Stat()
	if statErr != nil || !privateConnectionOwnerAndType(created) {
		file.Close()
		removeCreatedConnectionFile(absPath, created)
		return errConnectionFile
	}
	defer func() {
		if result != nil {
			_ = file.Close()
			removeCreatedConnectionFile(absPath, created)
		}
	}()
	if err := file.Chmod(0600); err != nil {
		return errConnectionFile
	}
	created, err = file.Stat()
	if err != nil || !privateConnectionFileWithMode(created, 0600) {
		return errConnectionFile
	}
	if n, err := file.Write(contents); err != nil || n != len(contents) {
		return errConnectionFile
	}
	if err := file.Sync(); err != nil {
		return errConnectionFile
	}
	if err := file.Close(); err != nil {
		return errConnectionFile
	}
	directory, err := os.Open(filepath.Dir(absPath))
	if err != nil {
		return errConnectionFile
	}
	syncErr := directory.Sync()
	closeErr := directory.Close()
	if syncErr != nil || closeErr != nil {
		return errConnectionFile
	}
	current, err := os.Lstat(absPath)
	if err != nil || !privateConnectionFileWithMode(current, 0600) || !os.SameFile(created, current) {
		return errConnectionFile
	}
	return nil
}

func privateConnectionFile(info os.FileInfo) bool {
	if !privateConnectionOwnerAndType(info) || (info.Mode().Perm() != 0600 && info.Mode().Perm() != 0400) {
		return false
	}
	return true
}

func privateConnectionOwnerAndType(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && stat.Nlink == 1
}

func privateConnectionFileWithMode(info os.FileInfo, mode os.FileMode) bool {
	if !privateConnectionOwnerAndType(info) || info.Mode().Perm() != mode {
		return false
	}
	return true
}

func removeCreatedConnectionFile(path string, created os.FileInfo) {
	if created == nil {
		return
	}
	current, err := os.Lstat(path)
	if err == nil && os.SameFile(created, current) {
		_ = os.Remove(path)
	}
}
