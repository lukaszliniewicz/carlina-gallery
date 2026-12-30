package photodetails

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testmedia"
)

var (
	photo = []testmedia.EXIFField{
		{Tag: tagDescription, Value: "From the camera"}, {Tag: tagMake, Value: "Example"}, {Tag: tagModel, Value: "Example One"},
		{Tag: tagSoftware, Value: "Firmware 1.2"}, {Tag: tagArtist, Value: "Somebody"}, {Tag: tagRating, Value: uint16(2)},
		{Tag: tagCopyright, Value: "(c) Somebody"},
	}
	camera = []testmedia.EXIFField{
		{Tag: tagExposure, Value: testmedia.Fractions{{1, 250}}}, {Tag: tagAperture, Value: testmedia.Fractions{{28, 10}}},
		{Tag: tagISO, Value: uint16(400)}, {Tag: tagFlash, Value: uint16(0x19)}, {Tag: tagFocalLength, Value: testmedia.Fractions{{50, 1}}},
		{Tag: tagFocalLength3, Value: uint16(75)}, {Tag: tagLens, Value: "Example 50mm f/1.8"},
	}
	place = []testmedia.EXIFField{
		{Tag: tagLatitudeRef, Value: "N"}, {Tag: tagLatitude, Value: testmedia.Fractions{{48, 1}, {30, 1}, {0, 0}}},
		{Tag: tagLongitudeRef, Value: "W"}, {Tag: tagLongitude, Value: testmedia.Fractions{{9, 1}, {15, 1}, {0, 1}}},
		{Tag: tagAltitudeRef, Value: uint8(1)}, {Tag: tagAltitude, Value: testmedia.Fractions{{25, 10}}},
		{Tag: tagDirection, Value: testmedia.Fractions{{1234, 10}}},
	}
)

// fromEXIF is what the three directories say.
func fromEXIF() Details {
	return Details{
		CameraMake: "Example", CameraModel: "Example One", Lens: "Example 50mm f/1.8", FocalLength: new(50.0), FocalLength35mm: new(75),
		Aperture: new(2.8), ExposureSeconds: new(0.004), ISO: new(400), FlashFired: new(true), Software: "Firmware 1.2",
		Description: "From the camera", Creator: "Somebody", Copyright: "(c) Somebody", Rating: new(2),
		Location: &Location{Latitude: 48.5, Longitude: -9.25, AltitudeM: new(-2.5), Direction: new(123.4)}, MentionsPlace: true,
	}
}

func packet(properties string) []byte {
	return []byte(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?><x:xmpmeta xmlns:x="adobe:ns:meta/">` +
		`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
		`xmlns:xmp="http://ns.adobe.com/xap/1.0/" xmlns:lr="http://ns.adobe.com/lightroom/1.0/" xmlns:digiKam="http://www.digikam.org/ns/1.0/" ` +
		`xmlns:aux="http://ns.adobe.com/exif/1.0/aux/" xmlns:exif="http://ns.adobe.com/exif/1.0/">` + properties + `</rdf:RDF></x:xmpmeta><?xpacket end="w"?>`)
}

func assertDetails(t *testing.T, got, want Details) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		gotText, _ := json.Marshal(got)
		wantText, _ := json.Marshal(want)
		t.Errorf("details =\n%s\nwant\n%s", gotText, wantText)
	}
}

func box(name string, contents ...[]byte) []byte {
	content := bytes.Join(contents, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(content))), name...), content...)
}

// longBox has the size in the place for boxes above 4 GB.
func longBox(name string, content []byte) []byte {
	return append(binary.BigEndian.AppendUint64(append(binary.BigEndian.AppendUint32(nil, 1), name...), uint64(16+len(content))), content...)
}

// lastBox has no size, because it goes on until the end of the file.
func lastBox(name string, content []byte) []byte {
	return append(append(make([]byte, 4), name...), content...)
}

// Every camera writes the same fields into a file of its own kind.
func TestReadFile(t *testing.T) {
	const signatureJPEG = "\xff\xd8\xff\xda"
	exif := testmedia.EXIF("II*\x00", photo, camera, place)
	edited := packet(`<rdf:Description rdf:about="" xmp:Rating="4"/>`)
	jpeg := testmedia.JPEGWithMetadata([]byte(signatureJPEG), exif, edited, testmedia.IPTC(5, "From an editor"))
	withEdit := fromEXIF()
	withEdit.Rating = new(4)
	withTitle := withEdit
	withTitle.Title = "From an editor"

	raf := append([]byte("FUJIFILMCCD-RAW 0201"), make([]byte, 100)...)
	binary.BigEndian.PutUint32(raf[84:], uint32(len(raf)))
	panasonic := testmedia.EXIF("IIU\x00", []testmedia.EXIFField{{Tag: tagPanasonicJPEG, Value: testmedia.Undefined(jpeg)}}, nil, nil)
	only := func(fields []testmedia.EXIFField) []byte { return testmedia.EXIF("II*\x00", fields, nil, nil) }
	fromCamera := bytes.Join([][]byte{[]byte("\x85\xc0\xb6\x87\x82\x0f\x11\xe0\x81\x11\xf4\xce\x46\x2b\x6a\x48"),
		box("CNCV", make([]byte, 30)), box("CMT1", only(photo)), box("CMT2", only(camera)), box("CMT4", only(place))}, nil)
	fromEditor := append([]byte("\xbe\x7a\xcf\xcb\x97\xa9\x42\xe8\x9c\x71\x99\x94\x91\xe3\xaf\xac"), edited...)
	canon := func(boxes ...[]byte) []byte {
		return append(box("ftyp", []byte("crx "), make([]byte, 16)), bytes.Join(boxes, nil)...)
	}

	for name, test := range map[string]struct {
		file []byte
		want Details
	}{
		"TIFF, little end first": {exif, fromEXIF()},
		"TIFF, big end first":    {testmedia.EXIF("MM\x00*", photo, camera, place), fromEXIF()},
		"phone, one directory":   {testmedia.EXIF("II*\x00", append(photo[:len(photo):len(photo)], camera...), nil, place), fromEXIF()},
		"with XMP": {testmedia.EXIF("II*\x00", append(photo[:len(photo):len(photo)],
			testmedia.EXIFField{Tag: tagXMP, Value: testmedia.Undefined(edited)}), camera, place), withEdit},
		"Olympus":                      {testmedia.EXIF("IIRO", photo, camera, place), fromEXIF()},
		"Panasonic":                    {panasonic, withTitle},
		"Fujifilm":                     {append(raf, jpeg...), withTitle},
		"Canon":                        {canon(box("moov", box("free"), box("uuid", fromCamera)), box("uuid", fromEditor), box("mdat", make([]byte, 100))), withEdit},
		"Canon, sizes in other places": {canon(box("moov", longBox("uuid", fromCamera)), lastBox("uuid", fromEditor)), withEdit},
		"unknown":                      {bytes.Repeat([]byte("photo "), 30), Details{}},
		"short":                        {exif[:60], Details{}},
	} {
		t.Run(name, func(t *testing.T) {
			assertDetails(t, ReadFile(bytes.NewReader(test.file), int64(len(test.file))), test.want)
		})
	}
}

func TestReadBlocks(t *testing.T) {
	exif := testmedia.EXIF("II*\x00", photo, camera, place)
	for name, test := range map[string]struct {
		blocks Blocks
		want   Details
	}{
		"nothing":       {Blocks{}, Details{}},
		"only a camera": {Blocks{EXIF: append([]byte("Exif\x00\x00"), exif...)}, fromEXIF()},
		"XMP with elements": {Blocks{XMP: packet(`<rdf:Description rdf:about="">
			<dc:title><rdf:Alt><rdf:li xml:lang="x-default"> The lake </rdf:li><rdf:li xml:lang="de">Der See</rdf:li></rdf:Alt></dc:title>
			<dc:description><rdf:Alt><rdf:li xml:lang="x-default">Two
boats &amp; a bridge</rdf:li></rdf:Alt></dc:description>
			<dc:creator><rdf:Seq><rdf:li>One Person</rdf:li><rdf:li>Another</rdf:li></rdf:Seq></dc:creator>
			<dc:rights><rdf:Alt><rdf:li xml:lang="x-default">Free to use</rdf:li></rdf:Alt></dc:rights>
			<xmp:Rating>-1</xmp:Rating><aux:Lens>Example Zoom</aux:Lens>
		</rdf:Description>`)}, Details{Title: "The lake", Description: "Two\nboats & a bridge", Creator: "One Person, Another",
			Copyright: "Free to use", Rating: new(-1), Lens: "Example Zoom"}},
		"keywords in every form": {Blocks{
			XMP: packet(`<rdf:Description rdf:about="">
				<dc:subject><rdf:Bag><rdf:li>Berlin</rdf:li><rdf:li>places</rdf:li><rdf:li>Holiday</rdf:li></rdf:Bag></dc:subject>
				<lr:hierarchicalSubject><rdf:Bag><rdf:li>Places|Berlin</rdf:li><rdf:li>Holiday</rdf:li></rdf:Bag></lr:hierarchicalSubject>
				<digiKam:TagsList><rdf:Seq><rdf:li>Places/Berlin</rdf:li><rdf:li>Animals/Dogs</rdf:li></rdf:Seq></digiKam:TagsList>
			</rdf:Description>`),
			IPTC: testmedia.IPTC(25, "holiday", 25, "Bridge"),
		}, Details{Keywords: [][]string{{"Places", "Berlin"}, {"Animals", "Dogs"}, {"Holiday"}, {"Bridge"}}}},
		"IPTC of an old program": {Blocks{IPTC: testmedia.IPTC(5, "Caf\xe9", 120, "Stra\xdfe", 80, "J\xf6rg", 116, "\xa9 1999", 25, "\x84Z\xfcrich\x93")},
			Details{Title: "Café", Description: "Straße", Creator: "Jörg", Copyright: "© 1999", Keywords: [][]string{{"„Zürich“"}}}},
		"IPTC with UTF-8": {Blocks{IPTC: testmedia.IPTC(5, "Łódź", 25, "東京")}, Details{Title: "Łódź", Keywords: [][]string{{"東京"}}}},
		"fields of Windows": {Blocks{EXIF: testmedia.EXIF("II*\x00", []testmedia.EXIFField{
			{Tag: tagWinTitle, Value: testmedia.UTF16("Łódź")}, {Tag: tagWinComment, Value: testmedia.UTF16("By the river")},
			{Tag: tagWinAuthor, Value: testmedia.UTF16("Jörg")}, {Tag: tagWinKeywords, Value: testmedia.UTF16("river;boats")}}, nil, nil)},
			Details{Title: "Łódź", Description: "By the river", Creator: "Jörg", Keywords: [][]string{{"river"}, {"boats"}}}},
		"XMP counts before IPTC and EXIF": {Blocks{EXIF: exif, IPTC: testmedia.IPTC(120, "From IPTC"),
			XMP: packet(`<rdf:Description rdf:about="" dc:description="From XMP" aux:Lens="Another lens" xmp:Rating="5"/>`)},
			func() Details { want := fromEXIF(); want.Description, want.Rating = "From XMP", new(5); return want }()},
		"numbers that make no sense": {Blocks{EXIF: testmedia.EXIF("II*\x00", []testmedia.EXIFField{{Tag: tagRating, Value: uint16(99)}, {Tag: tagDescription, Value: "SONY DSC  "}},
			[]testmedia.EXIFField{{Tag: tagExposure, Value: testmedia.Fractions{{0, 0}}}, {Tag: tagAperture, Value: testmedia.Fractions{{0, 1}}}, {Tag: tagISO, Value: "auto"}},
			[]testmedia.EXIFField{{Tag: tagLatitudeRef, Value: "N"}, {Tag: tagLatitude, Value: testmedia.Fractions{{91, 1}, {0, 1}, {0, 1}}},
				{Tag: tagLongitudeRef, Value: "E"}, {Tag: tagLongitude, Value: testmedia.Fractions{{9, 1}, {0, 1}, {0, 1}}}})}, Details{MentionsPlace: true}},
		"no signal for the place": {Blocks{EXIF: testmedia.EXIF("II*\x00", nil, nil, []testmedia.EXIFField{
			{Tag: tagLatitudeRef, Value: "N"}, {Tag: tagLatitude, Value: testmedia.Fractions{{0, 1}, {0, 1}, {0, 1}}},
			{Tag: tagLongitudeRef, Value: "E"}, {Tag: tagLongitude, Value: testmedia.Fractions{{0, 1}, {0, 1}, {0, 1}}}})}, Details{}},
		"a place with a minus in it": {Blocks{EXIF: testmedia.EXIF("II*\x00", nil, nil, []testmedia.EXIFField{
			{Tag: tagLatitudeRef, Value: "N"}, {Tag: tagLatitude, Value: testmedia.SignedFractions{{48, 1}, {-1, 1}, {0, 1}}},
			{Tag: tagLongitudeRef, Value: "E"}, {Tag: tagLongitude, Value: testmedia.Fractions{{9, 1}, {0, 1}, {0, 1}}}})}, Details{MentionsPlace: true}},
		"a place only in XMP": {Blocks{XMP: packet(`<rdf:Description rdf:about="" exif:GPSLatitude="48,30.0N" exif:GPSLongitude="9,15,0W"/>`)},
			Details{Location: &Location{Latitude: 48.5, Longitude: -9.25}, MentionsPlace: true}},
		"a place in EXIF and another in XMP": {Blocks{EXIF: exif, XMP: packet(`<rdf:Description rdf:about="" exif:GPSLatitude="1,0.0N" exif:GPSLongitude="2,0.0E"/>`)},
			fromEXIF()},
		"half a place in XMP": {Blocks{XMP: packet(`<rdf:Description rdf:about="" exif:GPSLatitude="48,30.0N"/>`)}, Details{MentionsPlace: true}},
		"a place in XMP that makes no sense": {Blocks{XMP: packet(`<rdf:Description rdf:about="" exif:GPSLatitude="48,61.0N" exif:GPSLongitude="9,15,0W"/>`)},
			Details{MentionsPlace: true}},
		"a place behind damage in XMP": {Blocks{XMP: packet(`<rdf:Description rdf:about="" xmp:Rating="3"><dc:title></dc:x></rdf:Description><rdf:Description exif:GPSLatitude="48,30.0N"/>`)},
			Details{Rating: new(3), MentionsPlace: true}},
		"older fields for the exposure": {Blocks{EXIF: testmedia.EXIF("II*\x00", nil, []testmedia.EXIFField{
			{Tag: tagShutterSpeed, Value: testmedia.Fractions{{3, 1}}}, {Tag: tagApertureAPEX, Value: testmedia.Fractions{{2, 1}}},
			{Tag: tagISO, Value: uint16(65535)}, {Tag: tagHighISO, Value: uint32(102400)}}, nil)},
			Details{ExposureSeconds: new(0.125), Aperture: new(2.0), ISO: new(102400)}},
		"damaged XMP": {Blocks{XMP: packet(`<rdf:Description rdf:about="" xmp:Rating="3"><dc:title>Cut o`)}, Details{Rating: new(3)}},
	} {
		t.Run(name, func(t *testing.T) { assertDetails(t, Read(test.blocks), test.want) })
	}
}

// EXIF 3 measures from the ellipsoid with 0 and 1, and from the sea with 2 and 3.
func TestReadAltitude(t *testing.T) {
	for reference, want := range []*float64{new(2.5), new(-2.5), new(2.5), new(-2.5), nil} {
		fields := append(slices.Clone(place[:4]), testmedia.EXIFField{Tag: tagAltitudeRef, Value: uint8(reference)}, place[5])
		details := Read(Blocks{EXIF: testmedia.EXIF("II*\x00", nil, nil, fields)})
		assertDetails(t, details, Details{Location: &Location{Latitude: 48.5, Longitude: -9.25, AltitudeM: want}, MentionsPlace: true})
	}
}

// Every property can have a name of its own with a long address in front of it.
func TestReadManyNames(t *testing.T) {
	var attributes strings.Builder
	for number := range 20_000 {
		fmt.Fprintf(&attributes, ` long:a%d="1"`, number)
	}
	block := packet(`<rdf:Description xmlns:long="` + strings.Repeat("x", 500_000) + `"` + attributes.String() + ` xmp:Rating="3"/>`)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	assertDetails(t, Read(Blocks{XMP: block}), Details{Rating: new(3)})
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 200<<20 {
		t.Errorf("reading a block of %d bytes took %d MB", len(block), used>>20)
	}
}

// A file may be made to fill the memory or the database.
func TestReadLimits(t *testing.T) {
	var many []any
	for number := range 3000 {
		many = append(many, 25, fmt.Sprintf("keyword %d", number))
	}
	many = append(many, 5, "a\x00b\x07c\u202e"+strings.Repeat("x", 5000), 120, strings.Repeat("ü", 15_000))
	details := Read(Blocks{IPTC: testmedia.IPTC(many...)})
	if len(details.Keywords) != maximumKeywords || len(details.Title) != maximumTitle || !strings.HasPrefix(details.Title, "abcx") ||
		utf8.RuneCountInString(details.Description) != maximumDescription {
		t.Errorf("%d keywords, title of %d and description of %d", len(details.Keywords), len(details.Title), len(details.Description))
	}
	deep := packet(`<rdf:Description rdf:about="" xmp:Rating="3">` + strings.Repeat("<dc:title>", 1000) + "deep")
	assertDetails(t, Read(Blocks{XMP: deep}), Details{Rating: new(3)})
	assertDetails(t, Read(Blocks{XMP: append(packet(`<rdf:Description xmp:Rating="3"/>`), make([]byte, maximumBlock)...)}), Details{})
}

func FuzzRead(f *testing.F) {
	exif := testmedia.EXIF("II*\x00", photo, camera, place)
	f.Add(exif, packet(`<rdf:Description xmp:Rating="3"><dc:subject><rdf:Bag><rdf:li>a</rdf:li></rdf:Bag></dc:subject></rdf:Description>`),
		testmedia.IPTC(5, "Title", 25, "Keyword"))
	f.Add(testmedia.EXIF("MM\x00*", photo, camera, place), []byte("<a><b/>"),
		testmedia.JPEGWithMetadata([]byte("\xff\xd8"), nil, nil, testmedia.IPTC(5, "Title"))[6:])
	f.Fuzz(func(t *testing.T, exif, xmp, iptc []byte) {
		details := Read(Blocks{EXIF: exif, XMP: xmp, IPTC: iptc})
		ReadFile(bytes.NewReader(exif), int64(len(exif)))
		for _, text := range []string{details.CameraMake, details.CameraModel, details.Lens, details.Software, details.Title,
			details.Description, details.Creator, details.Copyright} {
			if !utf8.ValidString(text) || strings.ContainsRune(text, 0) || utf8.RuneCountInString(text) > maximumDescription {
				t.Errorf("unfit text %q", text)
			}
		}
		if _, err := json.Marshal(details); err != nil {
			t.Error(err) // for example a number that is infinite
		}
	})
}
