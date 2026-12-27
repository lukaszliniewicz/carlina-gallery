package testmedia

import (
	"fmt"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestTIFFBuildsDeterministicClassicAndBigFixtures(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		options TIFFOptions
	}{
		{name: "classic little endian grayscale 8", options: TIFFOptions{
			LittleEndian: true, Width: 4, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8,
			Orientation: 6, Pages: 1, IncludeICC: true,
		}},
		{name: "classic big endian RGB 8", options: TIFFOptions{
			Width: 5, Height: 4, SamplesPerPixel: 3, BitsPerSample: 8, Orientation: 1, Pages: 1,
		}},
		{name: "classic little endian grayscale 16", options: TIFFOptions{
			LittleEndian: true, Width: 3, Height: 5, SamplesPerPixel: 1, BitsPerSample: 16,
			Orientation: 8, Pages: 1,
		}},
		{name: "classic big endian RGB 16", options: TIFFOptions{
			Width: 3, Height: 4, SamplesPerPixel: 3, BitsPerSample: 16, Orientation: 3, Pages: 1,
		}},
		{name: "big little endian RGB 8", options: TIFFOptions{
			LittleEndian: true, BigTIFF: true, Width: 4, Height: 3, SamplesPerPixel: 3, BitsPerSample: 8,
			Orientation: 1, Pages: 1,
		}},
		{name: "big big endian RGB 16", options: TIFFOptions{
			BigTIFF: true, Width: 4, Height: 3, SamplesPerPixel: 3, BitsPerSample: 16,
			Orientation: 6, Pages: 1, IncludeICC: true,
		}},
		{name: "classic multipage", options: TIFFOptions{
			LittleEndian: true, Width: 3, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8,
			Orientation: 1, Pages: 2,
		}},
		{name: "big multipage", options: TIFFOptions{
			BigTIFF: true, Width: 3, Height: 3, SamplesPerPixel: 1, BitsPerSample: 8,
			Orientation: 1, Pages: 2,
		}},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			first, err := TIFF(test.options)
			if err != nil {
				t.Fatalf("TIFF() error = %v", err)
			}
			second, err := TIFF(test.options)
			if err != nil || string(first) != string(second) {
				t.Fatalf("TIFF() deterministic=%t error=%v", string(first) == string(second), err)
			}
			if err := imageformat.ValidateHeader(imageformat.FormatTIFF, first); err != nil {
				t.Fatalf("ValidateHeader(TIFF fixture) error = %v", err)
			}
			facts, err := readTIFFFixtureFacts(first)
			if err != nil {
				t.Fatalf("readTIFFFixtureFacts() error = %v", err)
			}
			if facts.width != test.options.Width || facts.height != test.options.Height ||
				facts.samples != test.options.SamplesPerPixel || facts.bits != test.options.BitsPerSample ||
				facts.orientation != test.options.Orientation || facts.pages != test.options.Pages ||
				facts.bigTIFF != test.options.BigTIFF || facts.hasICC != test.options.IncludeICC {
				t.Fatalf("fixture facts = %+v; options = %+v", facts, test.options)
			}
		})
	}
}

func TestTIFFRejectsInvalidFixtureOptions(t *testing.T) {
	t.Parallel()

	valid := TIFFOptions{LittleEndian: true, Width: 2, Height: 2, SamplesPerPixel: 1, BitsPerSample: 8, Orientation: 1, Pages: 1}
	for _, mutate := range []func(*TIFFOptions){
		func(value *TIFFOptions) { value.Width = 0 },
		func(value *TIFFOptions) { value.Height = 65 },
		func(value *TIFFOptions) { value.SamplesPerPixel = 2 },
		func(value *TIFFOptions) { value.BitsPerSample = 12 },
		func(value *TIFFOptions) { value.Orientation = 9 },
		func(value *TIFFOptions) { value.Pages = 0 },
	} {
		candidate := valid
		mutate(&candidate)
		if _, err := TIFF(candidate); err == nil {
			t.Errorf("TIFF(%+v) error = nil", candidate)
		}
	}
}

type tiffFixtureFacts struct {
	width, height int
	samples       int
	bits          int
	orientation   int
	pages         int
	bigTIFF       bool
	hasICC        bool
}

func readTIFFFixtureFacts(data []byte) (tiffFixtureFacts, error) {
	if len(data) < 8 {
		return tiffFixtureFacts{}, fmt.Errorf("TIFF fixture is too short")
	}
	little := string(data[:2]) == "II"
	if !little && string(data[:2]) != "MM" {
		return tiffFixtureFacts{}, fmt.Errorf("TIFF fixture has invalid byte order")
	}
	magic, err := tiffFixtureUint(data, 2, 2, little)
	if err != nil {
		return tiffFixtureFacts{}, err
	}
	facts := tiffFixtureFacts{}
	var offset uint64
	switch magic {
	case 42:
		offset, err = tiffFixtureUint(data, 4, 4, little)
	case 43:
		if len(data) < 16 {
			return tiffFixtureFacts{}, fmt.Errorf("BigTIFF fixture is too short")
		}
		offsetSize, offsetErr := tiffFixtureUint(data, 4, 2, little)
		zero, zeroErr := tiffFixtureUint(data, 6, 2, little)
		if offsetErr != nil || zeroErr != nil || offsetSize != 8 || zero != 0 {
			return tiffFixtureFacts{}, fmt.Errorf("BigTIFF fixture has invalid fixed header")
		}
		offset, err = tiffFixtureUint(data, 8, 8, little)
		facts.bigTIFF = true
	default:
		return tiffFixtureFacts{}, fmt.Errorf("TIFF fixture has invalid magic")
	}
	if err != nil {
		return tiffFixtureFacts{}, err
	}

	for offset != 0 {
		if facts.pages == 4 {
			return tiffFixtureFacts{}, fmt.Errorf("TIFF fixture has too many pages")
		}
		if (!facts.bigTIFF && offset%2 != 0) || (facts.bigTIFF && offset%8 != 0) {
			return tiffFixtureFacts{}, fmt.Errorf("TIFF fixture IFD is misaligned")
		}
		countWidth, entryWidth, nextWidth := uint64(2), uint64(12), uint64(4)
		if facts.bigTIFF {
			countWidth, entryWidth, nextWidth = 8, 20, 8
		}
		entryCount, countErr := tiffFixtureUint(data, int(offset), int(countWidth), little)
		if countErr != nil || entryCount > 32 || offset+countWidth+entryCount*entryWidth+nextWidth > uint64(len(data)) {
			return tiffFixtureFacts{}, fmt.Errorf("TIFF fixture IFD is invalid")
		}
		pageFacts, pageErr := readTIFFFixturePage(data, offset+countWidth, entryCount, entryWidth, facts.bigTIFF, little)
		if pageErr != nil {
			return tiffFixtureFacts{}, pageErr
		}
		if facts.pages == 0 {
			facts.width, facts.height = pageFacts.width, pageFacts.height
			facts.samples, facts.bits, facts.orientation = pageFacts.samples, pageFacts.bits, pageFacts.orientation
			facts.hasICC = pageFacts.hasICC
		}
		facts.pages++
		nextOffset := offset + countWidth + entryCount*entryWidth
		offset, err = tiffFixtureUint(data, int(nextOffset), int(nextWidth), little)
		if err != nil {
			return tiffFixtureFacts{}, err
		}
	}
	return facts, nil
}

type tiffFixturePageFacts struct {
	width, height int
	samples       int
	bits          int
	orientation   int
	hasICC        bool
}

func readTIFFFixturePage(data []byte, offset, entryCount, entryWidth uint64, bigTIFF, little bool) (tiffFixturePageFacts, error) {
	facts := tiffFixturePageFacts{}
	for index := uint64(0); index < entryCount; index++ {
		entryOffset := int(offset + index*entryWidth)
		tag, tagErr := tiffFixtureUint(data, entryOffset, 2, little)
		typeValue, typeErr := tiffFixtureUint(data, entryOffset+2, 2, little)
		countWidth, valueWidth := 4, 4
		if bigTIFF {
			countWidth, valueWidth = 8, 8
		}
		count, countErr := tiffFixtureUint(data, entryOffset+4, countWidth, little)
		value, valueErr := tiffFixtureUint(data, entryOffset+4+countWidth, valueWidth, little)
		if tagErr != nil || typeErr != nil || countErr != nil || valueErr != nil {
			return tiffFixturePageFacts{}, fmt.Errorf("TIFF fixture entry is truncated")
		}
		inlineShort := func() int {
			if little {
				return int(value & 0xffff)
			}
			if bigTIFF {
				return int(value >> 48)
			}
			return int(value >> 16)
		}
		switch tag {
		case 256:
			facts.width = int(value)
		case 257:
			facts.height = int(value)
		case 258:
			if typeValue != tiffTypeShort {
				return tiffFixturePageFacts{}, fmt.Errorf("TIFF fixture has invalid bits type")
			}
			if count == 1 || (bigTIFF && count == 3) {
				facts.bits = inlineShort()
			} else if count == 3 {
				first, sampleErr := tiffFixtureUint(data, int(value), 2, little)
				if sampleErr != nil {
					return tiffFixturePageFacts{}, sampleErr
				}
				facts.bits = int(first)
			}
		case 274:
			facts.orientation = inlineShort()
		case 277:
			facts.samples = inlineShort()
		case 34675:
			start, end := int(value), int(value+count)
			if typeValue != tiffTypeUndefined || start < 0 || end < start || end > len(data) || count < 40 || string(data[start+36:start+40]) != "acsp" {
				return tiffFixturePageFacts{}, fmt.Errorf("TIFF fixture has invalid ICC profile")
			}
			facts.hasICC = true
		}
	}
	if facts.width < 1 || facts.height < 1 || facts.samples < 1 || facts.bits < 1 || facts.orientation < 1 {
		return tiffFixturePageFacts{}, fmt.Errorf("TIFF fixture lacks required image facts")
	}
	return facts, nil
}

func tiffFixtureUint(data []byte, offset, width int, little bool) (uint64, error) {
	if offset < 0 || width < 1 || offset > len(data)-width {
		return 0, fmt.Errorf("TIFF fixture is truncated")
	}
	var value uint64
	if little {
		for index := width - 1; index >= 0; index-- {
			value = value<<8 | uint64(data[offset+index])
		}
		return value, nil
	}
	for index := 0; index < width; index++ {
		value = value<<8 | uint64(data[offset+index])
	}
	return value, nil
}
