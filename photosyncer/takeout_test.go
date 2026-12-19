package photosyncer

import (
	"strings"
	"testing"
	"time"
)

func TestSplitPhotosPath(t *testing.T) {
	cases := []struct {
		in, dir, name string
		ok            bool
	}{
		{"Takeout/Google Photos/Photos from 2019/IMG_1.jpg", "Photos from 2019", "IMG_1.jpg", true},
		{"Takeout/Google Fotos/Urlaub/IMG_1.jpg", "Urlaub", "IMG_1.jpg", true},
		{"Takeout/Google Photos/Album/metadata.json", "Album", "metadata.json", true},
		{"Takeout/Google Photos/user-generated-memory-titles.json", "", "", false},
		{"Takeout/Mail/All mail.mbox", "", "", false},
		{"Takeout/Google Photos/a/b/c.jpg", "", "", false},
	}
	for _, c := range cases {
		dir, name, ok := splitPhotosPath(c.in)
		if dir != c.dir || name != c.name || ok != c.ok {
			t.Errorf("splitPhotosPath(%q) = %q %q %v, want %q %q %v", c.in, dir, name, ok, c.dir, c.name, c.ok)
		}
	}
}

func TestMatchKey(t *testing.T) {
	same := [][2]string{
		{"IMG_1.JPG", "IMG_1.JPG"},
		{"IMG_1-edited.JPG", "IMG_1.JPG"},
		{"IMG_1(1).JPG", "IMG_1.JPG"},
		{"img_1.jpg", "IMG_1.JPG"},
		// Takeout cuts long media names; the sidecar's title is the full name.
		{strings.Repeat("a", 43) + ".jpg", strings.Repeat("a", 60) + ".jpg"},
	}
	for _, p := range same {
		if MatchKey("d", p[0]) != MatchKey("d", p[1]) {
			t.Errorf("MatchKey(%q) != MatchKey(%q)", p[0], p[1])
		}
	}
	if MatchKey("d", "IMG_1.JPG") == MatchKey("d", "IMG_2.JPG") {
		t.Error("different files share a key")
	}
	if MatchKey("a", "IMG_1.JPG") == MatchKey("b", "IMG_1.JPG") {
		t.Error("different folders share a key")
	}
}

func TestParseSidecar(t *testing.T) {
	sc, ok, err := ParseSidecar(strings.NewReader(`{
		"title": "IMG_1.jpg", "description": "beach",
		"creationTime": {"timestamp": "1600000000"},
		"photoTakenTime": {"timestamp": "1500000000", "formatted": "x"},
		"geoData": {"latitude": 0, "longitude": 0},
		"geoDataExif": {"latitude": 40.7, "longitude": -74.0, "altitude": 10},
		"people": [{"name": "Ann"}, {"name": ""}],
		"favorited": true
	}`))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if !sc.TakenAt().Equal(time.Unix(1500000000, 0)) {
		t.Error("takenAt", sc.TakenAt())
	}
	if g := sc.Location(); g == nil || g.Latitude != 40.7 {
		t.Error("location falls back to EXIF", g)
	}
	if p := sc.PeopleNames(); len(p) != 1 || p[0] != "Ann" {
		t.Error("people", p)
	}
	for _, notOurs := range []string{`{"title": "My album", "date": {"timestamp": "1"}}`, `not json`, `[]`} {
		if _, ok, err := ParseSidecar(strings.NewReader(notOurs)); ok || err != nil {
			t.Errorf("%s: ok=%v err=%v", notOurs, ok, err)
		}
	}
}

func TestArchiveGroupAndSort(t *testing.T) {
	if g := ArchiveGroup("takeout-20261216T010203Z-001.zip"); g != "takeout-20261216T010203Z" {
		t.Error(g)
	}
	if g := ArchiveGroup("takeout-20261216T010203Z-12.tar.gz"); g != "takeout-20261216T010203Z" {
		t.Error(g)
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := []RemoteArchive{
		{Name: "takeout-B-002.zip", Created: t0.Add(3 * time.Hour)},
		{Name: "takeout-A-002.zip", Created: t0},
		{Name: "takeout-B-001.zip", Created: t0.Add(2 * time.Hour)},
		{Name: "takeout-A-001.zip", Created: t0.Add(time.Hour)},
	}
	SortArchives(a)
	var got []string
	for _, x := range a {
		got = append(got, x.Name)
	}
	want := "takeout-A-001.zip takeout-A-002.zip takeout-B-001.zip takeout-B-002.zip"
	if strings.Join(got, " ") != want {
		t.Errorf("got %v", got)
	}
	if !IsArchive("x.TGZ") || IsArchive("x.json") {
		t.Error("IsArchive")
	}
}
