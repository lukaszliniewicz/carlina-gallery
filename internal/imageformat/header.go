package imageformat

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// ValidateHeader performs a bounded signature preflight for one supported
// original format. It deliberately does not attempt a full decode; isolated
// media inspection remains the final authority after publication.
func ValidateHeader(format Format, header []byte) error {
	valid := false
	switch format {
	case FormatJPEG:
		valid = len(header) >= 3 && bytes.Equal(header[:3], []byte{0xff, 0xd8, 0xff})
	case FormatPNG:
		valid = len(header) >= 8 && bytes.Equal(header[:8], []byte{137, 'P', 'N', 'G', 13, 10, 26, 10})
	case FormatTIFF:
		valid = hasTIFFHeader(header)
	case FormatWebP:
		valid = len(header) >= 12 && bytes.Equal(header[:4], []byte("RIFF")) && bytes.Equal(header[8:12], []byte("WEBP"))
	case FormatJXL:
		valid = (len(header) >= 2 && bytes.Equal(header[:2], []byte{0xff, 0x0a})) ||
			len(header) >= 12 && bytes.Equal(header[:12], []byte{0, 0, 0, 12, 'J', 'X', 'L', ' ', 13, 10, 0x87, 10})
	case FormatAVIF:
		valid = hasISOBMFFBrand(header, "avif", "avis")
	case FormatHEIC:
		valid = hasISOBMFFBrand(header, "heic", "heix", "hevc", "hevx")
	case FormatHEIF:
		valid = hasISOBMFFBrand(header, "mif1", "msf1")
	case FormatNEF, FormatDNG, FormatARW:
		valid = hasTIFFHeader(header)
	case FormatCR2:
		valid = hasClassicTIFFHeader(header) && len(header) >= 12 && bytes.Equal(header[8:12], []byte{'C', 'R', 2, 0})
	case FormatCR3:
		valid = hasISOBMFFBrand(header, "crx ")
	case FormatRAF:
		valid = len(header) >= 16 && bytes.Equal(header[:16], []byte("FUJIFILMCCD-RAW "))
	case FormatORF:
		valid = len(header) >= 4 && (bytes.Equal(header[:4], []byte{'I', 'I', 'R', 'O'}) ||
			bytes.Equal(header[:4], []byte{'M', 'M', 'O', 'R'}))
	case FormatRW2:
		valid = hasPanasonicHeader(header)
	case FormatRAW:
		valid = hasClassicTIFFHeader(header) || hasPanasonicHeader(header)
	}
	if !valid {
		return fmt.Errorf("bytes do not match declared image format %d", format)
	}
	return nil
}

func hasTIFFHeader(header []byte) bool {
	return hasClassicTIFFHeader(header) ||
		(len(header) >= 8 && (bytes.Equal(header[:8], []byte{'I', 'I', 43, 0, 8, 0, 0, 0}) ||
			bytes.Equal(header[:8], []byte{'M', 'M', 0, 43, 0, 8, 0, 0})))
}

func hasClassicTIFFHeader(header []byte) bool {
	return len(header) >= 4 &&
		(bytes.Equal(header[:4], []byte{'I', 'I', 42, 0}) || bytes.Equal(header[:4], []byte{'M', 'M', 0, 42}))
}

func hasPanasonicHeader(header []byte) bool {
	return len(header) >= 4 && bytes.Equal(header[:4], []byte{'I', 'I', 'U', 0})
}

func hasISOBMFFBrand(header []byte, accepted ...string) bool {
	if len(header) < 16 || !bytes.Equal(header[4:8], []byte("ftyp")) {
		return false
	}
	boxSize := int(binary.BigEndian.Uint32(header[:4]))
	if boxSize < 16 {
		return false
	}
	available := min(boxSize, len(header))
	for _, brand := range accepted {
		if len(brand) == 4 && bytes.Equal(header[8:12], []byte(brand)) {
			return true
		}
	}
	for offset := 16; offset+4 <= available; offset += 4 {
		for _, brand := range accepted {
			if len(brand) == 4 && bytes.Equal(header[offset:offset+4], []byte(brand)) {
				return true
			}
		}
	}
	return false
}
