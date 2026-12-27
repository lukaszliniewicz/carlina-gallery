//go:build linux

package source

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maximumLocalMountInfoBytes = 4 << 20

// linuxMountInfoEntry describes the namespace mountpoint and the backing
// subtree it exposes. root is the backing-root field from procfs mountinfo,
// not a host path selected by a request.
type linuxMountInfoEntry struct {
	mountID    uint64
	parentID   uint64
	major      uint32
	minor      uint32
	root       string
	mountpoint string
}

type linuxMountBacking struct {
	major uint32
	minor uint32
	path  string
}

// localMountBackedDirectoriesOverlap supplements lexical/identity overlap
// checks with Linux namespace backing paths. It intentionally fails closed if
// mountinfo cannot prove how either configured directory maps to its backing
// filesystem; silently treating a bind alias as unrelated would expose
// Carlina-managed bytes as a local source.
func localMountBackedDirectoriesOverlap(first, second string, handle localRootHandle) (bool, error) {
	entries, err := readLinuxMountInfo()
	if err != nil {
		return false, err
	}
	if err := linuxMountInfoMatchesOpenRoot(entries, first, handle); err != nil {
		return false, err
	}
	return linuxMountBackedDirectoriesOverlapFromEntries(entries, first, second)
}

// linuxMountInfoMatchesOpenRoot binds the namespace evidence to the already
// opened root descriptor. If a privileged process swaps a mount between the
// descriptor open and mountinfo read, accepting mountinfo for the new path
// would validate the wrong backing tree.
func linuxMountInfoMatchesOpenRoot(entries []linuxMountInfoEntry, path string, handle localRootHandle) error {
	root, ok := handle.(*linuxRootHandle)
	if !ok || root == nil || root.fd < 0 || root.identity.mountID == 0 {
		return fmt.Errorf("opened local root lacks Linux mount identity")
	}
	entry, err := linuxMountEntryForPath(entries, path)
	if err != nil {
		return err
	}
	if entry.mountID != root.identity.mountID {
		return fmt.Errorf("local root mount changed during backing validation (%d != %d)", root.identity.mountID, entry.mountID)
	}
	return nil
}

func linuxMountBackedDirectoriesOverlapFromEntries(entries []linuxMountInfoEntry, first, second string) (bool, error) {
	firstBackings, err := linuxMountBackingsForDirectory(entries, first)
	if err != nil {
		return false, err
	}
	secondBackings, err := linuxMountBackingsForDirectory(entries, second)
	if err != nil {
		return false, err
	}
	for _, firstBacking := range firstBackings {
		for _, secondBacking := range secondBackings {
			if firstBacking.major == secondBacking.major && firstBacking.minor == secondBacking.minor &&
				linuxBackingPathsOverlap(firstBacking.path, secondBacking.path) {
				return true, nil
			}
		}
	}
	return false, nil
}

func readLinuxMountInfo() ([]linuxMountInfoEntry, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("open Linux mountinfo: %w", err)
	}
	defer file.Close() //nolint:errcheck
	document, err := io.ReadAll(io.LimitReader(file, maximumLocalMountInfoBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read Linux mountinfo: %w", err)
	}
	if len(document) > maximumLocalMountInfoBytes {
		return nil, fmt.Errorf("Linux mountinfo exceeds %d bytes", maximumLocalMountInfoBytes)
	}
	entries, err := parseLinuxMountInfo(document)
	if err != nil {
		return nil, fmt.Errorf("parse Linux mountinfo: %w", err)
	}
	return entries, nil
}

func parseLinuxMountInfo(document []byte) ([]linuxMountInfoEntry, error) {
	lines := bytes.Split(document, []byte{'\n'})
	entries := make([]linuxMountInfoEntry, 0, len(lines))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		parts := strings.SplitN(string(line), " - ", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("mountinfo separator is missing")
		}
		fields := strings.Fields(parts[0])
		if len(fields) < 6 {
			return nil, fmt.Errorf("mountinfo required fields are missing")
		}
		mountID, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || mountID == 0 {
			return nil, fmt.Errorf("mountinfo mount ID is invalid")
		}
		parentID, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("mountinfo parent ID is invalid")
		}
		device := strings.Split(fields[2], ":")
		if len(device) != 2 {
			return nil, fmt.Errorf("mountinfo device is invalid")
		}
		major, err := parseLinuxMountDevice(device[0])
		if err != nil {
			return nil, err
		}
		minor, err := parseLinuxMountDevice(device[1])
		if err != nil {
			return nil, err
		}
		root, err := decodeLinuxMountPath(fields[3], false)
		if err != nil {
			return nil, fmt.Errorf("mountinfo root: %w", err)
		}
		mountpoint, err := decodeLinuxMountPath(fields[4], true)
		if err != nil {
			return nil, fmt.Errorf("mountinfo mountpoint: %w", err)
		}
		entries = append(entries, linuxMountInfoEntry{mountID: mountID, parentID: parentID, major: major, minor: minor,
			root: root, mountpoint: mountpoint})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("mountinfo contains no mounts")
	}
	return entries, nil
}

func parseLinuxMountDevice(value string) (uint32, error) {
	parsed, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("mountinfo device component is invalid")
	}
	return uint32(parsed), nil
}

func decodeLinuxMountPath(value string, requireAbsolute bool) (string, error) {
	if value == "" {
		return "", fmt.Errorf("mount path is empty")
	}
	decoded := make([]byte, 0, len(value))
	for index := 0; index < len(value); index++ {
		if value[index] != '\\' {
			decoded = append(decoded, value[index])
			continue
		}
		if index+3 >= len(value) {
			return "", fmt.Errorf("mount path escape is truncated")
		}
		digit := value[index+1 : index+4]
		for _, character := range digit {
			if character < '0' || character > '7' {
				return "", fmt.Errorf("mount path escape is invalid")
			}
		}
		parsed, err := strconv.ParseUint(digit, 8, 8)
		if err != nil || parsed == 0 {
			return "", fmt.Errorf("mount path escape is invalid")
		}
		decoded = append(decoded, byte(parsed))
		index += 3
	}
	result := filepath.Clean(string(decoded))
	if strings.ContainsRune(result, 0) || (requireAbsolute && !filepath.IsAbs(result)) {
		return "", fmt.Errorf("mount path is invalid")
	}
	return result, nil
}

func linuxMountBackingsForDirectory(entries []linuxMountInfoEntry, directory string) ([]linuxMountBacking, error) {
	directory = filepath.Clean(directory)
	if !filepath.IsAbs(directory) {
		return nil, fmt.Errorf("directory is not absolute")
	}
	base, err := linuxMountBackingForPath(entries, directory)
	if err != nil {
		return nil, err
	}
	backings := []linuxMountBacking{base}
	seenMountpoints := make(map[string]linuxMountInfoEntry)
	for _, entry := range entries {
		if !pathContains(directory, entry.mountpoint) {
			continue
		}
		if prior, exists := seenMountpoints[entry.mountpoint]; exists {
			if prior.major != entry.major || prior.minor != entry.minor || prior.root != entry.root {
				return nil, fmt.Errorf("mountinfo has ambiguous visible mountpoint")
			}
			continue
		}
		seenMountpoints[entry.mountpoint] = entry
		backings = append(backings, linuxMountBacking{major: entry.major, minor: entry.minor, path: entry.root})
	}
	return backings, nil
}

func linuxMountBackingForPath(entries []linuxMountInfoEntry, candidate string) (linuxMountBacking, error) {
	selected, err := linuxMountEntryForPath(entries, candidate)
	if err != nil {
		return linuxMountBacking{}, err
	}
	if !filepath.IsAbs(selected.root) {
		return linuxMountBacking{}, fmt.Errorf("mountinfo backing root is not a directory path")
	}
	relative, err := filepath.Rel(selected.mountpoint, candidate)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return linuxMountBacking{}, fmt.Errorf("mountinfo backing path is invalid")
	}
	backing := selected.root
	if relative != "." {
		backing = filepath.Join(backing, relative)
	}
	return linuxMountBacking{major: selected.major, minor: selected.minor, path: filepath.Clean(backing)}, nil
}

func linuxMountEntryForPath(entries []linuxMountInfoEntry, candidate string) (linuxMountInfoEntry, error) {
	var selected *linuxMountInfoEntry
	for index := range entries {
		entry := &entries[index]
		if !pathContains(entry.mountpoint, candidate) {
			continue
		}
		if selected == nil || len(entry.mountpoint) > len(selected.mountpoint) {
			selected = entry
			continue
		}
		if len(entry.mountpoint) == len(selected.mountpoint) &&
			(entry.major != selected.major || entry.minor != selected.minor || entry.root != selected.root) {
			return linuxMountInfoEntry{}, fmt.Errorf("mountinfo has ambiguous visible mountpoint")
		}
	}
	if selected == nil {
		return linuxMountInfoEntry{}, fmt.Errorf("mountinfo has no backing mount for directory")
	}
	return *selected, nil
}

func linuxBackingPathsOverlap(first, second string) bool {
	return first == second || pathContains(first, second) || pathContains(second, first)
}
