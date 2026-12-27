package media

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DeepZoomPyramidContract identifies the fixed, static IIIF3 tile layout.
	DeepZoomPyramidContract = "iiif3-jpeg-v1"
	// DeepZoomRenderContract identifies the fixed libvips rendering boundary.
	DeepZoomRenderContract = "libvips-v1"
	DeepZoomTileSize       = 512
	DeepZoomTileOverlap    = 0
	DeepZoomMaximumTiles   = 4096
	// DeepZoomMaximumPyramidOutputBytes is the closed aggregate private-tree
	// limit. It applies to info.json and every encoded IIIF tile together.
	DeepZoomMaximumPyramidOutputBytes int64 = 512 << 20

	deepZoomEstimatedJPEGBytesPerPixel int64 = 2
	deepZoomOutputMonitorInterval            = 25 * time.Millisecond
	deepZoomMaximumPyramidEntries            = 4*DeepZoomMaximumTiles + 2
)

var errDeepZoomOutputBudget = errors.New("deep-zoom pyramid output exceeds the closed budget")

// DeepZoomPlan is the closed server-side geometry for one normalized source.
// It has no caller-selected tile format, quality, overlap, or output shape.
type DeepZoomPlan struct {
	Contract       string
	RenderContract string
	Width          int
	Height         int
	TileSize       int
	Overlap        int
	ScaleFactors   []int
	TileCount      int
}

// DeepZoomTile describes one fixed JPEG tile without exposing a filesystem
// path. ScaleFactor is the IIIF scale factor relative to the normalized image.
type DeepZoomTile struct {
	ScaleFactor int
	X           int
	Y           int
	Width       int
	Height      int
}

// DeepZoomTransformer is deliberately a sibling of the ordinary derivative
// interfaces. Existing one-output and batch derivative behavior remains
// unchanged while a full static pyramid is built once from one shared source.
type DeepZoomTransformer interface {
	BeginDeepZoom(context.Context, DerivativeSource, DeepZoomPlan) (DeepZoomPyramid, error)
}

// DeepZoomPyramid exposes only its bounded, ordered inventory. OpenTile owns
// a single tile reader; closing it promptly removes the private encoded tile.
type DeepZoomPyramid interface {
	Plan() DeepZoomPlan
	Tiles() []DeepZoomTile
	EncoderVersion() string
	OpenTile(context.Context, DeepZoomTile) (io.ReadCloser, error)
	Close() error
}

type deepZoomCommandRunner interface {
	RunDeepZoom(context.Context, string, string, ...string) ([]byte, error)
}

// execDeepZoomCommandRunner deliberately starts the configured binary itself,
// with a fixed locale, private working directory, bounded output, and no shell.
// PATH is present only for a sealed launcher binary's own fixed helper lookup;
// the executable passed to exec is always an absolute configured path.
type execDeepZoomCommandRunner struct{}

func (execDeepZoomCommandRunner) RunDeepZoom(ctx context.Context, workingDirectory, commandPath string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, commandPath, args...)
	command.Dir = workingDirectory
	command.Env = nativeRuntimeEnvironment()
	output := newBoundedOutput(maxDoctorCommandOutput)
	command.Stdout = output
	command.Stderr = output
	err := command.Run()
	return output.Bytes(), err
}

// DeepZoomPlanForDimensions computes every fixed tile coordinate down through
// the first one-tile level. There is intentionally no independent long-edge
// cap: the only cardinality guard is the closed 4,096-tile inventory bound.
func DeepZoomPlanForDimensions(width, height int) (DeepZoomPlan, error) {
	if width < 1 || height < 1 {
		return DeepZoomPlan{}, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
	}
	plan := DeepZoomPlan{
		Contract: DeepZoomPyramidContract, RenderContract: DeepZoomRenderContract,
		Width: width, Height: height, TileSize: DeepZoomTileSize, Overlap: DeepZoomTileOverlap,
	}
	structuralTiles := 0
	for scale := 1; ; {
		columns, rows, err := deepZoomTileGrid(width, height, scale)
		if err != nil || columns < 1 || rows < 1 || columns > DeepZoomMaximumTiles || rows > DeepZoomMaximumTiles ||
			structuralTiles > DeepZoomMaximumTiles-columns*rows {
			return DeepZoomPlan{}, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan exceeds the tile inventory limit", false)
		}
		plan.ScaleFactors = append(plan.ScaleFactors, scale)
		structuralTiles += columns * rows
		if columns == 1 && rows == 1 {
			break
		}
		if scale > int(^uint(0)>>1)/2 {
			return DeepZoomPlan{}, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
		}
		scale *= 2
	}
	tiles, err := deepZoomPlanTiles(plan)
	if err != nil {
		return DeepZoomPlan{}, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
	}
	plan.TileCount = len(tiles)
	return plan, nil
}

// SupportsDeepZoomDimensions reports whether the fixed deep-zoom contract can
// serve dimensions within both its canonical IIIF tile inventory and closed
// aggregate private-output budget. It performs no source, tool, or filesystem
// access, so catalog admission can use it before a job is created.
func SupportsDeepZoomDimensions(width, height int) bool {
	plan, err := DeepZoomPlanForDimensions(width, height)
	if err != nil {
		return false
	}
	tiles, err := validateDeepZoomPlan(plan)
	return err == nil && validateDeepZoomPyramidOutputEstimate(tiles) == nil
}

func deepZoomTileGrid(width, height, scale int) (int, int, error) {
	if width < 1 || height < 1 || scale < 1 || scale&(scale-1) != 0 || scale > int(^uint(0)>>1)/DeepZoomTileSize {
		return 0, 0, fmt.Errorf("invalid deep-zoom grid")
	}
	span := scale * DeepZoomTileSize
	return ceilDivide(width, span), ceilDivide(height, span), nil
}

func ceilDivide(value, divisor int) int {
	return 1 + (value-1)/divisor
}

func validateDeepZoomPlan(plan DeepZoomPlan) ([]DeepZoomTile, error) {
	expected, err := DeepZoomPlanForDimensions(plan.Width, plan.Height)
	if err != nil || plan.Contract != expected.Contract || plan.RenderContract != expected.RenderContract ||
		plan.TileSize != expected.TileSize || plan.Overlap != expected.Overlap || plan.TileCount != expected.TileCount ||
		len(plan.ScaleFactors) != len(expected.ScaleFactors) {
		return nil, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
	}
	for index, scale := range expected.ScaleFactors {
		if plan.ScaleFactors[index] != scale {
			return nil, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
		}
	}
	tiles, tileErr := deepZoomPlanTiles(plan)
	if tileErr != nil {
		return nil, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
	}
	if len(tiles) != plan.TileCount || len(tiles) > DeepZoomMaximumTiles {
		return nil, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan is invalid", false)
	}
	return tiles, nil
}

// deepZoomPlanTiles drops duplicate canonical IIIF requests. dzsave uses the
// request path as its filename, so a thin remainder can otherwise map two
// scale levels to one physical file. Scale factors remain complete metadata;
// the first (lowest) scale owns each unique request deterministically.
func deepZoomPlanTiles(plan DeepZoomPlan) ([]DeepZoomTile, error) {
	tiles := make([]DeepZoomTile, 0, DeepZoomMaximumTiles)
	seenPaths := make(map[string]struct{}, DeepZoomMaximumTiles)
	for _, scale := range plan.ScaleFactors {
		columns, rows, gridErr := deepZoomTileGrid(plan.Width, plan.Height, scale)
		if gridErr != nil {
			return nil, fmt.Errorf("invalid deep-zoom plan")
		}
		for y := 0; y < rows; y++ {
			for x := 0; x < columns; x++ {
				width, height, dimensionsErr := deepZoomTileDimensions(plan, scale, x, y)
				if dimensionsErr != nil {
					return nil, dimensionsErr
				}
				tile := DeepZoomTile{ScaleFactor: scale, X: x, Y: y, Width: width, Height: height}
				canonicalPath, pathErr := iiif3TilePath(plan, tile)
				if pathErr != nil {
					return nil, pathErr
				}
				if _, duplicate := seenPaths[canonicalPath]; duplicate {
					continue
				}
				seenPaths[canonicalPath] = struct{}{}
				tiles = append(tiles, tile)
			}
		}
	}
	if len(tiles) > DeepZoomMaximumTiles {
		return nil, fmt.Errorf("deep-zoom plan exceeds tile limit")
	}
	return tiles, nil
}

func deepZoomTileDimensions(plan DeepZoomPlan, scale, x, y int) (int, int, error) {
	columns, rows, err := deepZoomTileGrid(plan.Width, plan.Height, scale)
	if err != nil || x < 0 || y < 0 || x >= columns || y >= rows {
		return 0, 0, fmt.Errorf("deep-zoom tile is outside plan")
	}
	span := scale * plan.TileSize
	sourceX, sourceY := x*span, y*span
	sourceWidth := min(span, plan.Width-sourceX)
	sourceHeight := min(span, plan.Height-sourceY)
	return ceilDivide(sourceWidth, scale), ceilDivide(sourceHeight, scale), nil
}

func deepZoomTileIdentity(tile DeepZoomTile) string {
	return "s" + strconv.Itoa(tile.ScaleFactor) + "/" + strconv.Itoa(tile.X) + "/" + strconv.Itoa(tile.Y)
}

func iiif3TilePath(plan DeepZoomPlan, tile DeepZoomTile) (string, error) {
	width, height, err := deepZoomTileDimensions(plan, tile.ScaleFactor, tile.X, tile.Y)
	if err != nil || tile.Width != width || tile.Height != height {
		return "", fmt.Errorf("invalid deep-zoom tile")
	}
	span := tile.ScaleFactor * plan.TileSize
	sourceX, sourceY := tile.X*span, tile.Y*span
	sourceWidth := min(span, plan.Width-sourceX)
	sourceHeight := min(span, plan.Height-sourceY)
	region := strconv.Itoa(sourceX) + "," + strconv.Itoa(sourceY) + "," + strconv.Itoa(sourceWidth) + "," + strconv.Itoa(sourceHeight)
	if sourceX == 0 && sourceY == 0 && sourceWidth == plan.Width && sourceHeight == plan.Height {
		region = "full"
	}
	return path.Join(
		region, strconv.Itoa(width)+","+strconv.Itoa(height), "0", "default.jpg",
	), nil
}

// BeginDeepZoom verifies/copies the original once, normalizes orientation and
// colour once, then asks libvips to produce one complete private IIIF3 tree.
func (transformer *VIPSDerivativeTransformer) BeginDeepZoom(ctx context.Context, source DerivativeSource, plan DeepZoomPlan) (DeepZoomPyramid, error) {
	if err := validateDerivativeSource(source, transformer.options.MaximumSourceBytes); err != nil {
		return nil, err
	}
	if source.Width != plan.Width || source.Height != plan.Height {
		return nil, deepZoomFailure("media.deep_zoom_plan", "media deep-zoom plan does not match the source", false)
	}
	tiles, err := validateDeepZoomPlan(plan)
	if err != nil {
		return nil, err
	}
	if err := validateDeepZoomPyramidOutputEstimate(tiles); err != nil {
		return nil, deepZoomFailure("media.deep_zoom_output", "media deep-zoom pyramid exceeds the output budget", false)
	}
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return nil, deepZoomFailure("media.deep_zoom_cancelled", "media deep-zoom rendering was cancelled", true)
		}
		return nil, ctx.Err()
	}
	if transformer.deepZoomRunner == nil || !isQualifiedDeepZoomCommand(transformer.options.VIPSCommand) {
		return nil, deepZoomFailure("media.deep_zoom_tool", "media deep-zoom tool is unavailable", true)
	}
	descriptor, _ := sourceDescriptor(source.Format)
	directory, err := os.MkdirTemp(transformer.options.TemporaryRoot, "carlina-deep-zoom-")
	if err != nil {
		return nil, deepZoomFailure("media.temporary_storage", "media deep-zoom temporary storage is unavailable", true)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(directory)
		}
	}()
	if err := os.Chmod(directory, 0o700); err != nil {
		return nil, deepZoomFailure("media.temporary_storage", "media deep-zoom temporary storage is unavailable", true)
	}
	inputPath := stagedSourcePath(directory, descriptor)
	if err := copyVerifiedSource(ctx, inputPath, InspectionSource{
		Reader: source.Reader, Bytes: source.Bytes, SHA256: source.SHA256, Format: source.Format,
	}, transformer.options.MaximumSourceBytes); err != nil {
		return nil, err
	}
	versionOutput, err := transformer.deepZoomRunner.RunDeepZoom(ctx, directory, transformer.options.VIPSCommand, "--version")
	if err != nil {
		return nil, classifyDeepZoomCommandFailure(ctx, err)
	}
	encoderVersion, err := normalizeEncoderVersion(string(versionOutput))
	if err != nil {
		return nil, deepZoomFailure("media.deep_zoom_tool", "media deep-zoom tool reported an invalid version", true)
	}
	orientedPath := filepath.Join(directory, "oriented.v")
	if _, err := transformer.deepZoomRunner.RunDeepZoom(ctx, directory, transformer.options.VIPSCommand,
		"autorot", sourceLoadSpec(inputPath, descriptor.Raw), orientedPath); err != nil {
		return nil, classifyDeepZoomCommandFailure(ctx, err)
	}
	profilePath := filepath.Join(directory, "srgb.icc")
	if err := writePrivateFile(profilePath, transformer.profile); err != nil {
		return nil, deepZoomFailure("media.temporary_storage", "media deep-zoom temporary storage is unavailable", true)
	}
	// A thumbnail at full size converts from the embedded profile, as the
	// previews do. A plain colourspace conversion ignores it, and photos from
	// phones with a wide gamut turn pale when zoomed.
	normalizedPath := filepath.Join(directory, "normalized-srgb.v")
	if _, err := transformer.deepZoomRunner.RunDeepZoom(ctx, directory, transformer.options.VIPSCommand,
		"thumbnail", orientedPath, normalizedPath, strconv.Itoa(plan.Width), "--height", strconv.Itoa(plan.Height),
		"--size", "down", "--output-profile", profilePath); err != nil {
		return nil, classifyDeepZoomCommandFailure(ctx, err)
	}
	pyramidDirectory := filepath.Join(directory, "pyramid")
	dzContext, cancelDZSave := context.WithCancel(ctx)
	monitor := startDeepZoomOutputMonitor(pyramidDirectory, DeepZoomMaximumPyramidOutputBytes, cancelDZSave)
	_, dzErr := transformer.deepZoomRunner.RunDeepZoom(dzContext, directory, transformer.options.VIPSCommand,
		"dzsave", normalizedPath, pyramidDirectory,
		"--layout", "iiif3", "--tile-size", strconv.Itoa(DeepZoomTileSize),
		"--overlap", strconv.Itoa(DeepZoomTileOverlap), "--depth", "onetile",
		"--suffix", ".jpg[Q=88,strip]")
	outputExceeded := monitor.Stop()
	cancelDZSave()
	if outputExceeded {
		return nil, deepZoomFailure("media.deep_zoom_output", "media deep-zoom pyramid exceeds the output budget", false)
	}
	if dzErr != nil {
		return nil, classifyDeepZoomCommandFailure(ctx, dzErr)
	}
	files, err := validateDeepZoomPyramidTree(pyramidDirectory, plan, tiles, transformer.options.MaximumOutputBytes, DeepZoomMaximumPyramidOutputBytes)
	if err != nil {
		if errors.Is(err, errDeepZoomOutputBudget) {
			return nil, deepZoomFailure("media.deep_zoom_output", "media deep-zoom pyramid exceeds the output budget", false)
		}
		return nil, deepZoomFailure("media.deep_zoom_output", "media deep-zoom pyramid output is invalid", false)
	}
	cleanup = false
	return &vipsDeepZoomPyramid{
		plan: plan, tiles: tiles, files: files, directory: directory, pyramidDirectory: pyramidDirectory,
		encoderVersion: encoderVersion, open: make(map[string]*deepZoomTileReader),
	}, nil
}

func validateDeepZoomPyramidOutputEstimate(tiles []DeepZoomTile) error {
	maximumPixels := DeepZoomMaximumPyramidOutputBytes / deepZoomEstimatedJPEGBytesPerPixel
	var pixels int64
	for _, tile := range tiles {
		width, height := int64(tile.Width), int64(tile.Height)
		if width < 1 || height < 1 || width > int64(^uint64(0)>>1)/height || width*height > maximumPixels-pixels {
			return errDeepZoomOutputBudget
		}
		pixels += width * height
	}
	return nil
}

type deepZoomOutputMonitor struct {
	stop     chan struct{}
	done     chan struct{}
	exceeded atomic.Bool
}

func startDeepZoomOutputMonitor(root string, maximumBytes int64, cancel context.CancelFunc) *deepZoomOutputMonitor {
	monitor := &deepZoomOutputMonitor{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(monitor.done)
		ticker := time.NewTicker(deepZoomOutputMonitorInterval)
		defer ticker.Stop()
		for {
			if _, err := deepZoomPyramidTreeBytes(root, maximumBytes); err != nil {
				monitor.exceeded.Store(true)
				cancel()
				return
			}
			select {
			case <-monitor.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return monitor
}

func (monitor *deepZoomOutputMonitor) Stop() bool {
	close(monitor.stop)
	<-monitor.done
	return monitor.exceeded.Load()
}

func isQualifiedDeepZoomCommand(command string) bool {
	command = strings.TrimSpace(command)
	return filepath.IsAbs(command) && filepath.Clean(command) == command
}

type vipsDeepZoomPyramid struct {
	plan             DeepZoomPlan
	tiles            []DeepZoomTile
	files            map[string]string
	directory        string
	pyramidDirectory string
	encoderVersion   string

	mu     sync.Mutex
	closed bool
	open   map[string]*deepZoomTileReader
}

func (pyramid *vipsDeepZoomPyramid) Plan() DeepZoomPlan {
	plan := pyramid.plan
	plan.ScaleFactors = append([]int(nil), plan.ScaleFactors...)
	return plan
}

func (pyramid *vipsDeepZoomPyramid) Tiles() []DeepZoomTile {
	return append([]DeepZoomTile(nil), pyramid.tiles...)
}

func (pyramid *vipsDeepZoomPyramid) EncoderVersion() string { return pyramid.encoderVersion }

func (pyramid *vipsDeepZoomPyramid) OpenTile(ctx context.Context, tile DeepZoomTile) (io.ReadCloser, error) {
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return nil, deepZoomFailure("media.deep_zoom_cancelled", "media deep-zoom rendering was cancelled", true)
		}
		return nil, ctx.Err()
	}
	identity := deepZoomTileIdentity(tile)
	pyramid.mu.Lock()
	if pyramid.closed || pyramid.open == nil {
		pyramid.mu.Unlock()
		return nil, deepZoomFailure("media.deep_zoom_state", "media deep-zoom pyramid is unavailable", false)
	}
	relative, exists := pyramid.files[identity]
	if !exists {
		pyramid.mu.Unlock()
		return nil, deepZoomFailure("media.deep_zoom_tile", "media deep-zoom tile is invalid", false)
	}
	if _, exists := pyramid.open[identity]; exists {
		pyramid.mu.Unlock()
		return nil, deepZoomFailure("media.deep_zoom_state", "media deep-zoom tile is already open", false)
	}
	file, err := os.Open(filepath.Join(pyramid.pyramidDirectory, filepath.FromSlash(relative)))
	if err != nil {
		pyramid.mu.Unlock()
		return nil, deepZoomFailure("media.temporary_storage", "media deep-zoom tile is unavailable", true)
	}
	reader := &deepZoomTileReader{File: file, pyramid: pyramid, identity: identity, path: filepath.Join(pyramid.pyramidDirectory, filepath.FromSlash(relative))}
	pyramid.open[identity] = reader
	pyramid.mu.Unlock()
	return reader, nil
}

func (pyramid *vipsDeepZoomPyramid) Close() error {
	pyramid.mu.Lock()
	if pyramid.closed {
		pyramid.mu.Unlock()
		return nil
	}
	pyramid.closed = true
	readers := make([]*deepZoomTileReader, 0, len(pyramid.open))
	for _, reader := range pyramid.open {
		readers = append(readers, reader)
	}
	pyramid.open = nil
	directory := pyramid.directory
	pyramid.mu.Unlock()
	var firstErr error
	for _, reader := range readers {
		if err := reader.closeFile(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := os.RemoveAll(directory); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr != nil {
		return deepZoomFailure("media.temporary_storage", "media deep-zoom temporary cleanup failed", true)
	}
	return nil
}

type deepZoomTileReader struct {
	*os.File
	pyramid  *vipsDeepZoomPyramid
	identity string
	path     string

	mu     sync.Mutex
	closed bool
}

func (reader *deepZoomTileReader) Close() error {
	reader.mu.Lock()
	if reader.closed {
		reader.mu.Unlock()
		return nil
	}
	reader.closed = true
	err := reader.closeAndRemoveLocked()
	reader.mu.Unlock()
	reader.pyramid.mu.Lock()
	if reader.pyramid.open != nil {
		delete(reader.pyramid.open, reader.identity)
	}
	reader.pyramid.mu.Unlock()
	if err != nil {
		return deepZoomFailure("media.temporary_storage", "media deep-zoom tile cleanup failed", true)
	}
	return nil
}

func (reader *deepZoomTileReader) closeFile() error {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if reader.closed {
		return nil
	}
	reader.closed = true
	return reader.closeAndRemoveLocked()
}

func (reader *deepZoomTileReader) closeAndRemoveLocked() error {
	closeErr := reader.File.Close()
	removeErr := os.Remove(reader.path)
	if closeErr != nil {
		return closeErr
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}
	return nil
}

type deepZoomInfo struct {
	Type     string `json:"type"`
	Protocol string `json:"protocol"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Tiles    []struct {
		Width        int   `json:"width"`
		ScaleFactors []int `json:"scaleFactors"`
	} `json:"tiles"`
}

func validateDeepZoomPyramidTree(root string, plan DeepZoomPlan, tiles []DeepZoomTile, maximumTileBytes, maximumPyramidBytes int64) (map[string]string, error) {
	if maximumTileBytes < 1 || maximumPyramidBytes < 1 {
		return nil, fmt.Errorf("invalid tile limit")
	}
	if _, err := deepZoomPyramidTreeBytes(root, maximumPyramidBytes); err != nil {
		return nil, err
	}
	infoPath := filepath.Join(root, "info.json")
	infoStat, statErr := os.Lstat(infoPath)
	if statErr != nil || !infoStat.Mode().IsRegular() || infoStat.Size() < 1 || infoStat.Size() > 1<<20 {
		return nil, fmt.Errorf("invalid deep-zoom info")
	}
	infoFile, err := os.Open(infoPath)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(io.LimitReader(infoFile, 1<<20))
	var info deepZoomInfo
	decodeErr := decoder.Decode(&info)
	if decodeErr == nil {
		var trailing any
		trailingErr := decoder.Decode(&trailing)
		if !errors.Is(trailingErr, io.EOF) {
			decodeErr = fmt.Errorf("trailing deep-zoom info data")
		}
	}
	closeErr := infoFile.Close()
	if decodeErr != nil || closeErr != nil || !validDeepZoomInfo(info, plan) {
		return nil, fmt.Errorf("invalid deep-zoom info")
	}
	expected := make(map[string]string, len(tiles))
	allowedDirectories := map[string]struct{}{".": {}}
	for _, tile := range tiles {
		relative, pathErr := iiif3TilePath(plan, tile)
		if pathErr != nil {
			return nil, pathErr
		}
		expected[relative] = deepZoomTileIdentity(tile)
		current := path.Dir(relative)
		for current != "." {
			allowedDirectories[current] = struct{}{}
			current = path.Dir(current)
		}
	}
	indexedTiles := tilesByIdentity(tiles)
	found := make(map[string]string, len(expected))
	err = filepath.WalkDir(root, func(entryPath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, relativeErr := filepath.Rel(root, entryPath)
		if relativeErr != nil {
			return relativeErr
		}
		if relative == "." {
			return nil
		}
		relative = filepath.ToSlash(relative)
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symbolic link in deep-zoom tree")
		}
		if entry.IsDir() {
			if _, allowed := allowedDirectories[relative]; !allowed {
				return fmt.Errorf("unexpected deep-zoom directory")
			}
			return nil
		}
		if relative == "info.json" {
			return nil
		}
		identity, expectedFile := expected[relative]
		if !expectedFile || !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected deep-zoom output")
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.Size() < 1 || info.Size() > maximumTileBytes {
			return fmt.Errorf("invalid deep-zoom tile")
		}
		if jpegErr := validateDeepZoomJPEG(entryPath, indexedTiles[identity]); jpegErr != nil {
			return jpegErr
		}
		found[identity] = relative
		return nil
	})
	if err != nil || len(found) != len(expected) {
		return nil, fmt.Errorf("incomplete deep-zoom output")
	}
	for _, tile := range tiles {
		identity := deepZoomTileIdentity(tile)
		if _, exists := found[identity]; !exists {
			return nil, fmt.Errorf("missing deep-zoom tile")
		}
	}
	return found, nil
}

// deepZoomPyramidTreeBytes is shared by the active dzsave monitor and final
// validation. It never follows links, refuses a tree with more entries than
// the closed maximum inventory can describe, and stops before summing beyond
// the aggregate budget.
func deepZoomPyramidTreeBytes(root string, maximumBytes int64) (int64, error) {
	if maximumBytes < 1 {
		return 0, errDeepZoomOutputBudget
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	var bytes int64
	entries := 0
	err := filepath.WalkDir(root, func(_ string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		entries++
		if entries > deepZoomMaximumPyramidEntries || entry.Type()&os.ModeSymlink != 0 {
			return errDeepZoomOutputBudget
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return errDeepZoomOutputBudget
		}
		info, err := entry.Info()
		if err != nil || info.Size() > maximumBytes-bytes {
			return errDeepZoomOutputBudget
		}
		bytes += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return bytes, nil
}

func validDeepZoomInfo(info deepZoomInfo, plan DeepZoomPlan) bool {
	if info.Type != "ImageService3" || info.Protocol != "http://iiif.io/api/image" || info.Width != plan.Width || info.Height != plan.Height || len(info.Tiles) != 1 ||
		info.Tiles[0].Width != plan.TileSize || len(info.Tiles[0].ScaleFactors) != len(plan.ScaleFactors) {
		return false
	}
	for index, scale := range plan.ScaleFactors {
		if info.Tiles[0].ScaleFactors[index] != scale {
			return false
		}
	}
	return true
}

func tilesByIdentity(tiles []DeepZoomTile) map[string]DeepZoomTile {
	indexed := make(map[string]DeepZoomTile, len(tiles))
	for _, tile := range tiles {
		indexed[deepZoomTileIdentity(tile)] = tile
	}
	return indexed
}

func validateDeepZoomJPEG(path string, tile DeepZoomTile) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	markerErr := validateDeepZoomJPEGMarkers(file)
	if markerErr == nil {
		_, seekErr := file.Seek(0, io.SeekStart)
		if seekErr != nil {
			markerErr = seekErr
		}
	}
	var decodedWidth, decodedHeight int
	if markerErr == nil {
		decoded, decodeErr := jpeg.Decode(file)
		if decodeErr != nil {
			markerErr = decodeErr
		} else {
			decodedWidth, decodedHeight = decoded.Bounds().Dx(), decoded.Bounds().Dy()
		}
	}
	closeErr := file.Close()
	if markerErr != nil || closeErr != nil || decodedWidth != tile.Width || decodedHeight != tile.Height {
		return fmt.Errorf("invalid deep-zoom JPEG")
	}
	return nil
}

func validateDeepZoomJPEGMarkers(reader io.Reader) error {
	var start [2]byte
	if _, err := io.ReadFull(reader, start[:]); err != nil || start != [2]byte{0xff, 0xd8} {
		return fmt.Errorf("invalid JPEG start")
	}
	for {
		marker, err := nextJPEGMarker(reader)
		if err != nil {
			return err
		}
		if marker == 0xda || marker == 0xd9 {
			return nil
		}
		if marker == 0x01 || marker >= 0xd0 && marker <= 0xd7 {
			continue
		}
		var lengthBytes [2]byte
		if _, err := io.ReadFull(reader, lengthBytes[:]); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(lengthBytes[:]))
		if length < 2 {
			return fmt.Errorf("invalid JPEG marker length")
		}
		if marker == 0xfe || marker >= 0xe1 && marker <= 0xef && marker != 0xee {
			return fmt.Errorf("JPEG metadata marker is not allowed")
		}
		if _, err := io.CopyN(io.Discard, reader, int64(length-2)); err != nil {
			return err
		}
	}
}

func nextJPEGMarker(reader io.Reader) (byte, error) {
	var value [1]byte
	for {
		if _, err := io.ReadFull(reader, value[:]); err != nil {
			return 0, err
		}
		if value[0] != 0xff {
			continue
		}
		for value[0] == 0xff {
			if _, err := io.ReadFull(reader, value[:]); err != nil {
				return 0, err
			}
		}
		if value[0] != 0x00 {
			return value[0], nil
		}
	}
}

func classifyDeepZoomCommandFailure(ctx context.Context, err error) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	var executableError *exec.Error
	if errors.As(err, &executableError) {
		return deepZoomFailure("media.deep_zoom_tool", "media deep-zoom tool is unavailable", true)
	}
	return deepZoomFailure("media.deep_zoom_render", "media deep-zoom pyramid could not be rendered", true)
}

func deepZoomFailure(code, message string, retryable bool) error {
	return &DerivativeError{Code: code, Message: message, Retryable: retryable}
}

var _ DeepZoomTransformer = (*VIPSDerivativeTransformer)(nil)
