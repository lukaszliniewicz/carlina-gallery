package computer

import "testing"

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
