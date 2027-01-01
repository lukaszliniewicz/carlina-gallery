package photolist

import "testing"

func TestHowManyPhotosFitWell(t *testing.T) {
	distances := make([]float64, 300)
	for index := range distances {
		distances[index] = 0.5 + float64(index)/1000
	}
	for _, test := range []struct {
		what    string
		fitting *Fitting
		photos  int
		want    int
	}{
		{"nobody has tried the model", nil, 300, goodWithout},
		{"there are fewer", nil, 20, 20},
		{"near enough", &Fitting{Distance: 0.5495}, 300, 50},
		{"near the best one", &Fitting{Distance: 0.1, Beyond: 0.0095}, 300, 10},
		{"all of them", &Fitting{Distance: 2}, 300, 300},
		{"always the best one", &Fitting{}, 300, 1},
	} {
		ranking := ranking{photos: make([]string, test.photos), distances: distances[:test.photos]}
		if ranking.leaveGood(test.fitting); len(ranking.photos) != test.want || len(ranking.distances) != test.want {
			t.Errorf("%s: %d photos, want %d", test.what, len(ranking.photos), test.want)
		}
	}
}
