// Package computer says what the computer has on which the gallery runs, so that people
// and their programs can choose settings that suit it.
package computer

import "runtime"

// Computer is what the gallery may use. A container can have less than the computer.
type Computer struct {
	Processors int `json:"processors"`
	// MemoryBytes is all of it, and FreeMemoryBytes what programs could have now.
	MemoryBytes     int64 `json:"memory_bytes"`
	FreeMemoryBytes int64 `json:"free_memory_bytes"`
	// The disk is the one with the previews.
	DiskBytes     int64 `json:"disk_bytes"`
	FreeDiskBytes int64 `json:"free_disk_bytes"`
}

// Look asks the system. directory is where the previews are.
func Look(directory string) (Computer, error) {
	found := Computer{Processors: runtime.GOMAXPROCS(0)}
	err := found.measure(directory)
	return found, err
}
