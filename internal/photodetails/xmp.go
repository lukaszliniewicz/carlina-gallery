package photodetails

import (
	"bytes"
	"encoding/xml"
	"math"
	"slices"
	"strconv"
	"strings"
)

type xmpFields struct {
	title, description, creator, copyright, lens string
	rating                                       *int
	keywords                                     [][]string
	location                                     *Location
	mentionsPlace                                bool
}

const (
	nameRDF       = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	nameDublin    = "http://purl.org/dc/elements/1.1/ "
	nameXMP       = "http://ns.adobe.com/xap/1.0/ "
	nameAux       = "http://ns.adobe.com/exif/1.0/aux/ "
	nameEXIF      = "http://cipa.jp/exif/1.0/ "
	nameEXIFAdobe = "http://ns.adobe.com/exif/1.0/ "
	nameLightroom = "http://ns.adobe.com/lightroom/1.0/ "
	nameDigikam   = "http://www.digikam.org/ns/1.0/ "
	nameMicrosoft = "http://ns.microsoft.com/photo/1.0/ "

	maximumXMPDepth = 32
)

// namespaces are those of the properties that usefulXMP reads.
var namespaces = []string{nameDublin, nameXMP, nameAux, nameEXIF, nameEXIFAdobe, nameLightroom, nameDigikam, nameMicrosoft}

// isKnown compares without putting the names together: a file can have a namespace of
// half a megabyte in front of thousands of properties.
func isKnown(namespace string) bool {
	return slices.ContainsFunc(namespaces, func(name string) bool { return name[:len(name)-1] == namespace })
}

// readXMP reads the properties of a photo. XMP writes a property as an attribute,
// as an element with text, or as an element with a list.
func readXMP(block []byte) (result xmpFields) {
	defer func() {
		// Coordinates can also be in a damaged part, or belong to a place in a list.
		result.mentionsPlace = bytes.Contains(block, []byte("GPSLatitude"))
	}()
	if len(block) == 0 || len(block) > maximumBlock {
		return result
	}
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimRight(block, "\x00")))
	properties := make(map[string][]string)
	add := func(name xml.Name, value string) {
		if !isKnown(name.Space) {
			return
		}
		key := name.Space + " " + name.Local
		if value = strings.TrimSpace(value); value != "" && len(properties[key]) < maximumKeywords {
			properties[key] = append(properties[key], value)
		}
	}
	// The path from the RDF to the present element: a description, a property of
	// the photo, a list, an entry of the list.
	var path []xml.Name
	var text strings.Builder
	rdf := func(local string) xml.Name { return xml.Name{Space: nameRDF, Local: local} }
	started := false
	for {
		token, err := decoder.Token()
		if err != nil || len(path) > maximumXMPDepth {
			// What was read before the damage is good.
			return usefulXMP(properties)
		}
		switch token := token.(type) {
		case xml.StartElement:
			if !started {
				started = token.Name == rdf("RDF")
				continue
			}
			path = append(path, token.Name)
			text.Reset()
			if len(path) == 1 && token.Name == rdf("Description") {
				for _, attribute := range token.Attr {
					add(attribute.Name, attribute.Value)
				}
			}
		case xml.CharData:
			if len(path) >= 2 {
				text.Write(token)
			}
		case xml.EndElement:
			if len(path) == 0 {
				continue
			}
			if path[0] == rdf("Description") && (len(path) == 2 || len(path) == 4 && token.Name == rdf("li")) {
				add(path[1], text.String())
			}
			text.Reset()
			path = path[:len(path)-1]
		}
	}
}

func usefulXMP(properties map[string][]string) (result xmpFields) {
	// Texts in several languages begin with the one that counts for all.
	get := func(names ...string) string {
		for _, name := range names {
			if values := properties[name]; len(values) > 0 {
				return values[0]
			}
		}
		return ""
	}
	result.title = get(nameDublin + "title")
	result.description = get(nameDublin + "description")
	result.creator = strings.Join(properties[nameDublin+"creator"], ", ")
	result.copyright = get(nameDublin + "rights")
	result.lens = get(nameEXIF+"LensModel", nameAux+"Lens")
	if rating, err := strconv.ParseFloat(get(nameXMP+"Rating"), 64); err == nil && rating >= -1 && rating <= 5 {
		stars := int(math.Round(rating))
		result.rating = &stars
	}
	latitude, known := xmpCoordinate(get(nameEXIFAdobe+"GPSLatitude"), "N", "S", 90)
	longitude, both := xmpCoordinate(get(nameEXIFAdobe+"GPSLongitude"), "E", "W", 180)
	if known && both && (latitude != 0 || longitude != 0) {
		result.location = &Location{Latitude: latitude, Longitude: longitude}
	}
	for _, list := range []struct{ name, separator string }{
		{nameLightroom + "hierarchicalSubject", "|"}, {nameDigikam + "TagsList", "/"}, {nameMicrosoft + "LastKeywordXMP", "/"},
	} {
		for _, keyword := range properties[list.name] {
			result.keywords = append(result.keywords, strings.Split(keyword, list.separator))
		}
	}
	for _, keyword := range properties[nameDublin+"subject"] {
		result.keywords = append(result.keywords, []string{keyword})
	}
	return result
}

// xmpCoordinate reads "48,30.5N" with minutes, or "48,30,30N" with seconds.
func xmpCoordinate(text, positive, negative string, maximum float64) (float64, bool) {
	sign := 1.0
	number, found := strings.CutSuffix(text, positive)
	if !found {
		sign = -1
		if number, found = strings.CutSuffix(text, negative); !found {
			return 0, false
		}
	}
	parts := strings.Split(number, ",")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, false
	}
	degrees, unit := 0.0, 1.0
	for index, part := range parts {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil || !(value >= 0) || index > 0 && value >= 60 {
			return 0, false
		}
		degrees += value / unit
		unit *= 60
	}
	return sign * degrees, degrees <= maximum
}
