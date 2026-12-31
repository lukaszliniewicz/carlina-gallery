package media

import (
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
)

// FaceDetector names what looks for faces: the model, and the numbers below that
// decide what it finds. Whoever changes any of them gives it a new name. Photos
// that were searched under another one are then searched again.
const FaceDetector = "yunet-2026may-1"

const (
	// The model knows faces from about 10 to 300 pixels. It sees every photo twice:
	// with this length of the longer side, for the small faces in a group, and with
	// half of it, for a face that fills the photo. In a photo of 12 megapixels, that
	// finds nine of ten faces of 50 pixels.
	faceSearchEdge = 1024
	// Most finds between 0.6 and 0.75 are no faces, some are faces in profile or
	// behind somebody. The score is kept, so that this can be decided later.
	minimumFaceScore = 0.6
	// minimumFace is the longer side of a face in pixels of the picture that its cut-out
	// comes from, which can be the large preview. Nobody can be recognised in fewer.
	minimumFace = 30
	// A cut-out has half a face around the face on every side. A model that compares
	// faces can turn it upright and still has pixels in every corner.
	cutOutFace   = 256
	cutOutMargin = 0.5
	// A cut-out is a JPEG by libvips, whatever the previews are: models read it, and
	// it is small.
	cutOutOptions = "[Q=85,keep=none,optimize-coding=true]"
)

// CertainFace is the score from which a find counts as a face: in groups, for
// people and in every number. It can change at any time, because the others are
// stored as well.
const CertainFace = 0.75

// Box is a part of a photo. Its numbers are fractions of the width and height of
// the upright photo.
type Box struct{ X, Y, Width, Height float64 }

// Overlap is what two boxes have in common, as a share of what they cover together.
func Overlap(one, other Box) float64 {
	width := min(one.X+one.Width, other.X+other.Width) - max(one.X, other.X)
	height := min(one.Y+one.Height, other.Y+other.Height) - max(one.Y, other.Y)
	if width <= 0 || height <= 0 {
		return 0
	}
	common := width * height
	return common / (one.Width*one.Height + other.Width*other.Height - common)
}

// MarkMatches says whether a frame somebody drew and a face the detector found
// are the same place. A frame is usually a square with room around the head, so
// the boxes need not overlap as closely as two finds do; each must contain the
// other's centre.
func MarkMatches(mark, find Box) bool {
	if Overlap(mark, find) < 0.25 {
		return false
	}
	return centreInside(mark, find) && centreInside(find, mark)
}

func centreInside(inner, outer Box) bool {
	x, y := inner.X+inner.Width/2, inner.Y+inner.Height/2
	return x >= outer.X && x <= outer.X+outer.Width &&
		y >= outer.Y && y <= outer.Y+outer.Height
}

// FaceMarkJobKind is the kind of the jobs in the media queue that refine a face
// somebody has marked.
const FaceMarkJobKind = "media.face_mark"

// FaceMarkJobPriority is after what somebody is looking at, and before everything
// that is done in advance.
const FaceMarkJobPriority int16 = 800

// Face is one face in a photo.
type Face struct {
	Box Box
	// Landmarks are x and y of the eye on the left of the picture, the other eye, the
	// tip of the nose, and the corners of the mouth on the left and right of the
	// picture. A point of a face that is cut off can lie outside the photo.
	Landmarks [10]float64
	// Score says how sure the detector was, up to 1.
	Score float64
	// Pixels is the longer side of the face in the photo, also of a part that is cut
	// off.
	Pixels int
	// CutOut is what the picture of the face shows.
	CutOut Box
	// Path is the JPEG of the cut-out. It is gone when the function that received the
	// face returns.
	Path string
}

// decodedOriginal is a photo that was decoded once for everything that is made of
// it. Both files are upright, and in the format of libvips.
type decodedOriginal struct {
	// stored has every pixel in the colours of the original. It is empty if only the
	// previews need something.
	stored string
	// picture is in sRGB, and its longer side has up to edge pixels.
	picture string
	edge    int
}

func decodeInto(directory string) *decodedOriginal {
	return &decodedOriginal{stored: filepath.Join(directory, "decoded.v"), picture: filepath.Join(directory, "upright.v"),
		edge: faceSearchEdge}
}

// arguments are those for scripts/pictures.c to decode a photo.
func (decoded *decodedOriginal) arguments(profile, photo string) []string {
	return []string{profile, photo, decoded.stored, "0", photo, decoded.picture, strconv.Itoa(decoded.edge)}
}

// FindFaces looks for the faces in a photo and hands them to use, also when there
// are none.
func (renderer *Renderer) FindFaces(ctx context.Context, source Original, use func([]Face) error) error {
	directory, input, err := renderer.prepare(ctx, source)
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	decoded := source.decoded
	if decoded == nil || decoded.stored == "" {
		decoded = decodeInto(directory)
		if err := renderer.run(ctx, renderer.options.PicturesCommand, decoded.arguments(profilePath(directory), input)...); err != nil {
			return err
		}
	}
	whole, err := readRGB(decoded.picture)
	if err != nil {
		return err
	}
	pictures := []rgb{whole}
	if half := whole.half(); half.width > 0 && half.height > 0 {
		pictures = append(pictures, half)
	}
	found, err := renderer.detector.find(ctx, pictures)
	if err != nil {
		return err
	}
	var candidates []candidate
	for index, places := range found {
		scale := float64(int(1)<<index) * float64(source.Width) / float64(whole.width)
		for _, place := range places {
			if !place.valid() {
				return renderFailure("media.faces_failed", "the search for faces failed", true)
			}
			if place = place.scaled(scale); place.longerSide() >= minimumFace {
				candidates = append(candidates, place)
			}
		}
	}
	faces, err := renderer.cutOut(ctx, directory, pixels{decoded.stored, source.Width, source.Height},
		pixels{decoded.picture, whole.width, whole.height}, mergeCandidates(candidates))
	if err != nil {
		return err
	}
	return use(faces)
}

// CutOutAgain makes the pictures of faces that FindFaces has found before in the same
// photo. CutOut and Pixels say which part of it they show.
func (renderer *Renderer) CutOutAgain(ctx context.Context, source Original, faces []Face, use func([]Face) error) error {
	directory, input, err := renderer.prepare(ctx, source)
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	decoded := decodeInto(directory)
	if err := renderer.run(ctx, renderer.options.PicturesCommand, decoded.arguments(profilePath(directory), input)...); err != nil {
		return err
	}
	pixel := func(share float64, edge int) int { return int(math.Round(share * float64(edge))) }
	arguments, faces := []string{profilePath(directory)}, slices.Clone(faces)
	for index := range faces {
		face := &faces[index]
		area := image.Rect(pixel(face.CutOut.X, source.Width), pixel(face.CutOut.Y, source.Height),
			pixel(face.CutOut.X+face.CutOut.Width, source.Width), pixel(face.CutOut.Y+face.CutOut.Height, source.Height))
		face.Path = filepath.Join(directory, strconv.Itoa(index)+".jpg")
		arguments = append(arguments, cut(decoded.stored, face.Path, area, float64(face.Pixels))...)
	}
	if err := renderer.run(ctx, renderer.options.PicturesCommand, arguments...); err != nil {
		return err
	}
	return use(faces)
}

// pixels is a file of libvips and its size when it is upright.
type pixels struct {
	path          string
	width, height int
}

// cutOut makes the pictures of the faces in the private directory. A large face
// comes from the smaller copy of the photo if that has all the pixels that the
// cut-out needs. To read a close-up from the original takes three times as long.
func (renderer *Renderer) cutOut(
	ctx context.Context, directory string, photo, smaller pixels, found []candidate,
) ([]Face, error) {
	var faces []Face
	arguments := []string{profilePath(directory)}
	for _, place := range found {
		from, there := photo, place
		if small := place.scaled(float64(smaller.width) / float64(photo.width)); small.longerSide() >= cutOutFace {
			from, there = smaller, small
		}
		face, area := describeFace(there, from.width, from.height)
		if area.Empty() {
			continue
		}
		face.Pixels = int(math.Round(place.longerSide()))
		face.Path = filepath.Join(directory, strconv.Itoa(len(faces))+".jpg")
		faces = append(faces, face)
		arguments = append(arguments, cut(from.path, face.Path, area, there.longerSide())...)
	}
	if len(faces) == 0 {
		return nil, nil
	}
	return faces, renderer.run(ctx, renderer.options.PicturesCommand, arguments...)
}

// cut has the arguments for scripts/pictures.c to cut out a face of some size. The
// picture is made smaller if the face has more pixels than a model needs. The profile
// would be larger than the picture of a small face. Without one, a JPEG is taken for
// sRGB, which it is. The area is in whole pixels, so it can be a little larger than its
// share of the face.
func cut(from, to string, area image.Rectangle, face float64) []string {
	longest := max(1, int(math.Round(float64(max(area.Dx(), area.Dy()))*min(1, cutOutFace/face))))
	longest = min(longest, cutOutFace*(1+2*cutOutMargin))
	return []string{from, to + cutOutOptions, pictureOf(area, longest)}
}

// describeFace also returns the pixels to cut out. The box of a face at the edge ends
// with the photo.
func describeFace(place candidate, width, height int) (face Face, area image.Rectangle) {
	photo := image.Rect(0, 0, width, height)
	box := image.Rect(int(math.Round(place[0])), int(math.Round(place[1])),
		int(math.Round(place[0]+place[2])), int(math.Round(place[1]+place[3]))).Intersect(photo)
	if box.Empty() {
		return Face{}, image.Rectangle{}
	}
	side := place.longerSide()
	middleX, middleY, reach := place[0]+place[2]/2, place[1]+place[3]/2, side*(0.5+cutOutMargin)
	area = image.Rect(int(math.Floor(middleX-reach)), int(math.Floor(middleY-reach)),
		int(math.Ceil(middleX+reach)), int(math.Ceil(middleY+reach))).Intersect(photo)
	face = Face{Box: part(box, photo), CutOut: part(area, photo), Score: place.score()}
	for point := 0; point < len(face.Landmarks); point += 2 {
		face.Landmarks[point] = place[4+point] / float64(width)
		face.Landmarks[point+1] = place[5+point] / float64(height)
	}
	return face, area
}

func part(area, photo image.Rectangle) Box {
	width, height := float64(photo.Dx()), float64(photo.Dy())
	return Box{X: float64(area.Min.X) / width, Y: float64(area.Min.Y) / height,
		Width: float64(area.Dx()) / width, Height: float64(area.Dy()) / height}
}

// rgb is a picture in sRGB with three bytes for each pixel.
type rgb struct {
	width, height int
	pixels        []byte
}

func (rgb) ColorModel() color.Model { return color.RGBAModel }

func (picture rgb) Bounds() image.Rectangle { return image.Rect(0, 0, picture.width, picture.height) }

func (picture rgb) At(x, y int) color.Color {
	pixel := picture.pixels[3*(y*picture.width+x):]
	return color.RGBA{R: pixel[0], G: pixel[1], B: pixel[2], A: 255}
}

// half is a picture with half the width and height.
func (picture rgb) half() rgb {
	half := rgb{width: picture.width / 2, height: picture.height / 2}
	half.pixels = make([]byte, 0, 3*half.width*half.height)
	line := 3 * picture.width
	for y := range half.height {
		for x := range half.width {
			first := 2*y*line + 6*x
			for colour := first; colour < first+3; colour++ {
				sum := int(picture.pixels[colour]) + int(picture.pixels[colour+3]) +
					int(picture.pixels[colour+line]) + int(picture.pixels[colour+line+3])
				half.pixels = append(half.pixels, byte((sum+2)/4))
			}
		}
	}
	return half
}

// largestRGB is the longer side of the small preview of a panorama. All other
// pictures for readRGB are smaller.
const largestRGB = 1080

// readRGB reads a small picture that scripts/pictures.c has made, in the format of
// libvips: 64 bytes that describe it, then the pixels.
func readRGB(path string) (rgb, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return rgb{}, previewStorageFailure()
	}
	unexpected := renderFailure("media.preview_output", "the pixels of a picture are not as expected", true)
	if len(contents) < 64 || binary.BigEndian.Uint32(contents) != 0xb6a6f208 {
		return rgb{}, unexpected
	}
	number := func(offset int) int { return int(int32(binary.LittleEndian.Uint32(contents[offset:]))) }
	picture := rgb{width: number(4), height: number(8)}
	bands, format, coding := number(12), number(20), number(24)
	contents = contents[64:]
	if picture.width < 1 || picture.width > largestRGB || picture.height < 1 || picture.height > largestRGB ||
		bands != 3 || format != 0 || coding != 0 || len(contents) < 3*picture.width*picture.height {
		return rgb{}, unexpected
	}
	picture.pixels = contents[:3*picture.width*picture.height]
	return picture, nil
}
