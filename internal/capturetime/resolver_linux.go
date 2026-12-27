//go:build linux

package capturetime

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// NewProductionResolver reads one fixed system tzdata authority. It never
// consults TZ, the process local zone, browser input paths, or aliases.
func NewProductionResolver() (Resolver, error) {
	return newProductionResolver(systemZoneinfoRoot)
}

func newProductionResolver(zoneinfoRoot string) (Resolver, error) {
	version, err := readSystemTZDataVersion(zoneinfoRoot)
	if err != nil {
		return nil, ErrTZDataUnavailable
	}
	zones, err := readSystemCanonicalZones(zoneinfoRoot)
	if err != nil {
		return nil, ErrTZDataUnavailable
	}
	return NewPureResolver(version, zones)
}

func readSystemTZDataVersion(zoneinfoRoot string) (string, error) {
	file, err := os.Open(filepath.Join(zoneinfoRoot, "tzdata.zi"))
	if err != nil {
		return "", err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	if !scanner.Scan() {
		return "", ErrTZDataUnavailable
	}
	fields := strings.Fields(scanner.Text())
	if len(fields) != 3 || fields[0] != "#" || fields[1] != "version" || !validTZDataVersion(fields[2]) {
		return "", ErrTZDataUnavailable
	}
	return fields[2], nil
}

func readSystemCanonicalZones(zoneinfoRoot string) (map[string][]byte, error) {
	file, err := os.Open(filepath.Join(zoneinfoRoot, "zone1970.tab"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	zones := map[string][]byte{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		// zone1970.tab's optional fourth column is a human comment. It is
		// intentionally ignored: only the canonical IANA zone field is input
		// to the fixed authority. Extra columns preserve compatibility with
		// current tzdata without becoming configuration.
		if len(fields) < 3 || !validCanonicalZoneName(fields[2]) {
			return nil, ErrTZDataUnavailable
		}
		bytes, readErr := os.ReadFile(filepath.Join(zoneinfoRoot, fields[2]))
		if readErr != nil {
			return nil, readErr
		}
		zones[fields[2]] = bytes
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	utc, err := os.ReadFile(filepath.Join(zoneinfoRoot, "UTC"))
	if err != nil {
		return nil, err
	}
	zones["UTC"] = utc
	return zones, nil
}
