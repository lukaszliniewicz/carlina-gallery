//go:build linux

package source

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

// LoadPhotoDirectory offers what is mounted at directory to administrators:
// each folder in it on its own, or directory itself when that is the mount.
// A missing or empty directory simply offers nothing.
func LoadPhotoDirectory(directory string, options LocalRootOptions, managedPaths ...string) (*LocalRoots, error) {
	options, err := normalizeLocalRootOptions(options)
	if err != nil {
		return nil, err
	}
	entries, err := photoDirectoryEntries(directory)
	if err != nil {
		return nil, fmt.Errorf("read the photo folders: %w", err)
	}
	return loadLocalRootEntries(entries, options, managedPaths, openLocalRoot)
}

func photoDirectoryEntries(directory string) ([]LocalRootManifestEntry, error) {
	mounted, err := isMountPoint(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if mounted {
		return []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: directory}}, nil
	}
	children, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	var entries []LocalRootManifestEntry
	for _, child := range children {
		if !child.IsDir() || strings.HasPrefix(child.Name(), ".") {
			continue
		}
		entries = append(entries, LocalRootManifestEntry{
			ID: photoFolderID(child.Name()), Label: photoFolderLabel(child.Name()),
			HostPath: filepath.Join(directory, child.Name()),
		})
	}
	return entries, nil
}

// photoFolderID keeps simple names readable. Others get a short digest, so
// that "Père" and "Pere" stay two folders.
func photoFolderID(name string) string {
	id := strings.ToLower(name)
	if localRootIDPattern.MatchString(id) && id == name {
		return id
	}
	digest := sha256.Sum256([]byte(name))
	return "folder-" + hex.EncodeToString(digest[:8])
}

// photoFolderLabel is the name of a folder as people see it: one line, without
// spaces at the ends and at most 200 bytes long. Linux allows more than that.
func photoFolderLabel(name string) string {
	label := norm.NFC.String(strings.ToValidUTF8(name, "\uFFFD"))
	label = strings.TrimSpace(strings.Map(func(character rune) rune {
		if unicode.IsControl(character) {
			return ' '
		}
		return character
	}, label))
	for len(label) > 200 {
		_, size := utf8.DecodeLastRuneInString(label)
		label = strings.TrimSpace(label[:len(label)-size])
	}
	if label == "" {
		return photoFolderID(name)
	}
	return label
}

func isMountPoint(directory string) (bool, error) {
	inside, err := mountID(directory)
	if err != nil {
		return false, err
	}
	outside, err := mountID(filepath.Dir(filepath.Clean(directory)))
	if err != nil {
		return false, err
	}
	return inside != outside, nil
}

func mountID(path string) (uint64, error) {
	var stat unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_NO_AUTOMOUNT, unix.STATX_MNT_ID, &stat); err != nil {
		return 0, &fs.PathError{Op: "statx", Path: path, Err: err}
	}
	return stat.Mnt_id, nil
}
