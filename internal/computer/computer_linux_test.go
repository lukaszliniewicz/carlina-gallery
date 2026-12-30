package computer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLook(t *testing.T) {
	t.Parallel()
	found, err := Look(t.TempDir())
	if err != nil || found.Processors < 1 || found.FreeMemoryBytes <= 0 || found.MemoryBytes < found.FreeMemoryBytes ||
		found.FreeDiskBytes <= 0 || found.DiskBytes < found.FreeDiskBytes {
		t.Errorf("this computer has %+v, %v", found, err)
	}
	if _, err := Look("/missing"); err == nil {
		t.Error("a folder that is not there has a disk")
	}
}

func TestReadMemory(t *testing.T) {
	t.Parallel()
	if total, free := readMemory([]byte("MemTotal:  2048 kB\nMemFree:  1 kB\nMemAvailable:   1024 kB\n\n")); total != 2<<20 || free != 1<<20 {
		t.Errorf("%d bytes, and %d are free", total, free)
	}
}

func TestAContainerHasLessMemory(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		files       map[string]string
		limit, used int64
		limited     bool
	}{
		"no container":    {nil, 0, 0, false},
		"no limit":        {map[string]string{"memory.max": "max\n", "memory.current": "5\n"}, 0, 0, false},
		"files give way":  {map[string]string{"memory.max": "1000\n", "memory.current": "900\n", "memory.stat": "anon 300\ninactive_file 500\nactive_file 100\n"}, 1000, 400, true},
		"nothing is said": {map[string]string{"memory.max": "1000\n"}, 1000, 0, true},
	} {
		directory := t.TempDir()
		for file, text := range test.files {
			if err := os.WriteFile(filepath.Join(directory, file), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if limit, used, limited := containerMemory(directory, newContainer); limit != test.limit || used != test.used || limited != test.limited {
			t.Errorf("%s: %d of %d are used, %t", name, used, limit, limited)
		}
		older := strings.NewReplacer("memory.max", "memory.limit_in_bytes", "memory.current", "memory.usage_in_bytes")
		for file, text := range test.files {
			if err := os.Remove(filepath.Join(directory, file)); err != nil {
				t.Fatal(err)
			}
			text = strings.NewReplacer("max", "9223372036854771712", "inactive_file 500", "inactive_file 1\ntotal_inactive_file 500").Replace(text)
			if err := os.WriteFile(filepath.Join(directory, older.Replace(file)), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if name == "no limit" {
			test.limit, test.used, test.limited = 9223372036854771712, 5, true
		}
		if limit, used, limited := containerMemory(directory, oldContainer); limit != test.limit || used != test.used || limited != test.limited {
			t.Errorf("%s, in an older container: %d of %d are used, %t", name, used, limit, limited)
		}
	}
}
