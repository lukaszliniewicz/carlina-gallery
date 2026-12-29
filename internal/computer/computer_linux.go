package computer

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func (computer *Computer) measure(directory string) error {
	var disk unix.Statfs_t
	if err := unix.Statfs(directory, &disk); err != nil {
		return fmt.Errorf("measure the disk with the previews: %w", err)
	}
	computer.DiskBytes, computer.FreeDiskBytes = int64(disk.Blocks)*disk.Bsize, int64(disk.Bavail)*disk.Bsize //nolint:gosec // no disk is that large

	memory, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return fmt.Errorf("measure the memory: %w", err)
	}
	computer.MemoryBytes, computer.FreeMemoryBytes = readMemory(memory)
	if limit, used, limited := containerMemory("/sys/fs/cgroup"); limited {
		computer.MemoryBytes = min(computer.MemoryBytes, limit)
		computer.FreeMemoryBytes = min(computer.FreeMemoryBytes, max(limit-used, 0))
	}
	return nil
}

// containerMemory returns the limit of a container, if it has one, and what is used of
// it. Files that nobody has read again lately do not count: they give way at once.
func containerMemory(directory string) (limit, used int64, limited bool) {
	number := func(name string) (int64, error) {
		text, err := os.ReadFile(filepath.Join(directory, name))
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(string(text)), 10, 64)
	}
	limit, err := number("memory.max") // It says "max" if there is none.
	if err != nil {
		return 0, 0, false
	}
	if used, err = number("memory.current"); err != nil {
		return limit, 0, true
	}
	details, _ := os.ReadFile(filepath.Join(directory, "memory.stat"))
	for line := range strings.Lines(string(details)) {
		if text, found := strings.CutPrefix(line, "inactive_file "); found {
			files, _ := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			used = max(used-files, 0)
		}
	}
	return limit, used, true
}

// readMemory reads lines such as "MemTotal:       16301336 kB".
func readMemory(text []byte) (total, free int64) {
	lines := bufio.NewScanner(bytes.NewReader(text))
	for lines.Scan() {
		words := strings.Fields(lines.Text())
		if len(words) < 2 {
			continue
		}
		kilobytes, _ := strconv.ParseInt(words[1], 10, 64)
		switch words[0] {
		case "MemTotal:":
			total = kilobytes << 10
		case "MemAvailable:":
			free = kilobytes << 10
		}
	}
	return total, free
}
