//go:build !linux

package mcpbridge

func readConnectionFile(string) ([]byte, error) {
	return nil, errConnectionFile
}

func writeConnectionFile(string, []byte) error {
	return errConnectionFile
}
