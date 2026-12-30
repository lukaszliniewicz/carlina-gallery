package testmedia

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"unicode/utf16"
)

// EXIFField is one field of an EXIF directory. Its value is a string, a uint8, a
// uint16, a uint32, or one of the types below.
type EXIFField struct {
	Tag   uint16
	Value any
}

type (
	Fractions [][2]uint32
	// SignedFractions can be below zero.
	SignedFractions [][2]int32
	Shorts          []uint16
	Bytes           []uint8
	// UTF16 is how Windows writes text.
	UTF16 string
	// Undefined are bytes that mean something to one camera only.
	Undefined []byte
)

// EXIF writes the directories for the photo, the camera and the place after the
// signature and the byte order of the given kind, such as "II*\x00". Without fields
// for the camera, there is no directory for it either.
func EXIF(signature string, photo, camera, place []EXIFField) []byte {
	var order interface {
		binary.ByteOrder
		binary.AppendByteOrder
	} = binary.LittleEndian
	if signature[0] == 'M' {
		order = binary.BigEndian
	}
	encode := func(value any) (kind uint16, count uint32, content []byte) {
		switch value := value.(type) {
		case string:
			return 2, uint32(len(value) + 1), append([]byte(value), 0)
		case uint8:
			return 1, 1, []byte{value}
		case uint16:
			return 3, 1, order.AppendUint16(nil, value)
		case uint32:
			return 4, 1, order.AppendUint32(nil, value)
		case Bytes:
			return 1, uint32(len(value)), value
		case Shorts:
			for _, number := range value {
				content = order.AppendUint16(content, number)
			}
			return 3, uint32(len(value)), content
		case Fractions:
			for _, fraction := range value {
				content = order.AppendUint32(order.AppendUint32(content, fraction[0]), fraction[1])
			}
			return 5, uint32(len(value)), content
		case SignedFractions:
			for _, fraction := range value {
				content = order.AppendUint32(order.AppendUint32(content, uint32(fraction[0])), uint32(fraction[1]))
			}
			return 10, uint32(len(value)), content
		case UTF16:
			for _, unit := range utf16.Encode([]rune(value + "\x00")) {
				content = binary.LittleEndian.AppendUint16(content, unit)
			}
			return 1, uint32(len(content)), content
		case Undefined:
			return 7, uint32(len(value)), value
		}
		panic(fmt.Sprintf("no EXIF for %T", value))
	}
	result := order.AppendUint32([]byte(signature), 8)
	write := func(fields []EXIFField) {
		start := len(result)
		data := start + 2 + 12*len(fields) + 4
		var after []byte
		result = order.AppendUint16(result, uint16(len(fields)))
		for _, field := range fields {
			kind, count, content := encode(field.Value)
			result = order.AppendUint32(order.AppendUint16(order.AppendUint16(result, field.Tag), kind), count)
			if len(content) <= 4 {
				result = append(result, append(content, 0, 0, 0, 0)[:4]...)
				continue
			}
			result = order.AppendUint32(result, uint32(data+len(after)))
			after = append(after, content...)
		}
		result = append(append(result, 0, 0, 0, 0), after...)
	}
	// The first directory names the places of the others, which are only known
	// once it is written.
	links := []uint32{0, 0}
	for range 2 {
		fields := append(photo[:len(photo):len(photo)], EXIFField{0x8825, links[1]})
		if camera != nil {
			fields = append(fields, EXIFField{0x8769, links[0]})
		}
		slices.SortFunc(fields, func(a, b EXIFField) int { return int(a.Tag) - int(b.Tag) })
		result = result[:8]
		write(fields)
		links[0] = uint32(len(result))
		write(camera)
		links[1] = uint32(len(result))
		write(place)
	}
	return result
}

// JPEGWithMetadata puts blocks of metadata into a JPEG. Empty ones are left out.
func JPEGWithMetadata(jpeg, exif, xmp, iptc []byte) []byte {
	result := bytes.Clone(jpeg[:2])
	segment := func(marker byte, prefix string, content []byte) {
		if len(content) > 0 {
			result = append(result, 0xff, marker)
			result = binary.BigEndian.AppendUint16(result, uint16(2+len(prefix)+len(content)))
			result = append(append(result, prefix...), content...)
		}
	}
	segment(0xe1, "Exif\x00\x00", exif)
	segment(0xe1, "http://ns.adobe.com/xap/1.0/\x00", xmp)
	if len(iptc) > 0 {
		segment(0xed, "Photoshop 3.0\x008BIM\x04\x04\x00\x00", append(binary.BigEndian.AppendUint32(nil, uint32(len(iptc))), iptc...))
	}
	return append(result, jpeg[2:]...)
}

// IPTC writes one field after the other. Numbers can come more than once.
func IPTC(fields ...any) (result []byte) {
	for index := 0; index < len(fields); index += 2 {
		value := fields[index+1].(string)
		result = append(result, 0x1c, 2, byte(fields[index].(int)))
		result = append(binary.BigEndian.AppendUint16(result, uint16(len(value))), value...)
	}
	return result
}

// WithPicture adds what makes a TIFF a picture of 64 by 48 pixels. The pixels are
// the start of the file, whatever that is. For cameras it is a DNG.
func WithPicture(fields []EXIFField, camera bool) []EXIFField {
	bytesPerPixel, bits, colours, samples := uint32(3), any(Shorts{8, 8, 8}), uint16(2), uint16(3)
	if camera {
		bytesPerPixel, bits, colours, samples = 2, uint16(16), 32803, 1
	}
	fields = append(fields[:len(fields):len(fields)],
		EXIFField{0x0100, uint32(64)}, EXIFField{0x0101, uint32(48)}, EXIFField{0x0102, bits}, EXIFField{0x0103, uint16(1)},
		EXIFField{0x0106, colours}, EXIFField{0x0111, uint32(8)}, EXIFField{0x0115, samples}, EXIFField{0x0116, uint32(48)},
		EXIFField{0x0117, 64 * 48 * bytesPerPixel})
	if camera {
		fields = append(fields, EXIFField{0x828d, Shorts{2, 2}}, EXIFField{0x828e, Bytes{0, 1, 1, 2}},
			EXIFField{0xc612, Bytes{1, 4, 0, 0}}, EXIFField{0xc614, "Example One"})
	}
	// The pixels need a file that is long enough.
	return append(fields, EXIFField{0xea1c, Undefined(make([]byte, 64*48*bytesPerPixel))})
}

// DNGWithJPEG is a DNG of WithPicture into which the camera has put a JPEG of the given
// size.
func DNGWithJPEG(fields []EXIFField, jpeg []byte, width, height int) []byte {
	order := binary.LittleEndian
	dng := func(directory int) []byte {
		return EXIF("II*\x00", append(WithPicture(fields, true), EXIFField{0x014a, uint32(directory)}), nil, nil)
	}
	file := dng(len(dng(0)))
	entries := [][2]uint32{{0x00fe, 1}, {0x0100, uint32(width)}, {0x0101, uint32(height)}, {0x0103, 7}, {0x0106, 6},
		{0x0111, 0}, {0x0115, 3}, {0x0117, uint32(len(jpeg))}}
	entries[5][1] = uint32(len(file) + 2 + 12*len(entries) + 4)
	file = order.AppendUint16(file, uint16(len(entries)))
	for _, entry := range entries {
		file = order.AppendUint16(order.AppendUint16(file, uint16(entry[0])), 4)
		file = order.AppendUint32(order.AppendUint32(file, 1), entry[1])
	}
	return append(append(file, 0, 0, 0, 0), jpeg...)
}
