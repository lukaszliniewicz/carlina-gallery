// Package testmedia builds small deterministic redistributable media fixtures.
package testmedia

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
)

// InspectionJPEG returns a 24x16 JPEG with deterministic EXIF orientation,
// capture time/offset, and GPS fields. It contains no private corpus data.
func InspectionJPEG() ([]byte, error) {
	fixture := image.NewNRGBA(image.Rect(0, 0, 24, 16))
	for y := range 16 {
		for x := range 24 {
			fixture.SetNRGBA(x, y, color.NRGBA{
				R: uint8(20 + x*8), G: uint8(30 + y*12), B: uint8((x*7 + y*11) % 256), A: 255,
			})
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, fixture, &jpeg.Options{Quality: 95}); err != nil {
		return nil, fmt.Errorf("encode inspection JPEG: %w", err)
	}
	payload := inspectionEXIFPayload()
	segmentLength := len(payload) + 2
	if segmentLength > 0xffff {
		return nil, fmt.Errorf("inspection EXIF payload is too large")
	}
	jpegData := encoded.Bytes()
	result := make([]byte, 0, len(jpegData)+len(payload)+4)
	result = append(result, jpegData[:2]...)
	result = append(result, 0xff, 0xe1, byte(segmentLength>>8), byte(segmentLength))
	result = append(result, payload...)
	result = append(result, jpegData[2:]...)
	return result, nil
}

func inspectionEXIFPayload() []byte {
	const (
		ifd0Offset     = 8
		exifIFDOffset  = 50
		exifDataOffset = 92
		gpsIFDOffset   = 124
		gpsDataOffset  = 250
		tiffLength     = 322
	)
	tiff := make([]byte, tiffLength)
	copy(tiff[:2], []byte("II"))
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], ifd0Offset)

	writeIFDCount(tiff, ifd0Offset, 3)
	writeShortEntry(tiff, ifd0Offset+2, 0x0112, 6)
	writeLongEntry(tiff, ifd0Offset+14, 0x8769, exifIFDOffset)
	writeLongEntry(tiff, ifd0Offset+26, 0x8825, gpsIFDOffset)

	writeIFDCount(tiff, exifIFDOffset, 3)
	writeOffsetEntry(tiff, exifIFDOffset+2, 0x9003, 2, 20, exifDataOffset)
	writeOffsetEntry(tiff, exifIFDOffset+14, 0x9011, 2, 7, exifDataOffset+20)
	writeInlineASCIIEntry(tiff, exifIFDOffset+26, 0x9291, "125\x00")
	copy(tiff[exifDataOffset:exifDataOffset+20], []byte("2026:08:04 12:34:56\x00"))
	copy(tiff[exifDataOffset+20:exifDataOffset+27], []byte("+02:00\x00"))

	writeIFDCount(tiff, gpsIFDOffset, 10)
	writeInlineBytesEntry(tiff, gpsIFDOffset+2, 0x0000, []byte{2, 3, 0, 0})
	writeInlineASCIIEntry(tiff, gpsIFDOffset+14, 0x0001, "N\x00")
	writeOffsetEntry(tiff, gpsIFDOffset+26, 0x0002, 5, 3, gpsDataOffset)
	writeInlineASCIIEntry(tiff, gpsIFDOffset+38, 0x0003, "E\x00")
	writeOffsetEntry(tiff, gpsIFDOffset+50, 0x0004, 5, 3, gpsDataOffset+24)
	writeInlineBytesEntry(tiff, gpsIFDOffset+62, 0x0005, []byte{0})
	writeOffsetEntry(tiff, gpsIFDOffset+74, 0x0006, 5, 1, gpsDataOffset+48)
	writeInlineASCIIEntry(tiff, gpsIFDOffset+86, 0x0010, "T\x00")
	writeOffsetEntry(tiff, gpsIFDOffset+98, 0x0011, 5, 1, gpsDataOffset+56)
	writeOffsetEntry(tiff, gpsIFDOffset+110, 0x001f, 5, 1, gpsDataOffset+64)

	writeRationals(tiff, gpsDataOffset, [][2]uint32{{50, 1}, {3, 1}, {30, 1}})
	writeRationals(tiff, gpsDataOffset+24, [][2]uint32{{19, 1}, {56, 1}, {15, 1}})
	writeRationals(tiff, gpsDataOffset+48, [][2]uint32{{2503, 10}})
	writeRationals(tiff, gpsDataOffset+56, [][2]uint32{{1234, 10}})
	writeRationals(tiff, gpsDataOffset+64, [][2]uint32{{35, 10}})

	payload := make([]byte, 6+len(tiff))
	copy(payload[:6], []byte{'E', 'x', 'i', 'f', 0, 0})
	copy(payload[6:], tiff)
	return payload
}

func writeIFDCount(data []byte, offset int, count uint16) {
	binary.LittleEndian.PutUint16(data[offset:offset+2], count)
}

func writeShortEntry(data []byte, offset int, tag, value uint16) {
	binary.LittleEndian.PutUint16(data[offset:offset+2], tag)
	binary.LittleEndian.PutUint16(data[offset+2:offset+4], 3)
	binary.LittleEndian.PutUint32(data[offset+4:offset+8], 1)
	binary.LittleEndian.PutUint16(data[offset+8:offset+10], value)
}

func writeLongEntry(data []byte, offset int, tag uint16, value uint32) {
	writeOffsetEntry(data, offset, tag, 4, 1, value)
}

func writeOffsetEntry(data []byte, offset int, tag, valueType uint16, count, value uint32) {
	binary.LittleEndian.PutUint16(data[offset:offset+2], tag)
	binary.LittleEndian.PutUint16(data[offset+2:offset+4], valueType)
	binary.LittleEndian.PutUint32(data[offset+4:offset+8], count)
	binary.LittleEndian.PutUint32(data[offset+8:offset+12], value)
}

func writeInlineASCIIEntry(data []byte, offset int, tag uint16, value string) {
	binary.LittleEndian.PutUint16(data[offset:offset+2], tag)
	binary.LittleEndian.PutUint16(data[offset+2:offset+4], 2)
	binary.LittleEndian.PutUint32(data[offset+4:offset+8], uint32(len(value)))
	copy(data[offset+8:offset+12], []byte(value))
}

func writeInlineBytesEntry(data []byte, offset int, tag uint16, value []byte) {
	binary.LittleEndian.PutUint16(data[offset:offset+2], tag)
	binary.LittleEndian.PutUint16(data[offset+2:offset+4], 1)
	binary.LittleEndian.PutUint32(data[offset+4:offset+8], uint32(len(value)))
	copy(data[offset+8:offset+12], value)
}

func writeRationals(data []byte, offset int, values [][2]uint32) {
	for _, value := range values {
		binary.LittleEndian.PutUint32(data[offset:offset+4], value[0])
		binary.LittleEndian.PutUint32(data[offset+4:offset+8], value[1])
		offset += 8
	}
}
