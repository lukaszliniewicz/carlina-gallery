package catalog

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	// DeepZoomRepresentationContract identifies the small, fixed browser
	// representation. It is deliberately not a configurable derivative policy.
	DeepZoomRepresentationContract = "iiif3-jpeg-v1"
	// DeepZoomRenderContract is the fixed native rendering implementation.
	DeepZoomRenderContract = "libvips-v1"
	DeepZoomJPEGQuality    = 88
	DeepZoomTileSize       = 512
	DeepZoomTileOverlap    = 0
	maximumDeepZoomTiles   = 4096
)

var ErrUnsupportedDeepZoom = errors.New("deep zoom cannot be prepared for this image")

// DeepZoomPlan is the complete fixed IIIF Level 0 resource plan. Scale
// factors are ordered from full resolution outward and remain truthful to the
// underlying pyramid. Tiles is deliberately deduplicated by its public IIIF
// region/size request identity, because edge coordinates from two scales can
// otherwise address the exact same static route.
type DeepZoomPlan struct {
	Width          int
	Height         int
	TileSize       int
	TileOverlap    int
	ScaleFactors   []int
	Tiles          []DeepZoomTile
	MaximumScale   int
	Representation string
	Render         string
}

// DeepZoomTile names one precomputed source region and its exact output tile
// size. The coordinate identity is stable across worker retries for a pyramid
// generation. A single deterministic lowest-scale coordinate owns a canonical
// route when remainder edges overlap across scale levels.
type DeepZoomTile struct {
	ScaleFactor  int
	X            int
	Y            int
	RegionX      int
	RegionY      int
	RegionWidth  int
	RegionHeight int
	OutputWidth  int
	OutputHeight int
}

// DeepZoomIIIFRequest is the restricted canonical Level 0 tile request. It
// intentionally has no rotation, quality, or arbitrary-resize controls.
type DeepZoomIIIFRequest struct {
	Full         bool
	Max          bool
	RegionX      int
	RegionY      int
	RegionWidth  int
	RegionHeight int
	OutputWidth  int
	OutputHeight int
}

// PlanDeepZoom produces powers-of-two scale factors until the coarsest level
// fits one 512px tile. It never imposes a long-edge limit: only the hard tile
// count bounds work and storage for a request.
func PlanDeepZoom(width, height int) (DeepZoomPlan, error) {
	if width < 1 || height < 1 {
		return DeepZoomPlan{}, ErrUnsupportedDeepZoom
	}
	plan := DeepZoomPlan{
		Width: width, Height: height, TileSize: DeepZoomTileSize, TileOverlap: DeepZoomTileOverlap,
		Representation: DeepZoomRepresentationContract, Render: DeepZoomRenderContract,
	}
	servedRequests := make(map[string]struct{}, 32)
	for scale := 1; ; {
		levelWidth, ok := deepZoomCeilDiv(width, scale)
		if !ok {
			return DeepZoomPlan{}, ErrUnsupportedDeepZoom
		}
		levelHeight, ok := deepZoomCeilDiv(height, scale)
		if !ok {
			return DeepZoomPlan{}, ErrUnsupportedDeepZoom
		}
		columns, ok := deepZoomCeilDiv(levelWidth, DeepZoomTileSize)
		if !ok {
			return DeepZoomPlan{}, ErrUnsupportedDeepZoom
		}
		rows, ok := deepZoomCeilDiv(levelHeight, DeepZoomTileSize)
		if !ok || columns > maximumDeepZoomTiles || rows > maximumDeepZoomTiles ||
			columns > maximumDeepZoomTiles/rows {
			return DeepZoomPlan{}, ErrUnsupportedDeepZoom
		}
		plan.ScaleFactors = append(plan.ScaleFactors, scale)
		for y := 0; y < rows; y++ {
			for x := 0; x < columns; x++ {
				tile, valid := deepZoomTileForCoordinate(width, height, scale, x, y)
				if !valid {
					return DeepZoomPlan{}, ErrUnsupportedDeepZoom
				}
				requestKey := plan.canonicalRequestKey(tile)
				if _, alreadyServed := servedRequests[requestKey]; alreadyServed {
					// Scales are ascending, so the full-resolution coordinate owns
					// a remainder-edge request shared by lower-resolution levels.
					continue
				}
				if len(plan.Tiles) == maximumDeepZoomTiles {
					return DeepZoomPlan{}, ErrUnsupportedDeepZoom
				}
				servedRequests[requestKey] = struct{}{}
				plan.Tiles = append(plan.Tiles, tile)
			}
		}
		plan.MaximumScale = scale
		if levelWidth <= DeepZoomTileSize && levelHeight <= DeepZoomTileSize {
			return plan, nil
		}
		if scale > math.MaxInt/2 {
			return DeepZoomPlan{}, ErrUnsupportedDeepZoom
		}
		scale *= 2
	}
}

func deepZoomCeilDiv(value, divisor int) (int, bool) {
	if value < 1 || divisor < 1 || value > math.MaxInt-(divisor-1) {
		return 0, false
	}
	return (value + divisor - 1) / divisor, true
}

func deepZoomTileForCoordinate(width, height, scale, x, y int) (DeepZoomTile, bool) {
	if width < 1 || height < 1 || scale < 1 || x < 0 || y < 0 {
		return DeepZoomTile{}, false
	}
	startX := int64(x) * int64(DeepZoomTileSize) * int64(scale)
	startY := int64(y) * int64(DeepZoomTileSize) * int64(scale)
	if startX < 0 || startY < 0 || startX >= int64(width) || startY >= int64(height) ||
		startX > math.MaxInt || startY > math.MaxInt {
		return DeepZoomTile{}, false
	}
	regionWidth := min(int64(DeepZoomTileSize)*int64(scale), int64(width)-startX)
	regionHeight := min(int64(DeepZoomTileSize)*int64(scale), int64(height)-startY)
	outputWidth, widthOK := deepZoomCeilDiv(int(regionWidth), scale)
	outputHeight, heightOK := deepZoomCeilDiv(int(regionHeight), scale)
	if !widthOK || !heightOK || regionWidth > math.MaxInt || regionHeight > math.MaxInt {
		return DeepZoomTile{}, false
	}
	return DeepZoomTile{
		ScaleFactor: scale, X: x, Y: y,
		RegionX: int(startX), RegionY: int(startY), RegionWidth: int(regionWidth), RegionHeight: int(regionHeight),
		OutputWidth: outputWidth, OutputHeight: outputHeight,
	}, true
}

// ParseDeepZoomIIIFRequest accepts only canonical decimal `x,y,w,h` or the
// full-image `full` region with an exact IIIF `w,h` output pair. It also
// accepts OSD's literal `full/max` spelling as a distinct request shape; plan
// resolution permits that only for a full-resolution one-tile image. The
// static endpoint fixes rotation=0, quality=default, and format=jpg, so those
// controls are not represented here.
func ParseDeepZoomIIIFRequest(region, size string) (DeepZoomIIIFRequest, error) {
	request := DeepZoomIIIFRequest{}
	if region == "full" {
		request.Full = true
	} else {
		regionValues, ok := parseDeepZoomIntegers(region, 4)
		if !ok || regionValues[2] < 1 || regionValues[3] < 1 {
			return DeepZoomIIIFRequest{}, ErrNotFound
		}
		request.RegionX, request.RegionY = regionValues[0], regionValues[1]
		request.RegionWidth, request.RegionHeight = regionValues[2], regionValues[3]
	}
	if size == "max" {
		if !request.Full {
			return DeepZoomIIIFRequest{}, ErrNotFound
		}
		request.Max = true
		return request, nil
	}
	if strings.Count(size, ",") != 1 {
		return DeepZoomIIIFRequest{}, ErrNotFound
	}
	sizeValues, ok := parseDeepZoomIntegers(size, 2)
	if !ok || sizeValues[0] < 1 || sizeValues[1] < 1 {
		return DeepZoomIIIFRequest{}, ErrNotFound
	}
	request.OutputWidth, request.OutputHeight = sizeValues[0], sizeValues[1]
	return request, nil
}

func parseDeepZoomIntegers(value string, count int) ([]int, bool) {
	parts := strings.Split(value, ",")
	if len(parts) != count {
		return nil, false
	}
	values := make([]int, count)
	for index, part := range parts {
		if part == "" || strings.TrimSpace(part) != part {
			return nil, false
		}
		parsed, err := strconv.Atoi(part)
		if err != nil || parsed < 0 || strconv.Itoa(parsed) != part {
			return nil, false
		}
		values[index] = parsed
	}
	return values, true
}

// TileForIIIFRequest turns a strict descriptor request into the durable tile
// coordinate. It is used by tests and ensures callers cannot accidentally
// treat an arbitrary IIIF resize or crop as a precomputed tile.
func (plan DeepZoomPlan) TileForIIIFRequest(request DeepZoomIIIFRequest) (DeepZoomTile, error) {
	if request.Max {
		if !request.Full || request.RegionX != 0 || request.RegionY != 0 || request.RegionWidth != 0 || request.RegionHeight != 0 ||
			request.OutputWidth != 0 || request.OutputHeight != 0 {
			return DeepZoomTile{}, ErrNotFound
		}
		for _, tile := range plan.Tiles {
			if plan.isFullRegion(tile) && tile.OutputWidth == plan.Width && tile.OutputHeight == plan.Height {
				return tile, nil
			}
		}
		return DeepZoomTile{}, ErrNotFound
	}
	if request.OutputWidth < 1 || request.OutputHeight < 1 ||
		(request.Full && (request.RegionX != 0 || request.RegionY != 0 || request.RegionWidth != 0 || request.RegionHeight != 0)) {
		return DeepZoomTile{}, ErrNotFound
	}
	for _, tile := range plan.Tiles {
		regionMatches := request.Full && plan.isFullRegion(tile)
		if !request.Full {
			regionMatches = tile.RegionX == request.RegionX && tile.RegionY == request.RegionY &&
				tile.RegionWidth == request.RegionWidth && tile.RegionHeight == request.RegionHeight
		}
		if regionMatches && tile.OutputWidth == request.OutputWidth && tile.OutputHeight == request.OutputHeight {
			return tile, nil
		}
	}
	return DeepZoomTile{}, ErrNotFound
}

func (tile DeepZoomTile) CanonicalRegion() string {
	return fmt.Sprintf("%d,%d,%d,%d", tile.RegionX, tile.RegionY, tile.RegionWidth, tile.RegionHeight)
}

func (tile DeepZoomTile) CanonicalSize() string {
	return fmt.Sprintf("%d,%d", tile.OutputWidth, tile.OutputHeight)
}

func (plan DeepZoomPlan) isFullRegion(tile DeepZoomTile) bool {
	return tile.RegionX == 0 && tile.RegionY == 0 && tile.RegionWidth == plan.Width && tile.RegionHeight == plan.Height
}

// CanonicalRegion uses IIIF's `full` spelling only for the one stored tile
// whose source region covers the normalized image exactly.
func (plan DeepZoomPlan) CanonicalRegion(tile DeepZoomTile) string {
	if plan.isFullRegion(tile) {
		return "full"
	}
	return tile.CanonicalRegion()
}

func (plan DeepZoomPlan) canonicalRequestKey(tile DeepZoomTile) string {
	return plan.CanonicalRegion(tile) + "/" + tile.CanonicalSize()
}
