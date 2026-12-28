//go:build integration

package placenames

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func open(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestNearestPlace(t *testing.T) {
	pool := open(t)
	if err := Fill(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		position            string
		latitude, longitude float64
		want                string
	}{
		// Cities, in the middle and further out.
		{"Warsaw, Palace of Culture", 52.2319, 21.0067, "Warszawa"},
		{"Warsaw, zoo", 52.2577, 21.0225, "Warszawa"},
		{"Warsaw, Wilanów palace", 52.1651, 21.0905, "Warszawa"},
		{"Warsaw, last underground station in the south", 52.1313, 21.0657, "Warszawa"},
		{"Kraków, Nowa Huta", 50.0720, 20.0377, "Kraków"},
		{"Berlin, Brandenburg Gate", 52.5163, 13.3777, "Berlin"},
		{"Potsdam, Sanssouci", 52.4042, 13.0385, "Potsdam"},
		{"Paris, Eiffel Tower", 48.8584, 2.2945, "Paris"},
		{"London, Trafalgar Square", 51.5080, -0.1281, "London"},
		{"London, Greenwich observatory", 51.4769, -0.0005, "London"},
		{"Munich, Marienplatz", 48.1374, 11.5755, "München"},
		{"Rome, Colosseum", 41.8902, 12.4922, "Roma"},
		{"Istanbul, Kadıköy", 40.9903, 29.0275, "İstanbul"},
		{"Kyoto, Fushimi Inari", 34.9671, 135.7727, "Kyoto"},
		{"Tokyo, Asakusa", 35.7148, 139.7967, "Tokyo"},
		{"Beijing, Forbidden City", 39.9163, 116.3972, "Beijing"},
		{"Hong Kong, Central", 22.2819, 114.1583, "Hong Kong"},
		{"Sydney, Bondi", -33.8908, 151.2743, "Sydney"},
		{"Cape Town, Waterfront", -33.9036, 18.4205, "Cape Town"},
		{"Rio de Janeiro, Copacabana", -22.9711, -43.1822, "Rio de Janeiro"},
		{"New York, Times Square", 40.7580, -73.9855, "New York City"},
		{"San Francisco, Union Square", 37.7880, -122.4075, "San Francisco"},
		// Towns and villages near them.
		{"Ząbki, 9 km from the middle of Warsaw", 52.2928, 21.1050, "Ząbki"},
		{"Łomianki, 14 km from it", 52.3340, 20.8860, "Łomianki"},
		{"Konstancin, 17 km from it", 52.0936, 21.1177, "Konstancin-Jeziorna"},
		{"Wieliczka, salt mine", 49.9833, 20.0546, "Wieliczka"},
		{"Sopot, pier", 54.4475, 18.5725, "Sopot"},
		{"Montrouge, 4 km from the middle of Paris", 48.8172, 2.3190, "Montrouge"},
		{"Versailles, palace", 48.8049, 2.1204, "Versailles"},
		{"Windsor, castle", 51.4839, -0.6044, "Windsor"},
		{"Giza, pyramids", 29.9792, 31.1342, "Giza"},
		// Mountains.
		{"Morskie Oko", 49.2010, 20.0710, "Zakopane"},
		{"Matterhorn", 45.9763, 7.6586, "Breuil-Cervinia"},
		{"Mont Blanc", 45.8326, 6.8652, "Les Houches"},
		{"Neuschwanstein", 47.5576, 10.7498, "Hohenschwangau"},
		{"Machu Picchu", -13.1631, -72.5450, "Machupicchu"},
		// Islands and coasts.
		{"Hel, harbour", 54.6030, 18.8010, "Hel"},
		{"Venice, San Marco", 45.4341, 12.3388, "Venezia"},
		{"Burano", 45.4854, 12.4167, "Burano"},
		{"Santorini, Oia", 36.4618, 25.3753, "Oía"},
		{"Cabo da Roca", 38.7804, -9.4989, "Azoia"},
		{"Chatham Islands", -43.9535, -176.5597, "Waitangi"},
		{"Ushuaia", -54.8019, -68.3030, "Ushuaia"},
		{"Longyearbyen", 78.2232, 15.6267, "Longyearbyen"},
		// Borders.
		{"Görlitz", 51.1526, 14.9900, "Görlitz"},
		{"Zgorzelec, on the other bank", 51.1500, 15.0080, "Zgorzelec"},
		{"Detroit", 42.3314, -83.0458, "Detroit"},
		{"Vatican", 41.9022, 12.4539, "Vatican City"},
		{"Monaco", 43.7392, 7.4274, "Monaco"},
		// Too far from everything.
		{"Yellowstone, Old Faithful", 44.4605, -110.8281, ""},
		{"Sahara", 23.5, 10, ""},
		{"middle of the Baltic Sea", 56, 18.5, ""},
		{"middle of the Atlantic", 35, -40, ""},
		{"no position in the camera", 0, 0, ""},
		{"sea near 180°", 71, 179.99, ""},
		{"South Pole", -90, 0, ""},
		{"North Pole", 90, 0, ""},
	} {
		var got string
		if err := pool.QueryRow(t.Context(), `
			SELECT COALESCE((SELECT name FROM carlina.places WHERE place_id = `+PhotoPlaceSQL+`), '')
			FROM (SELECT ST_SetSRID(ST_MakePoint($1, $2), 4326) AS point, 'exact' AS release_policy) AS location`,
			test.longitude, test.latitude).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != test.want {
			t.Errorf("%s: %q, want %q", test.position, got, test.want)
		}
	}
}

func pack(t *testing.T, lines string) []byte {
	t.Helper()
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	if _, err := writer.Write([]byte(lines)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return packed.Bytes()
}

// The first village lies east of 180°, the second one west of it.
const villages = "# a list\n" +
	"1\tNorth\t\tFJ\n" +
	"2\tSouth\t\tFJ\n" +
	"11\tEastern\t{\"en\":\"Sunrise\"}\tFJ\t1\t700\t-16.800\t-179.990\n" +
	"12\tWestern\t\tFJ\t1\t700\t-16.800\t179.800\n" +
	"13\tAlone\t\tFJ\t\t700\t-10.000\t170.000\n"

func TestNearestPlaceAcross180Degrees(t *testing.T) {
	pool := open(t)
	if err := fill(t.Context(), pool, pack(t, villages)); err != nil {
		t.Fatal(err)
	}
	var place int
	if err := pool.QueryRow(t.Context(), `
		SELECT `+PhotoPlaceSQL+` FROM (SELECT ST_SetSRID(ST_MakePoint(179.99, -16.8), 4326) AS point, 'exact' AS release_policy) AS location`).Scan(&place); err != nil || place != 11 {
		t.Fatalf("place %d, error %v", place, err)
	}
}

func TestANewListFindsThePlacesOfAllPhotosAgain(t *testing.T) {
	pool := open(t)
	ctx := t.Context()
	photo := testsupport.NewGallery(t, pool, "photos").AddPhoto(t, testsupport.Original{})
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point)
		SELECT revision_id, asset_id, library_id, 'exif', 'exif.v1', ST_SetSRID(ST_MakePoint(-179.99, -16.8), 4326) FROM carlina.asset_revisions`)
	place := func() (name string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			SELECT place.name FROM carlina.asset_locations JOIN carlina.places AS place USING (place_id) WHERE asset_id = $1::uuid`, photo.AssetID).Scan(&name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	if err := fill(ctx, pool, pack(t, villages)); err != nil {
		t.Fatal(err)
	}
	if name := place(); name != "Eastern" {
		t.Errorf("the photo is in %s at first", name)
	}
	if err := fill(ctx, pool, pack(t, "1\tNorth\t\tFJ\n2\tSouth\t\tFJ\n"+
		"12\tNew Western\t\tFJ\t2\t900\t-16.800\t179.900\n14\tFourth\t\tFJ\t2\t900\t-17.000\t178.000\n")); err != nil {
		t.Fatal(err)
	}
	if name := place(); name != "New Western" {
		t.Errorf("the photo is in %s with the new list", name)
	}
	rows, err := pool.Query(ctx, `
		SELECT concat_ws(' ', place.name, region.name, place.population, place.position IS NOT NULL)
		FROM carlina.places AS place LEFT JOIN carlina.places AS region ON region.place_id = place.region_id
		WHERE place.place_id > 10 ORDER BY place.place_id`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Eastern North 700 f", "New Western South 900 t", "Alone 700 f", "Fourth South 900 t"}
	if len(got) != len(want) {
		t.Fatalf("places %q, want %q", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Errorf("place %q, want %q", got[index], want[index])
		}
	}
}

// A photo can be imported while the new list is on its way.
func TestANewListFindsPhotosThatArriveMeanwhile(t *testing.T) {
	pool := open(t)
	ctx := t.Context()
	photo := testsupport.NewGallery(t, pool, "photos").AddPhoto(t, testsupport.Original{})
	if err := fill(ctx, pool, pack(t, villages)); err != nil {
		t.Fatal(err)
	}
	arriving, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer arriving.Rollback(context.Background()) //nolint:errcheck
	if _, err := arriving.Exec(ctx, `
		INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point, release_policy, place_id)
		SELECT revision_id, asset_id, library_id, 'exif', 'exif.v1', location.point, location.release_policy, `+PhotoPlaceSQL+`
		FROM carlina.asset_revisions, (SELECT ST_SetSRID(ST_MakePoint(-179.99, -16.8), 4326) AS point, 'exact' AS release_policy) AS location`); err != nil {
		t.Fatal(err)
	}
	filled := make(chan error, 1)
	go func() {
		filled <- fill(ctx, pool, pack(t, "1\tNorth\t\tFJ\n12\tNew Western\t\tFJ\t1\t900\t-16.800\t179.900\n"))
	}()
	for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
		if len(filled) > 0 {
			t.Fatalf("the list did not wait for a photo that arrives, %v", <-filled)
		}
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(arriving.Commit(ctx), <-filled); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := pool.QueryRow(ctx, `
		SELECT place.name FROM carlina.asset_locations JOIN carlina.places AS place USING (place_id) WHERE asset_id = $1::uuid`, photo.AssetID).Scan(&name); err != nil || name != "New Western" {
		t.Errorf("the photo is in %q, %v", name, err)
	}
}

func TestSameListIsNotReadAgain(t *testing.T) {
	pool := open(t)
	packed := pack(t, villages)
	if err := fill(t.Context(), pool, packed); err != nil {
		t.Fatal(err)
	}
	// Only a second reading would undo this.
	if _, err := pool.Exec(t.Context(), `UPDATE carlina.places SET name = 'untouched' WHERE place_id = 11`); err != nil {
		t.Fatal(err)
	}
	if err := fill(t.Context(), pool, packed); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := pool.QueryRow(t.Context(), `SELECT name FROM carlina.places WHERE place_id = 11`).Scan(&name); err != nil || name != "untouched" {
		t.Fatalf("name %q, error %v", name, err)
	}
}

func TestPlaceTellsNoMoreThanThePosition(t *testing.T) {
	pool := open(t)
	if err := fill(t.Context(), pool, pack(t, villages)); err != nil {
		t.Fatal(err)
	}
	const inVillage, withoutRegion = "POINT(-179.99 -16.8)", "POINT(170 -10)"
	for _, test := range []struct{ member, photo, point, name, foundBy string }{
		{"exact", "exact", inVillage, "Eastern", "sunrise"},
		{"coarse", "exact", inVillage, "North", "north"},
		{"hidden", "exact", inVillage, "", ""},
		{"exact", "coarse", inVillage, "North", "north"},
		{"coarse", "coarse", inVillage, "North", "north"},
		{"hidden", "coarse", inVillage, "", ""},
		{"exact", "hidden", inVillage, "", ""},
		{"coarse", "hidden", inVillage, "", ""},
		{"exact", "exact", withoutRegion, "Alone", "alone"},
		{"coarse", "exact", withoutRegion, "", ""},
		{"exact", "coarse", withoutRegion, "", ""},
	} {
		// This is how a list keeps the place of a photo, and how it reads it.
		const photo = `
			WITH photo AS (
				SELECT ` + PhotoPlaceSQL + ` AS place_id
				FROM (SELECT ST_SetSRID($2::geometry, 4326) AS point, $3::text AS release_policy) AS location
			)
			SELECT shown.name FROM (SELECT $1::text AS location_precision) AS membership CROSS JOIN photo
			JOIN carlina.places AS place USING (place_id)
			JOIN carlina.places AS shown ON shown.place_id = ` + ShownPlaceSQL
		var name string
		err := pool.QueryRow(t.Context(), photo, test.member, test.point, test.photo).Scan(&name)
		if err != nil && err != pgx.ErrNoRows || name != test.name {
			t.Errorf("%+v: name %q, error %v", test, name, err)
		}
		for _, text := range []string{"sunrise", "eastern", "north", "alone"} {
			var found bool
			if err := pool.QueryRow(t.Context(), `SELECT EXISTS (`+photo+` WHERE shown.search LIKE '%' || $4 || '%')`,
				test.member, test.point, test.photo, text).Scan(&found); err != nil {
				t.Fatal(err)
			}
			if expected := text == test.foundBy || text == "eastern" && test.name == "Eastern"; found != expected {
				t.Errorf("%+v: a search for %q finds the photo: %t", test, text, found)
			}
		}
	}
}
