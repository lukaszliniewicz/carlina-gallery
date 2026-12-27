package testmedia

import "fmt"

const (
	tiffTypeShort     = 3
	tiffTypeLong      = 4
	tiffTypeUndefined = 7
	tiffTypeLong8     = 16
)

// TIFFOptions describes a deliberately small, uncompressed TIFF fixture. It
// is sufficient to exercise Carlina's input boundary without embedding any
// third-party or user-supplied image data.
type TIFFOptions struct {
	LittleEndian    bool
	BigTIFF         bool
	Width           int
	Height          int
	SamplesPerPixel int
	BitsPerSample   int
	Orientation     int
	Pages           int
	IncludeICC      bool
}

// TIFF returns a deterministic, uncompressed classic TIFF or BigTIFF fixture.
// The generated images intentionally stay tiny so they can be used in unit and
// native-media integration tests without a binary fixture corpus.
func TIFF(options TIFFOptions) ([]byte, error) {
	if options.Width < 1 || options.Width > 64 || options.Height < 1 || options.Height > 64 {
		return nil, fmt.Errorf("TIFF fixture dimensions must be between 1 and 64")
	}
	if options.SamplesPerPixel != 1 && options.SamplesPerPixel != 3 {
		return nil, fmt.Errorf("TIFF fixture samples per pixel must be one or three")
	}
	if options.BitsPerSample != 8 && options.BitsPerSample != 16 {
		return nil, fmt.Errorf("TIFF fixture bits per sample must be eight or sixteen")
	}
	if options.Orientation < 1 || options.Orientation > 8 {
		return nil, fmt.Errorf("TIFF fixture orientation must be between one and eight")
	}
	if options.Pages < 1 || options.Pages > 4 {
		return nil, fmt.Errorf("TIFF fixture page count must be between one and four")
	}

	firstIFDOffset := 8
	data := make([]byte, 0, 4096)
	if options.BigTIFF {
		firstIFDOffset = 16
		data = append(data, tiffByteOrder(options.LittleEndian)...)
		data = appendUint16(data, 43, options.LittleEndian)
		data = appendUint16(data, 8, options.LittleEndian)
		data = appendUint16(data, 0, options.LittleEndian)
		data = appendUint64(data, uint64(firstIFDOffset), options.LittleEndian)
	} else {
		data = append(data, tiffByteOrder(options.LittleEndian)...)
		data = appendUint16(data, 42, options.LittleEndian)
		data = appendUint32(data, uint32(firstIFDOffset), options.LittleEndian)
	}

	previousNextOffset := -1
	for page := 0; page < options.Pages; page++ {
		if page > 0 {
			alignment := 2
			if options.BigTIFF {
				alignment = 8
			}
			for len(data)%alignment != 0 {
				data = append(data, 0)
			}
		}
		pageOffset := len(data)
		if previousNextOffset >= 0 {
			if options.BigTIFF {
				putUint64(data, previousNextOffset, uint64(pageOffset), options.LittleEndian)
			} else {
				putUint32(data, previousNextOffset, uint32(pageOffset), options.LittleEndian)
			}
		}
		if options.BigTIFF {
			data, previousNextOffset = appendBigTIFFPage(data, options, page)
		} else {
			data, previousNextOffset = appendClassicTIFFPage(data, options, page)
		}
	}
	return data, nil
}

type tiffIFDEntry struct {
	tag   uint16
	type_ uint16
	count uint64
	value uint64
}

func appendClassicTIFFPage(data []byte, options TIFFOptions, page int) ([]byte, int) {
	entryCount := 11
	if options.IncludeICC {
		entryCount++
	}
	ifdOffset := len(data)
	ifdBytes := 2 + entryCount*12 + 4
	metadataOffset := ifdOffset + ifdBytes
	bitsOffset := 0
	if options.SamplesPerPixel == 3 {
		bitsOffset = metadataOffset
		metadataOffset += options.SamplesPerPixel * 2
	}
	profile := []byte(nil)
	iccOffset := 0
	if options.IncludeICC {
		profile = tiffICCProfile()
		iccOffset = metadataOffset
		metadataOffset += len(profile)
	}
	pixels := tiffPixels(options, page)
	pixelOffset := metadataOffset

	data = append(data, make([]byte, ifdBytes)...)
	if options.SamplesPerPixel == 3 {
		for range options.SamplesPerPixel {
			data = appendUint16(data, uint16(options.BitsPerSample), options.LittleEndian)
		}
	}
	data = append(data, profile...)
	data = append(data, pixels...)

	entries := tiffEntries(options, uint64(bitsOffset), uint64(iccOffset), uint64(pixelOffset), uint64(len(pixels)), false)
	putUint16(data, ifdOffset, uint16(len(entries)), options.LittleEndian)
	entryOffset := ifdOffset + 2
	for _, entry := range entries {
		putUint16(data, entryOffset, entry.tag, options.LittleEndian)
		putUint16(data, entryOffset+2, entry.type_, options.LittleEndian)
		putUint32(data, entryOffset+4, uint32(entry.count), options.LittleEndian)
		putUint32(data, entryOffset+8, uint32(entry.value), options.LittleEndian)
		entryOffset += 12
	}
	nextOffset := entryOffset
	putUint32(data, nextOffset, 0, options.LittleEndian)
	return data, nextOffset
}

func appendBigTIFFPage(data []byte, options TIFFOptions, page int) ([]byte, int) {
	entryCount := 11
	if options.IncludeICC {
		entryCount++
	}
	ifdOffset := len(data)
	ifdBytes := 8 + entryCount*20 + 8
	metadataOffset := (ifdOffset + ifdBytes + 7) &^ 7
	profile := []byte(nil)
	iccOffset := 0
	if options.IncludeICC {
		profile = tiffICCProfile()
		iccOffset = metadataOffset
		metadataOffset += len(profile)
	}
	pixels := tiffPixels(options, page)
	pixelOffset := (metadataOffset + 7) &^ 7

	data = append(data, make([]byte, pixelOffset-len(data))...)
	if options.IncludeICC {
		copy(data[iccOffset:iccOffset+len(profile)], profile)
	}
	data = append(data, pixels...)

	entries := tiffEntries(options, 0, uint64(iccOffset), uint64(pixelOffset), uint64(len(pixels)), true)
	putUint64(data, ifdOffset, uint64(len(entries)), options.LittleEndian)
	entryOffset := ifdOffset + 8
	for _, entry := range entries {
		putUint16(data, entryOffset, entry.tag, options.LittleEndian)
		putUint16(data, entryOffset+2, entry.type_, options.LittleEndian)
		putUint64(data, entryOffset+4, entry.count, options.LittleEndian)
		putUint64(data, entryOffset+12, entry.value, options.LittleEndian)
		entryOffset += 20
	}
	nextOffset := entryOffset
	putUint64(data, nextOffset, 0, options.LittleEndian)
	return data, nextOffset
}

func tiffEntries(options TIFFOptions, bitsOffset, iccOffset, pixelOffset, pixelBytes uint64, bigTIFF bool) []tiffIFDEntry {
	inlineShort := func(value uint16) uint64 {
		if options.LittleEndian {
			return uint64(value)
		}
		if bigTIFF {
			return uint64(value) << 48
		}
		return uint64(value) << 16
	}
	offsetType := uint16(tiffTypeLong)
	if bigTIFF {
		offsetType = tiffTypeLong8
	}
	bitsValue := inlineShort(uint16(options.BitsPerSample))
	bitsCount := uint64(1)
	if options.SamplesPerPixel == 3 {
		bitsValue = bitsOffset
		bitsCount = uint64(options.SamplesPerPixel)
		if bigTIFF {
			// Three SHORT values fit the eight-byte BigTIFF value field.
			// Classic TIFF's four-byte field instead holds an offset.
			value := uint64(options.BitsPerSample)
			bitsValue = value | value<<16 | value<<32
			if !options.LittleEndian {
				bitsValue <<= 16
			}
		}
	}
	entries := []tiffIFDEntry{
		{tag: 256, type_: offsetType, count: 1, value: uint64(options.Width)},
		{tag: 257, type_: offsetType, count: 1, value: uint64(options.Height)},
		{tag: 258, type_: tiffTypeShort, count: bitsCount, value: bitsValue},
		{tag: 259, type_: tiffTypeShort, count: 1, value: inlineShort(1)},
		{tag: 262, type_: tiffTypeShort, count: 1, value: inlineShort(tiffPhotometric(options.SamplesPerPixel))},
		{tag: 273, type_: offsetType, count: 1, value: pixelOffset},
		{tag: 274, type_: tiffTypeShort, count: 1, value: inlineShort(uint16(options.Orientation))},
		{tag: 277, type_: tiffTypeShort, count: 1, value: inlineShort(uint16(options.SamplesPerPixel))},
		{tag: 278, type_: offsetType, count: 1, value: uint64(options.Height)},
		{tag: 279, type_: offsetType, count: 1, value: pixelBytes},
		{tag: 284, type_: tiffTypeShort, count: 1, value: inlineShort(1)},
	}
	if options.IncludeICC {
		entries = append(entries, tiffIFDEntry{tag: 34675, type_: tiffTypeUndefined, count: uint64(len(tiffICCProfile())), value: iccOffset})
	}
	return entries
}

func tiffPhotometric(samples int) uint16 {
	if samples == 3 {
		return 2
	}
	return 1
}

func tiffPixels(options TIFFOptions, page int) []byte {
	bytesPerSample := options.BitsPerSample / 8
	pixels := make([]byte, 0, options.Width*options.Height*options.SamplesPerPixel*bytesPerSample)
	for y := range options.Height {
		for x := range options.Width {
			for sample := range options.SamplesPerPixel {
				value := uint16((x*17 + y*31 + sample*47 + page*59) & 0xff)
				if options.BitsPerSample == 16 {
					pixels = appendUint16(pixels, value*257, options.LittleEndian)
				} else {
					pixels = append(pixels, byte(value))
				}
			}
		}
	}
	return pixels
}

func tiffICCProfile() []byte {
	profile := make([]byte, 128)
	profile[3] = byte(len(profile))
	copy(profile[36:40], "acsp")
	return profile
}

func tiffByteOrder(little bool) []byte {
	if little {
		return []byte{'I', 'I'}
	}
	return []byte{'M', 'M'}
}

func appendUint16(data []byte, value uint16, little bool) []byte {
	if little {
		return append(data, byte(value), byte(value>>8))
	}
	return append(data, byte(value>>8), byte(value))
}

func appendUint32(data []byte, value uint32, little bool) []byte {
	if little {
		return append(data, byte(value), byte(value>>8), byte(value>>16), byte(value>>24))
	}
	return append(data, byte(value>>24), byte(value>>16), byte(value>>8), byte(value))
}

func appendUint64(data []byte, value uint64, little bool) []byte {
	if little {
		for shift := uint(0); shift < 64; shift += 8 {
			data = append(data, byte(value>>shift))
		}
		return data
	}
	for shift := uint(56); ; shift -= 8 {
		data = append(data, byte(value>>shift))
		if shift == 0 {
			return data
		}
	}
}

func putUint16(data []byte, offset int, value uint16, little bool) {
	copy(data[offset:offset+2], appendUint16(nil, value, little))
}

func putUint32(data []byte, offset int, value uint32, little bool) {
	copy(data[offset:offset+4], appendUint32(nil, value, little))
}

func putUint64(data []byte, offset int, value uint64, little bool) {
	copy(data[offset:offset+8], appendUint64(nil, value, little))
}
