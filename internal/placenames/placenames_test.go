package placenames

import "testing"

func TestSearchable(t *testing.T) {
	for name, want := range map[string]string{
		"Łódź": "lodz", "İstanbul": "istanbul", "Bielsko-Biała": "bielsko biala", "Tromsø": "tromso",
		"L’Aquila": "l'aquila", "Weißenfels": "weissenfels", "Đà Nẵng": "da nang", "Reykjavík": "reykjavik",
	} {
		if got := Searchable(name); got != want {
			t.Errorf("Searchable(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestListCanBeRead(t *testing.T) {
	next, err := read(list)
	if err != nil {
		t.Fatal(err)
	}
	wanted := map[any][2]any{
		756135:  {"Warszawa", "warsaw\nwarszawa"},
		3169070: {"Roma", "roma\nrome\nrzym"},
		2867714: {"München", "monachium\nmunchen\nmunich"},
		1857910: {"Kyoto", "kioto\nkyoto"},
	}
	regions, places := map[any]bool{}, 0
	for row, err := next(); row != nil || err != nil; row, err = next() {
		if err != nil {
			t.Fatal(err)
		}
		if row[7] == nil {
			regions[row[0]] = true
			continue
		}
		places++
		if want, found := wanted[row[0]]; found && want != [2]any{row[1], row[3]} {
			t.Errorf("name and search %q, want %q", []any{row[1], row[3]}, want)
		}
		delete(wanted, row[0])
		if row[1] == "" || row[5] != nil && !regions[row[5]] {
			t.Fatalf("wrong place: %v", row)
		}
	}
	if len(regions) < 2000 || places < 200_000 || len(wanted) > 0 {
		t.Fatalf("%d regions and %d places, without %v", len(regions), places, wanted)
	}
}
