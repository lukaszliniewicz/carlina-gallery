//go:build linux

package setupcheck

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const maxSetupCheckMountInfoBytes = 4 << 20

// setupCheckMountInfoEntry is the small mountinfo subset needed to map a
// descriptor-bound configured path to its backing filesystem subtree.
type setupCheckMountInfoEntry struct {
	mountID    uint64
	major      uint32
	minor      uint32
	root       string
	mountpoint string
}

// linuxPathBacking takes a single bounded namespace snapshot after a
// no-follow descriptor has been inspected. It accepts the snapshot only if
// its selected mount agrees with that descriptor's mount ID, so a mount swap
// cannot turn pathname evidence into proof for another object. The backing
// device is the namespace mount's major/minor identity: some Btrfs subvolume
// layouts intentionally expose a different descriptor device for the same
// mount ID.
func linuxPathBacking(path string, observation PathObservation) (uint64, string, bool) {
	if !observation.Exists || !observation.MountIDKnown || observation.MountID == 0 {
		return 0, "", false
	}
	entries, ok := readSetupCheckMountInfo()
	if !ok {
		return 0, "", false
	}
	return setupCheckBackingForObservation(entries, path, observation)
}

func setupCheckBackingForObservation(entries []setupCheckMountInfoEntry, path string, observation PathObservation) (uint64, string, bool) {
	if !observation.Exists || !observation.MountIDKnown || observation.MountID == 0 {
		return 0, "", false
	}
	entry, ok := setupCheckMountEntryForPath(entries, path)
	if !ok || entry.mountID != observation.MountID {
		return 0, "", false
	}
	backingPath, ok := setupCheckBackingPath(entry, path)
	if !ok {
		return 0, "", false
	}
	backingDevice := unix.Mkdev(entry.major, entry.minor)
	if backingDevice == 0 {
		return 0, "", false
	}
	return backingDevice, backingPath, true
}

func readSetupCheckMountInfo() ([]setupCheckMountInfoEntry, bool) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, false
	}
	defer file.Close() //nolint:errcheck
	document, err := io.ReadAll(io.LimitReader(file, maxSetupCheckMountInfoBytes+1))
	if err != nil || len(document) == 0 || len(document) > maxSetupCheckMountInfoBytes {
		return nil, false
	}
	return parseSetupCheckMountInfo(document)
}

func parseSetupCheckMountInfo(document []byte) ([]setupCheckMountInfoEntry, bool) {
	if len(document) == 0 || len(document) > maxSetupCheckMountInfoBytes || bytes.IndexByte(document, 0) >= 0 {
		return nil, false
	}
	entries := make([]setupCheckMountInfoEntry, 0, 32)
	seenIDs := make(map[uint64]bool)
	for _, line := range bytes.Split(document, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		parts := strings.SplitN(string(line), " - ", 2)
		if len(parts) != 2 || len(strings.Fields(parts[1])) < 3 {
			return nil, false
		}
		fields := strings.Fields(parts[0])
		if len(fields) < 6 {
			return nil, false
		}
		mountID, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || mountID == 0 || seenIDs[mountID] {
			return nil, false
		}
		major, minor, ok := parseSetupCheckMountDevice(fields[2])
		if !ok {
			return nil, false
		}
		root, ok := decodeSetupCheckMountPath(fields[3], false)
		if !ok {
			return nil, false
		}
		mountpoint, ok := decodeSetupCheckMountPath(fields[4], true)
		if !ok {
			return nil, false
		}
		seenIDs[mountID] = true
		entries = append(entries, setupCheckMountInfoEntry{mountID: mountID, major: major, minor: minor, root: root, mountpoint: mountpoint})
	}
	return entries, len(entries) != 0
}

func parseSetupCheckMountDevice(value string) (uint32, uint32, bool) {
	majorText, minorText, found := strings.Cut(value, ":")
	if !found || majorText == "" || minorText == "" || strings.Contains(minorText, ":") {
		return 0, 0, false
	}
	major, err := strconv.ParseUint(majorText, 10, 32)
	if err != nil {
		return 0, 0, false
	}
	minor, err := strconv.ParseUint(minorText, 10, 32)
	if err != nil {
		return 0, 0, false
	}
	return uint32(major), uint32(minor), true
}

func decodeSetupCheckMountPath(value string, requireAbsolute bool) (string, bool) {
	if value == "" {
		return "", false
	}
	decoded := make([]byte, 0, len(value))
	for index := 0; index < len(value); index++ {
		if value[index] != '\\' {
			decoded = append(decoded, value[index])
			continue
		}
		if index+3 >= len(value) {
			return "", false
		}
		digits := value[index+1 : index+4]
		for _, digit := range digits {
			if digit < '0' || digit > '7' {
				return "", false
			}
		}
		decodedByte, err := strconv.ParseUint(digits, 8, 8)
		if err != nil || decodedByte == 0 {
			return "", false
		}
		decoded = append(decoded, byte(decodedByte))
		index += 3
	}
	path := filepath.Clean(string(decoded))
	if strings.ContainsRune(path, 0) || (requireAbsolute && !filepath.IsAbs(path)) {
		return "", false
	}
	return path, true
}

func setupCheckMountEntryForPath(entries []setupCheckMountInfoEntry, candidate string) (setupCheckMountInfoEntry, bool) {
	candidate = filepath.Clean(candidate)
	if !filepath.IsAbs(candidate) {
		return setupCheckMountInfoEntry{}, false
	}
	var selected *setupCheckMountInfoEntry
	for index := range entries {
		entry := &entries[index]
		if !protectedPathContains(entry.mountpoint, candidate) {
			continue
		}
		if selected == nil || len(entry.mountpoint) > len(selected.mountpoint) {
			selected = entry
			continue
		}
		if len(entry.mountpoint) == len(selected.mountpoint) {
			// Mountinfo has two equally specific candidates. There is no safe
			// way to choose one for a security decision.
			return setupCheckMountInfoEntry{}, false
		}
	}
	if selected == nil {
		return setupCheckMountInfoEntry{}, false
	}
	return *selected, true
}

func setupCheckBackingPath(entry setupCheckMountInfoEntry, candidate string) (string, bool) {
	if !filepath.IsAbs(entry.root) {
		return "", false
	}
	relative, err := filepath.Rel(entry.mountpoint, filepath.Clean(candidate))
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", false
	}
	backing := entry.root
	if relative != "." {
		backing = filepath.Join(backing, relative)
	}
	backing = filepath.Clean(backing)
	if !filepath.IsAbs(backing) {
		return "", false
	}
	return backing, true
}
