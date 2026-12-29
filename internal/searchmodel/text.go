package searchmodel

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/text/unicode/norm"
)

const (
	// textPieces is how many pieces of words the model reads. After the last one comes
	// endOfText, and then nothing but zeros.
	textPieces = 64
	endOfText  = 1

	punctuation = "!\"#$%&'()*+,-./:;<=>?@[\\]^`{|}~"
)

// packedVocabulary has the pieces of words in the order of their numbers, each after
// its length in one byte.
//
//go:embed vocabulary.gz
var packedVocabulary []byte

// vocabulary has the number of every piece.
var vocabulary = sync.OnceValue(func() map[string]int32 {
	reader, err := gzip.NewReader(bytes.NewReader(packedVocabulary))
	if err != nil {
		panic("the vocabulary of the search model is damaged: " + err.Error())
	}
	contents, err := io.ReadAll(reader)
	if err != nil {
		panic("the vocabulary of the search model is damaged: " + err.Error())
	}
	pieces, rest := make(map[string]int32, 256000), string(contents)
	for number := int32(0); rest != ""; number++ {
		end := 1 + int(rest[0])
		pieces[rest[1:end]] = number
		rest = rest[end:]
	}
	return pieces
})

// numbersOf turns a text into what the model reads: the numbers of pieces of words.
func numbersOf(text string) (numbers [textPieces]int32) {
	known := vocabulary()
	var pieces []string
	for _, letter := range simple(text) {
		if _, exists := known[string(letter)]; exists {
			pieces = append(pieces, string(letter))
			continue
		}
		for _, value := range []byte(string(letter)) {
			pieces = append(pieces, fmt.Sprintf("<0x%02X>", value))
		}
	}
	// Two neighbours that make another piece are joined, those with the lowest number
	// first.
	for {
		best, at := int32(len(known)), -1
		for index := 1; index < len(pieces); index++ {
			if number, exists := known[pieces[index-1]+pieces[index]]; exists && number < best {
				best, at = number, index
			}
		}
		if at < 0 {
			break
		}
		pieces[at-1] += pieces[at]
		pieces = append(pieces[:at], pieces[at+1:]...)
	}
	pieces = pieces[:min(len(pieces), textPieces-1)]
	for index, piece := range pieces {
		numbers[index] = known[piece]
	}
	numbers[len(pieces)] = endOfText
	return numbers
}

// simple writes a text as the model knows texts: in small letters, without punctuation,
// and with a sign of its own for the space between two words.
func simple(text string) string {
	text = strings.Map(func(letter rune) rune {
		switch {
		case letter == '_':
			return ' '
		case strings.ContainsRune(punctuation, letter):
			return -1
		}
		return letter
	}, norm.NFC.String(text))
	return strings.Join(strings.Fields(strings.ToLower(text)), "▁")
}
