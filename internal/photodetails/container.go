package photodetails

import (
	"bytes"
	"encoding/binary"
	"io"
)

const (
	maximumSegments = 200 // of a JPEG before its picture begins
	maximumBoxes    = 200 // of one level of a CR3
)

// readContainer finds the details in a TIFF or in a file from a camera. Most
// cameras write a TIFF with a name of their own.
func readContainer(file io.ReaderAt, size int64) (exif exifFields, xmp, iptc []byte) {
	header := make([]byte, 92)
	if _, err := file.ReadAt(header, 0); err != nil {
		return exifFields{}, nil, nil
	}
	switch {
	case bytes.HasPrefix(header, []byte("FUJIFILMCCD-RAW ")):
		return readJPEG(file, int64(binary.BigEndian.Uint32(header[84:])))
	case bytes.Equal(header[4:12], []byte("ftypcrx ")):
		exif, xmp = readCR3(file, size)
		return exif, xmp, nil
	}
	tags := newTIFF(file, 0)
	if tags == nil {
		return exifFields{}, nil, nil
	}
	main := tags.directory(tags.start)
	if preview := main[tagPanasonicJPEG]; string(header[:4]) == "IIU\x00" && preview.count > 4 {
		// Panasonic keeps the details in the preview.
		return readJPEG(file, int64(tags.order.Uint32(preview.value[:])))
	}
	return tags.fields(), tags.bytes(main[tagXMP], maximumBlock), tags.bytes(main[tagIPTC], maximumBlock)
}

func readJPEG(file io.ReaderAt, start int64) (exif exifFields, xmp, iptc []byte) {
	position := start + 2
	for range maximumSegments {
		var header [4]byte
		if _, err := file.ReadAt(header[:], position); err != nil || header[0] != 0xff || header[1] == 0xda {
			break
		}
		length := int64(binary.BigEndian.Uint16(header[2:]))
		if length < 2 {
			break
		}
		if header[1] == 0xe1 || header[1] == 0xed {
			segment := make([]byte, length-2)
			if _, err := file.ReadAt(segment, position+4); err != nil {
				break
			}
			if block, found := bytes.CutPrefix(segment, []byte("Exif\x00\x00")); found {
				if tags := newTIFF(bytes.NewReader(block), 0); tags != nil {
					exif = tags.fields()
				}
			} else if block, found := bytes.CutPrefix(segment, []byte("http://ns.adobe.com/xap/1.0/\x00")); found {
				xmp = block
			} else if header[1] == 0xed {
				iptc = segment
			}
		}
		position += 2 + length
	}
	return exif, xmp, iptc
}

// readCR3 reads a file of newer Canon cameras: boxes in boxes, some of which
// hold a TIFF structure each for the photo, the camera and the place.
func readCR3(file io.ReaderAt, size int64) (exif exifFields, xmp []byte) {
	const (
		canon = "uuid\x85\xc0\xb6\x87\x82\x0f\x11\xe0\x81\x11\xf4\xce\x46\x2b\x6a\x48"
		adobe = "uuid\xbe\x7a\xcf\xcb\x97\xa9\x42\xe8\x9c\x71\x99\x94\x91\xe3\xaf\xac"
	)
	var settings Details
	var location *Location
	eachBox(file, 0, size, func(name string, start, end int64) {
		switch name {
		case adobe:
			if end-start <= maximumBlock {
				xmp = make([]byte, end-start)
				if _, err := file.ReadAt(xmp, start); err != nil {
					xmp = nil
				}
			}
		case "moov":
			eachBox(file, start, end, func(name string, start, end int64) {
				if name != canon {
					return
				}
				eachBox(file, start, end, func(name string, start, _ int64) {
					tags := newTIFF(file, start)
					if tags == nil {
						return
					}
					fields := tags.directory(tags.start)
					switch name {
					case "CMT1":
						exif = tags.mainFields(fields)
					case "CMT2":
						settings = tags.cameraFields(fields)
					case "CMT4":
						location = tags.location(fields)
					}
				})
			})
		}
	})
	return joinEXIF(exif, settings, location), xmp
}

// eachBox calls use with the name and the content of every box between start and
// end. The name of a box with a longer one includes it.
func eachBox(file io.ReaderAt, start, end int64, use func(name string, start, end int64)) {
	for range maximumBoxes {
		header := make([]byte, 16)
		if read, _ := file.ReadAt(header, start); read < 8 {
			return
		}
		name, content, length := string(header[4:8]), start+8, int64(binary.BigEndian.Uint32(header))
		switch {
		case length == 0:
			length = end - start
		case length == 1:
			length, content = int64(binary.BigEndian.Uint64(header[8:])), start+16
		}
		if name == "uuid" {
			kind := make([]byte, 16)
			if _, err := file.ReadAt(kind, content); err != nil {
				return
			}
			name, content = name+string(kind), content+16
		}
		if length < content-start || length > end-start {
			return
		}
		use(name, content, start+length)
		start += length
	}
}
