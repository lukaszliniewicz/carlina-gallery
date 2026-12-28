package photodetails

import (
	"bytes"
	"encoding/binary"
)

type iptcFields struct {
	title, description, creator, copyright string
	keywords                               [][]string
}

// readIPTC reads the oldest of the standards. A JPEG holds its fields among
// others of Photoshop.
func readIPTC(block []byte) (result iptcFields) {
	if len(block) > maximumBlock {
		return result
	}
	if resources, found := bytes.CutPrefix(block, []byte("Photoshop 3.0\x00")); found {
		block = photoshopResource(resources, 0x0404)
	}
	for len(block) >= 5 && block[0] == 0x1c {
		record, number, length := block[1], block[2], int(binary.BigEndian.Uint16(block[3:]))
		// Longer fields than these are pictures.
		if block = block[5:]; length > len(block) || length > 0x7fff {
			break
		}
		value := block[:length]
		block = block[length:]
		if record != 2 {
			continue
		}
		switch number {
		case 5:
			result.title = decode(value)
		case 25:
			if len(result.keywords) < maximumKeywords {
				result.keywords = append(result.keywords, []string{decode(value)})
			}
		case 80:
			result.creator = decode(value)
		case 116:
			result.copyright = decode(value)
		case 120:
			result.description = decode(value)
		}
	}
	return result
}

// photoshopResource returns one of the blocks that Photoshop writes one after
// the other: a signature, a number, a name and the content.
func photoshopResource(block []byte, wanted uint16) []byte {
	for len(block) >= 12 && string(block[:4]) == "8BIM" {
		number := binary.BigEndian.Uint16(block[4:])
		name := int(block[6]) + 1
		start := 6 + name + name%2
		if start+4 > len(block) {
			return nil
		}
		length := int64(binary.BigEndian.Uint32(block[start:]))
		block = block[start+4:]
		if length > int64(len(block)) {
			return nil
		}
		if number == wanted {
			return block[:length]
		}
		block = block[min(length+length%2, int64(len(block))):]
	}
	return nil
}
