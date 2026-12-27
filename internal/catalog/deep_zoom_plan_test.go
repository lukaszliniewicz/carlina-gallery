package catalog

import (
	"errors"
	"testing"
)

func TestPlanDeepZoomUsesExactPowerOfTwoLevelZeroTiles(t *testing.T) {
	t.Parallel()

	plan, err := PlanDeepZoom(1025, 513)
	if err != nil {
		t.Fatalf("PlanDeepZoom() error = %v", err)
	}
	if plan.Representation != DeepZoomRepresentationContract || plan.Render != DeepZoomRenderContract ||
		plan.TileSize != 512 || plan.TileOverlap != 0 || plan.MaximumScale != 4 ||
		len(plan.ScaleFactors) != 3 || plan.ScaleFactors[0] != 1 || plan.ScaleFactors[1] != 2 || plan.ScaleFactors[2] != 4 {
		t.Fatalf("plan = %+v", plan)
	}
	// Full resolution is 3x2, half resolution 2x1, and quarter resolution 1x1.
	if len(plan.Tiles) != 9 {
		t.Fatalf("tile count = %d, want 9", len(plan.Tiles))
	}
	fullEdge, err := plan.TileForIIIFRequest(DeepZoomIIIFRequest{
		RegionX: 1024, RegionY: 512, RegionWidth: 1, RegionHeight: 1, OutputWidth: 1, OutputHeight: 1,
	})
	if err != nil || fullEdge.ScaleFactor != 1 || fullEdge.X != 2 || fullEdge.Y != 1 {
		t.Fatalf("edge = %+v, %v", fullEdge, err)
	}
	halfEdge, err := plan.TileForIIIFRequest(DeepZoomIIIFRequest{
		RegionX: 1024, RegionY: 0, RegionWidth: 1, RegionHeight: 513, OutputWidth: 1, OutputHeight: 257,
	})
	if err != nil || halfEdge.ScaleFactor != 2 || halfEdge.X != 1 || halfEdge.Y != 0 {
		t.Fatalf("half edge = %+v, %v", halfEdge, err)
	}
	if halfEdge.CanonicalRegion() != "1024,0,1,513" || halfEdge.CanonicalSize() != "1,257" {
		t.Fatalf("half edge static path = %s/%s, want 1024,0,1,513/1,257", halfEdge.CanonicalRegion(), halfEdge.CanonicalSize())
	}
	for _, arbitrary := range []DeepZoomIIIFRequest{
		{RegionX: 1024, RegionY: 0, RegionWidth: 1, RegionHeight: 513, OutputWidth: 1, OutputHeight: 258},
		{Full: true, OutputWidth: 257, OutputHeight: 130},
	} {
		if _, err := plan.TileForIIIFRequest(arbitrary); !errors.Is(err, ErrNotFound) {
			t.Fatalf("TileForIIIFRequest(arbitrary %+v) error = %v, want ErrNotFound", arbitrary, err)
		}
	}
}

func TestPlanDeepZoomDeduplicatesCanonicalRemainderRoutesAcrossScales(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		width, height        int
		wantRaw, wantDurable int
		collision            *DeepZoomIIIFRequest
		wantWinningScale     int
		wantX, wantY         int
	}{
		{
			name: "two-axis remainder", width: 1025, height: 1025, wantRaw: 14, wantDurable: 13,
			collision:        &DeepZoomIIIFRequest{RegionX: 1024, RegionY: 1024, RegionWidth: 1, RegionHeight: 1, OutputWidth: 1, OutputHeight: 1},
			wantWinningScale: 1, wantX: 2, wantY: 2,
		},
		{
			name: "one-axis remainder has distinct exact heights", width: 1025, height: 512, wantRaw: 6, wantDurable: 6,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan, err := PlanDeepZoom(test.width, test.height)
			if err != nil {
				t.Fatal(err)
			}
			raw := deepZoomDeclaredTiles(t, plan)
			if len(raw) != test.wantRaw || len(plan.Tiles) != test.wantDurable {
				t.Fatalf("raw/durable tile count = %d/%d, want %d/%d", len(raw), len(plan.Tiles), test.wantRaw, test.wantDurable)
			}
			info, err := deepZoomInfoFromPyramid(deepZoomPyramidState{
				AssetID: "asset", RevisionID: "revision", TileCount: len(plan.Tiles), StoredTileCount: len(plan.Tiles),
				ReadyTileCount: 0, JobState: "queued",
			}, plan)
			if err != nil || len(info.Tiles) != 1 || len(info.Tiles[0].ScaleFactors) != len(plan.ScaleFactors) {
				t.Fatalf("deep zoom descriptor = %+v, %v", info, err)
			}
			for index, scale := range plan.ScaleFactors {
				if info.Tiles[0].ScaleFactors[index] != scale {
					t.Fatalf("descriptor scale factor %d = %d, want %d", index, info.Tiles[0].ScaleFactors[index], scale)
				}
			}
			seen := make(map[string]struct{}, len(plan.Tiles))
			for _, tile := range plan.Tiles {
				if _, duplicate := seen[plan.canonicalRequestKey(tile)]; duplicate {
					t.Fatalf("durable plan contains duplicate static route %q", plan.canonicalRequestKey(tile))
				}
				seen[plan.canonicalRequestKey(tile)] = struct{}{}
			}
			// Every coordinate implied by the descriptor's complete scale list
			// has one resolvable static IIIF route, including a deduplicated edge.
			for _, declared := range raw {
				request := deepZoomTestRequest(plan, declared)
				resolved, err := plan.TileForIIIFRequest(request)
				if err != nil || plan.canonicalRequestKey(resolved) != plan.canonicalRequestKey(declared) {
					t.Fatalf("descriptor route %q/%q resolved to %+v, %v", plan.CanonicalRegion(declared), declared.CanonicalSize(), resolved, err)
				}
			}
			if test.collision != nil {
				winner, err := plan.TileForIIIFRequest(*test.collision)
				if err != nil || winner.ScaleFactor != test.wantWinningScale || winner.X != test.wantX || winner.Y != test.wantY {
					t.Fatalf("collision winner = %+v, %v; want scale=%d x=%d y=%d", winner, err, test.wantWinningScale, test.wantX, test.wantY)
				}
			}
		})
	}
}

func deepZoomTestRequest(plan DeepZoomPlan, tile DeepZoomTile) DeepZoomIIIFRequest {
	request := DeepZoomIIIFRequest{OutputWidth: tile.OutputWidth, OutputHeight: tile.OutputHeight}
	if plan.isFullRegion(tile) {
		request.Full = true
		return request
	}
	request.RegionX, request.RegionY = tile.RegionX, tile.RegionY
	request.RegionWidth, request.RegionHeight = tile.RegionWidth, tile.RegionHeight
	return request
}

func deepZoomDeclaredTiles(t *testing.T, plan DeepZoomPlan) []DeepZoomTile {
	t.Helper()
	tiles := make([]DeepZoomTile, 0, 16)
	for _, scale := range plan.ScaleFactors {
		levelWidth, widthOK := deepZoomCeilDiv(plan.Width, scale)
		levelHeight, heightOK := deepZoomCeilDiv(plan.Height, scale)
		columns, columnsOK := deepZoomCeilDiv(levelWidth, DeepZoomTileSize)
		rows, rowsOK := deepZoomCeilDiv(levelHeight, DeepZoomTileSize)
		if !widthOK || !heightOK || !columnsOK || !rowsOK {
			t.Fatal("invalid declared deep-zoom grid")
		}
		for y := 0; y < rows; y++ {
			for x := 0; x < columns; x++ {
				tile, valid := deepZoomTileForCoordinate(plan.Width, plan.Height, scale, x, y)
				if !valid {
					t.Fatal("invalid declared deep-zoom tile")
				}
				tiles = append(tiles, tile)
			}
		}
	}
	return tiles
}

func TestPlanDeepZoomRejectsOnlyExcessiveTileWork(t *testing.T) {
	t.Parallel()

	if _, err := PlanDeepZoom(1, 1); err != nil {
		t.Fatalf("one-pixel plan error = %v", err)
	}
	// 512*65 by 512*64 would require 4,160 full-resolution tiles alone.
	if _, err := PlanDeepZoom(512*65, 512*64); !errors.Is(err, ErrUnsupportedDeepZoom) {
		t.Fatalf("excessive plan error = %v, want ErrUnsupportedDeepZoom", err)
	}
}

func TestParseDeepZoomIIIFRequestIsCanonicalAndExact(t *testing.T) {
	t.Parallel()

	request, err := ParseDeepZoomIIIFRequest("512,0,512,513", "512,257")
	if err != nil || request.Full || request.RegionX != 512 || request.RegionHeight != 513 || request.OutputWidth != 512 || request.OutputHeight != 257 {
		t.Fatalf("ParseDeepZoomIIIFRequest() = %+v, %v", request, err)
	}
	full, err := ParseDeepZoomIIIFRequest("full", "512,512")
	if err != nil || !full.Full || full.OutputWidth != 512 || full.OutputHeight != 512 {
		t.Fatalf("ParseDeepZoomIIIFRequest(full) = %+v, %v", full, err)
	}
	fullMax, err := ParseDeepZoomIIIFRequest("full", "max")
	if err != nil || !fullMax.Full || !fullMax.Max || fullMax.OutputWidth != 0 || fullMax.OutputHeight != 0 {
		t.Fatalf("ParseDeepZoomIIIFRequest(full/max) = %+v, %v", fullMax, err)
	}
	for _, invalid := range [][2]string{
		{"0512,0,512,512", "512,512"},
		{"512,0,512", "512,512"},
		{"512,0,512,512", "512,"},
		{"512,0,-1,512", "512,512"},
		{"512,0,512,512", "!512,512"},
		{"512,0,512,512", "max"},
		{"full", "Max"},
		{"full", "max,"},
		{"full", "max?debug=1"},
		{"Full", "512,512"},
	} {
		if _, err := ParseDeepZoomIIIFRequest(invalid[0], invalid[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("ParseDeepZoomIIIFRequest(%q, %q) error = %v", invalid[0], invalid[1], err)
		}
	}
}

func TestPlanDeepZoomResolvesFullMaxOnlyForOneFullResolutionTile(t *testing.T) {
	t.Parallel()

	request, err := ParseDeepZoomIIIFRequest("full", "max")
	if err != nil {
		t.Fatal(err)
	}
	for _, dimensions := range [][2]int{{1, 1}, {512, 512}} {
		plan, err := PlanDeepZoom(dimensions[0], dimensions[1])
		if err != nil {
			t.Fatal(err)
		}
		tile, err := plan.TileForIIIFRequest(request)
		if err != nil || !plan.isFullRegion(tile) || tile.OutputWidth != dimensions[0] || tile.OutputHeight != dimensions[1] {
			t.Fatalf("TileForIIIFRequest(full/max, %dx%d) = %+v, %v", dimensions[0], dimensions[1], tile, err)
		}
	}

	plan, err := PlanDeepZoom(1025, 513)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.TileForIIIFRequest(request); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TileForIIIFRequest(full/max, 1025x513) error = %v, want ErrNotFound", err)
	}
}

func TestDeepZoomInfoDescriptorIncludesIIIFProtocol(t *testing.T) {
	t.Parallel()

	plan, err := PlanDeepZoom(513, 512)
	if err != nil {
		t.Fatal(err)
	}
	info, err := deepZoomInfoFromPyramid(deepZoomPyramidState{
		AssetID: "asset", RevisionID: "revision", TileCount: len(plan.Tiles), StoredTileCount: len(plan.Tiles),
		ReadyTileCount: 0, JobState: "queued",
	}, plan)
	if err != nil || info.Context != "http://iiif.io/api/image/3/context.json" ||
		info.Protocol != "http://iiif.io/api/image" || info.Type != "ImageService3" || info.Profile != "level0" {
		t.Fatalf("deepZoomInfoFromPyramid() = %+v, %v", info, err)
	}
}

func TestDeepZoomStates(t *testing.T) {
	t.Parallel()
	plan, err := PlanDeepZoom(1025, 512)
	if err != nil {
		t.Fatal(err)
	}
	all := len(plan.Tiles)
	for _, test := range []struct {
		job   string
		ready int
		want  string
	}{
		{"queued", 0, "queued"},
		{"running", 1, "processing"},
		// The last tile is there a moment before its job says that it is done.
		{"running", all, "processing"},
		{"waiting", all, "queued"},
		{"dead", all, "failed"},
		{"succeeded", all, "ready"},
		{"succeeded", 1, ""},
	} {
		info, err := deepZoomInfoFromPyramid(deepZoomPyramidState{
			TileCount: all, StoredTileCount: all, ReadyTileCount: test.ready, JobState: test.job,
		}, plan)
		if info.State != test.want || (err == nil) != (test.want != "") {
			t.Errorf("a %s job with %d of %d tiles is %q, %v, want %q", test.job, test.ready, all, info.State, err, test.want)
		}
	}
}

func TestPlanDeepZoomUsesFullForAOneTileImage(t *testing.T) {
	t.Parallel()

	plan, err := PlanDeepZoom(512, 512)
	if err != nil || len(plan.Tiles) != 1 || plan.CanonicalRegion(plan.Tiles[0]) != "full" || plan.Tiles[0].CanonicalSize() != "512,512" {
		t.Fatalf("PlanDeepZoom(one tile) = %+v, %v", plan, err)
	}
	request, err := ParseDeepZoomIIIFRequest("full", "512,512")
	if err != nil {
		t.Fatal(err)
	}
	tile, err := plan.TileForIIIFRequest(request)
	if err != nil || tile != plan.Tiles[0] {
		t.Fatalf("TileForIIIFRequest(full) = %+v, %v", tile, err)
	}
	if _, err := plan.TileForIIIFRequest(DeepZoomIIIFRequest{Full: true, OutputWidth: 512, OutputHeight: 511}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("TileForIIIFRequest(arbitrary full resize) error = %v, want ErrNotFound", err)
	}
}

// TileForIIIFRequest turns a strict descriptor request into the durable tile
// coordinate. An arbitrary IIIF resize or crop is not a precomputed tile.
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
