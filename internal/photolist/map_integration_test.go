//go:build integration

package photolist_test

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func mapOf(t *testing.T, pool *pgxpool.Pool, userID, within, box string, zoom int) photolist.Map {
	t.Helper()
	area, err := photolist.ParseBox(box)
	if err != nil {
		t.Fatal(err)
	}
	found, err := photolist.New(pool).Map(t.Context(), userID, selection(t, within), area, zoom)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The box of a group leads to its photos, for everybody and at every zoom.
func TestTheMapHasEveryPhotoOnce(t *testing.T) {
	library := testlibrary.New(t, 3000)
	exact, rounded := testlibrary.ID("person", 2), testlibrary.ID("person", 4)
	testsupport.Exec(t, library.Pool, `UPDATE carlina.library_memberships SET location_precision = 'coarse' WHERE user_id = $1::uuid`, rounded)
	for _, userID := range []string{exact, rounded} {
		located := len(walk(t, library.Pool, userID, photolist.Query{Selection: selection(t, `{"located":true}`), Limit: 200}))
		if located == 0 {
			t.Fatal("the library has no example")
		}
		for _, zoom := range []int{0, 4, 7, 11, 20} {
			found := mapOf(t, library.Pool, userID, "", "", zoom)
			if found.Photos != located || len(found.Groups) > 500 || zoom > 4 && len(found.Groups) < 10 {
				t.Errorf("zoom %d: %d photos in %d groups, want %d", zoom, found.Photos, len(found.Groups), located)
			}
			cells := map[string]bool{}
			for index, group := range found.Groups {
				if index > 0 && group.Photos > found.Groups[index-1].Photos {
					t.Errorf("zoom %d: group %d is larger than the one before", zoom, index)
				}
				cell := func(longitude, latitude float64) string {
					world := 512 * math.Pow(2, float64(zoom))
					x := (longitude + 180) / 360 * world
					y := (1 - math.Log(math.Tan(math.Pi/4+latitude*math.Pi/360))/math.Pi) / 2 * world
					return fmt.Sprint(math.Floor(x/80), math.Floor(y/80))
				}
				box := group.Box
				name := cell(box[0], box[1])
				if cells[name] || cell(box[2], box[3]) != name || cell(group.Longitude, group.Latitude) != name {
					t.Errorf("zoom %d: %+v is not one cell of its own", zoom, group)
				}
				cells[name] = true
				if index%40 != 0 {
					continue
				}
				photos := walk(t, library.Pool, userID, photolist.Query{
					Selection: selection(t, fmt.Sprintf(`{"place":{"west":%v,"south":%v,"east":%v,"north":%v}}`, box[0], box[1], box[2], box[3])), Limit: 200,
				})
				if len(photos) != group.Photos || photos[0].ID != group.Photo.ID && *photos[0].Taken != *group.Photo.Taken {
					t.Errorf("zoom %d: %+v leads to %d photos", zoom, group, len(photos))
				}
			}
		}
	}
}

func TestTheGroupsStayWhileTheMapMoves(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	var ids []string
	for index, point := range [][2]float64{{18.80, 54.60}, {18.81, 54.61}, {18.65, 54.35}, {-179.9, 10}, {179.9, 10}, {0, 89.9}} {
		photo := gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(index, ".jpg")})
		testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = make_timestamp(2024 - $2::integer, 7, 1, 12, 0, 0) WHERE revision_id = $1::uuid`, photo.RevisionID, index)
		testsupport.Relist(t, pool, photo.AssetID)
		locate(t, pool, photo, point[0], point[1])
		ids = append(ids, photo.AssetID)
	}
	gallery.AddPhoto(t, testsupport.Original{Name: "nowhere.jpg"})

	first := mapOf(t, pool, gallery.UserID, "", "", 9)
	if first.Photos != 6 || len(first.Groups) != 5 {
		t.Fatalf("%+v", first)
	}
	hel := first.Groups[0]
	if hel.Photos != 2 || hel.Photo.ID != ids[0] || hel.Box != [4]float64{18.80, 54.60, 18.81, 54.61} ||
		math.Abs(hel.Latitude-54.605) > 1e-9 || math.Abs(hel.Longitude-18.805) > 1e-9 {
		t.Errorf("Hel is %+v", hel)
	}
	for _, box := range []string{"18.7,54,19,55", "18.80,54.60,18.81,54.61", "10,-90,18.9,90", "18.805,54,19,55", "18,54.605,19,55", "18.805,54.605,18.9,54.7"} {
		if moved := mapOf(t, pool, gallery.UserID, "", box, 9); !slices.ContainsFunc(moved.Groups, func(group photolist.Group) bool { return reflect.DeepEqual(group, hel) }) {
			t.Errorf("in %s Hel is %+v", box, moved)
		}
	}
	for _, test := range []struct {
		box, within string
		photos      int
	}{
		{"179,0,-179,20", "", 2}, // across the date line
		{"-179,0,179,20", "", 0},
		{"", `{"name":"2"}`, 1},
		{"18.805,54,19,55", "", 1},
	} {
		if found := mapOf(t, pool, gallery.UserID, test.within, test.box, 5); found.Photos != test.photos {
			t.Errorf("%s %s: %+v", test.box, test.within, found)
		}
	}
	// Round the world and nearly back, through one group at both ends.
	round := mapOf(t, pool, gallery.UserID, "", "18.805,-90,18.79,90", 0)
	if whole := mapOf(t, pool, gallery.UserID, "", "", 0); round.Photos != 5 || !reflect.DeepEqual(round.Groups, whole.Groups) {
		t.Errorf("round the world %+v, want the groups of %+v", round, whole)
	}
	for _, box := range []string{"1,2,3", "1,2,3,4,5", "a,2,3,4", "NaN,2,3,4", "-181,2,3,4", "1,4,3,2", "1,2,3,91", " "} {
		if _, err := photolist.ParseBox(box); err == nil {
			t.Errorf("%q is a box", box)
		}
	}
	for _, zoom := range []int{-1, 21} {
		if _, err := photolist.New(pool).Map(t.Context(), gallery.UserID, photolist.Selection{}, photolist.Box{}, zoom); err == nil {
			t.Errorf("there is a zoom %d", zoom)
		}
	}
}

// Whoever may only know the area of a photo sees the middle of that on the map.
func TestTheMapDoesNotShowTheHouse(t *testing.T) {
	pool, gallery := openGallery(t)
	addPlaces(t, pool)
	locate(t, pool, gallery.AddPhoto(t, testsupport.Original{}), 18.8001, 54.6001)
	for _, test := range []struct {
		person, photo   string
		house, anywhere bool
	}{
		{"exact", "exact", true, true},
		{"coarse", "exact", false, true},
		{"exact", "coarse", false, true},
		{"hidden", "exact", false, false},
		{"exact", "hidden", false, false},
	} {
		testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET location_precision = $1`, test.person)
		testsupport.Exec(t, pool, `UPDATE carlina.asset_locations SET release_policy = $1`, test.photo)
		if near := mapOf(t, pool, gallery.UserID, "", "18.8,54.6,18.8002,54.6002", 20); (near.Photos == 1) != test.house {
			t.Errorf("person %s, photo %s: at the house are %+v", test.person, test.photo, near)
		}
		world := mapOf(t, pool, gallery.UserID, "", "", 20)
		if (world.Photos == 1) != test.anywhere || (len(world.Groups) == 1) != test.anywhere {
			t.Errorf("person %s, photo %s: in the world are %+v", test.person, test.photo, world)
		}
		for _, group := range world.Groups {
			if house := [4]float64{18.8001, 54.6001, 18.8001, 54.6001}; (group.Box == house) != test.house || (group.Longitude == house[0]) != test.house {
				t.Errorf("person %s, photo %s: %+v", test.person, test.photo, group)
			}
		}
	}
}
