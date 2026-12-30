package photolist

import (
	"math/rand/v2"
	"testing"
)

func TestWholeCellsHaveAllOfTheBox(t *testing.T) {
	boxes := []Box{{West: 0, South: 55, East: 1, North: 55.77657301866769}, {West: 170, South: -90, East: -170, North: 90}}
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // The same boxes each time.
	for range 10_000 {
		south, north := random.Float64()*180-90, random.Float64()*180-90
		boxes = append(boxes, Box{West: random.Float64()*360 - 180, South: min(south, north), East: random.Float64()*360 - 180, North: max(south, north)})
	}
	for _, box := range boxes {
		for zoom := range maximumZoom + 1 {
			whole := box.wholeCells(cellsOfWorld * float64(int(1)<<zoom))
			world := whole.West == -180 && whole.East == 180
			if whole.South > box.South || whole.North < box.North || !world && (whole.West > box.West || whole.East < box.East) || !whole.valid() {
				t.Fatalf("zoom %d: the cells of %+v are %+v", zoom, box, whole)
			}
		}
	}
}
