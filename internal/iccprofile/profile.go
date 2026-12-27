// Package iccprofile validates bounded ICC profile data and lists fixed system
// profile search candidates.
package iccprofile

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

const MaxProfileBytes = 4 << 20

var systemCandidates = [...]string{
	"/usr/share/color/icc/ghostscript/srgb.icc",
	"/usr/share/color/icc/colord/sRGB.icc",
	"/usr/share/color/icc/sRGB.icc",
	"/usr/local/share/color/icc/sRGB.icc",
}

// SystemCandidates returns the fixed system search order without exposing the
// package-owned backing storage to callers.
func SystemCandidates() []string {
	return append([]string(nil), systemCandidates[:]...)
}

// Validate checks the bounded structural ICC contract and returns only the
// declared profile bytes. It deliberately does not interpret a color-space
// tag or otherwise claim semantic sRGB conformance.
func Validate(profile []byte) ([]byte, error) {
	if len(profile) < 128 {
		return nil, fmt.Errorf("ICC profile is shorter than its 128-byte header")
	}
	if len(profile) > MaxProfileBytes {
		return nil, fmt.Errorf("ICC profile exceeds %d bytes", MaxProfileBytes)
	}
	declared := binary.BigEndian.Uint32(profile[:4])
	if declared < 128 || declared > uint32(len(profile)) || declared > MaxProfileBytes {
		return nil, fmt.Errorf("ICC profile declares an invalid size")
	}
	if !bytes.Equal(profile[36:40], []byte("acsp")) {
		return nil, fmt.Errorf("ICC profile signature is invalid")
	}
	return append([]byte(nil), profile[:declared]...), nil
}
