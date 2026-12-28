package computer

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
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
	// A container may have a limit. The file says "max" if there is none.
	if text, err := os.ReadFile("/sys/fs/cgroup/memory.max"); err == nil {
		if limit, err := strconv.ParseInt(strings.TrimSpace(string(text)), 10, 64); err == nil {
			computer.MemoryBytes, computer.FreeMemoryBytes = min(computer.MemoryBytes, limit), min(computer.FreeMemoryBytes, limit)
		}
	}
	return nil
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
