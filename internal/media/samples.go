package media

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
)

// losslessPNG keeps nothing but the pixels. More compression takes much longer and saves
// little.
const losslessPNG = "[compression=1,filter=sub,keep=none]"

// Samples are what the large preview of one photo looks like in several qualities.
type Samples struct {
	Width, Height int
	// Original is the same picture without loss, as a PNG.
	Original []byte
	Pictures map[PreviewQuality][]byte
}

// RenderSamples writes the large preview of a photo in several qualities of a format.
func (renderer *Renderer) RenderSamples(ctx context.Context, source Original, format PreviewFormat, qualities []PreviewQuality) (Samples, error) {
	directory, input, err := renderer.prepare(ctx, source)
	if err != nil {
		return Samples{}, err
	}
	defer os.RemoveAll(directory)
	edge := previewEdge(PreviewLarge, source.Width, source.Height)
	picture, original := filepath.Join(directory, "preview.v"), filepath.Join(directory, "original.png")
	if err := renderer.upright(ctx, directory, input, picture, edge); err != nil {
		return Samples{}, err
	}
	path := func(quality PreviewQuality) string { return filepath.Join(directory, string(quality)+format.Ending()) }
	wanted := []string{"", picture, original + losslessPNG, strconv.Itoa(edge)}
	for _, quality := range qualities {
		wanted = append(wanted, picture, path(quality)+PreviewEncoding{format, quality}.options(PreviewLarge), strconv.Itoa(edge))
	}
	printed, err := renderer.output(ctx, renderer.options.PicturesCommand, wanted...)
	if err != nil {
		return Samples{}, err
	}
	sizes, err := pictureSizes(printed, 1)
	if err != nil {
		return Samples{}, err
	}
	samples := Samples{Width: sizes[0].X, Height: sizes[0].Y, Pictures: map[PreviewQuality][]byte{}}
	if samples.Original, err = os.ReadFile(original); err != nil {
		return Samples{}, previewStorageFailure()
	}
	for _, quality := range qualities {
		if samples.Pictures[quality], err = os.ReadFile(path(quality)); err != nil {
			return Samples{}, previewStorageFailure()
		}
	}
	return samples, nil
}

// SampleMaker makes samples in the process that answers the pages.
type SampleMaker struct{ converter *Converter }

func NewSampleMaker(converter *Converter) SampleMaker { return SampleMaker{converter} }

func (maker SampleMaker) Make(ctx context.Context, source Original, format PreviewFormat, qualities []PreviewQuality) (Samples, error) {
	renderer, err := NewRenderer(RendererOptions{PicturesCommand: PicturesProgram})
	if err != nil {
		return Samples{}, err
	}
	return renderer.RenderSamples(ctx, source, format, qualities)
}

// PNG converts a sample for a browser that cannot read JPEG XL, without loss, because a
// JPEG would show the mistakes of two formats.
func (maker SampleMaker) PNG(ctx context.Context, sample []byte) ([]byte, error) {
	if err := maker.converter.slots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer maker.converter.slots.Release(1)
	ctx, cancel := context.WithTimeout(ctx, conversionTime)
	defer cancel()
	return maker.converter.convert(ctx, sample, "sample.png"+losslessPNG)
}
