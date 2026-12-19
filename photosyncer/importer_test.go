package photosyncer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.viam.com/rdk/components/generic"
	"go.viam.com/rdk/logging"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("MONGODB_TEST_URI must be set in CI")
		}
		t.Skip("set MONGODB_TEST_URI (e.g. mongodb://localhost:27017) to run Mongo tests")
	}
	ctx := context.Background()
	s, err := OpenStore(ctx, uri, fmt.Sprintf("gw_photos_test_%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Database().Drop(ctx)
		_ = s.Close(ctx)
	})
	return s
}

type file struct {
	name string // path inside Takeout/
	data string
}

func sidecar(title string, taken int64) string {
	return fmt.Sprintf(`{"title": %q, "description": "d-%s", "photoTakenTime": {"timestamp": "%d"},
		"creationTime": {"timestamp": "%d"}, "geoData": {"latitude": 1.5, "longitude": 2.5},
		"people": [{"name": "Ann"}]}`, title, title, taken, taken+100)
}

func writeZip(t *testing.T, path string, files []file) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create("Takeout/" + f.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, f.data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTgz(t *testing.T, path string, files []file) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		h := &tar.Header{Name: "Takeout/" + f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(tw, f.data)
	}
	_ = tw.Close()
	_ = gz.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const gp = "Google Photos/"

var (
	t2019 = time.Date(2019, 7, 4, 12, 0, 0, 0, time.UTC).Unix()
	t2018 = time.Date(2018, 1, 2, 3, 4, 5, 0, time.UTC).Unix()
	long  = strings.Repeat("x", 60) + ".jpg"
)

// Two parts of one export. A file and its sidecar can land in different parts, and an album copy
// can come before the year-folder copy.
var (
	part1 = []file{
		{gp + "Photos from 2019/IMG_1.jpg", "one"},
		{gp + "Photos from 2019/IMG_1.jpg.supplemental-metadata.json", sidecar("IMG_1.jpg", t2019)},
		{gp + "Trip/IMG_1.jpg", "one"},
		{gp + "Trip/metadata.json", `{"title": "Trip", "date": {"timestamp": "1"}}`},
		{gp + "Trip/only-album.jpg", "album first"},
		{gp + "Photos from 2019/IMG_2.jpg.json", sidecar("IMG_2.jpg", t2019)},
		{gp + "Photos from 2019/IMG_3.jpg", "three"},
		{gp + "Photos from 2019/IMG_3-edited.jpg", "three edited"},
		{gp + "Photos from 2019/IMG_3.jpg.supplemental-metada.json", sidecar("IMG_3.jpg", t2019)},
		{gp + "Photos from 2018/" + long[:43] + ".jpg", "long name"},
		{gp + "Photos from 2018/" + long[:40] + ".json", sidecar(long, t2018)},
		{gp + "print-subscriptions.json", `{}`},
		{"Mail/All mail.mbox", "not a photo"},
	}
	part2 = []file{
		{gp + "Photos from 2019/IMG_2.jpg", "two"},
		{gp + "Photos from 2018/only-album.jpg", "album first"},
		{gp + "Photos from 2018/only-album.jpg.supplemental-metadata.json", sidecar("only-album.jpg", t2018)},
		// Same name and year as IMG_1, different photo.
		{gp + "Other/IMG_1.jpg", "another one"},
		{gp + "Other/IMG_1.jpg.json", sidecar("IMG_1.jpg", t2019)},
	}
)

func TestImportArchives(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	dest := t.TempDir()
	src := t.TempDir()
	p1, p2 := filepath.Join(src, "takeout-X-001.zip"), filepath.Join(src, "takeout-X-002.tgz")
	writeZip(t, p1, part1)
	writeTgz(t, p2, part2)

	im := &Importer{Dest: dest, Store: store, Account: "me@example.com"}
	st1, err := im.ImportArchive(ctx, p1)
	if err != nil {
		t.Fatal(err)
	}
	// IMG_1 (x2), only-album, IMG_3, IMG_3-edited, long.
	if st1.Media != 6 || st1.New != 5 || st1.Duplicates != 1 || st1.Sidecars != 4 {
		t.Errorf("part 1 stats %+v", st1)
	}
	// Album-only so far: no year yet.
	if got := readFile(t, filepath.Join(dest, "unknown-date/only-album.jpg")); got != "album first" {
		t.Error(got)
	}
	st2, err := im.ImportArchive(ctx, p2)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Media != 3 || st2.New != 2 || st2.Duplicates != 1 || st2.Sidecars != 2 {
		t.Errorf("part 2 stats %+v", st2)
	}

	want := map[string]string{
		"2019/IMG_1.jpg": "one",
		"2019/IMG_1-" + shaOf("another one")[:8] + ".jpg": "another one",
		"2019/IMG_2.jpg":             "two",
		"2019/IMG_3.jpg":             "three",
		"2019/IMG_3-edited.jpg":      "three edited",
		"2018/" + long[:43] + ".jpg": "long name",
		"2018/only-album.jpg":        "album first",
	}
	var got []string
	_ = filepath.Walk(dest, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && !strings.Contains(p, ".photos-syncer") {
			rel, _ := filepath.Rel(dest, p)
			got = append(got, rel)
		}
		return nil
	})
	if len(got) != len(want) {
		t.Errorf("files on disk %v", got)
	}
	for rel, data := range want {
		if d := readFile(t, filepath.Join(dest, rel)); d != data {
			t.Errorf("%s = %q, want %q", rel, d, data)
		}
	}

	// Metadata: from a sidecar in the same part, an earlier part, or shared by an edit.
	for _, c := range []struct {
		data  string
		taken int64
		title string
	}{
		{"one", t2019, "IMG_1.jpg"},
		{"two", t2019, "IMG_2.jpg"},
		{"three edited", t2019, "IMG_3.jpg"},
		{"long name", t2018, long},
		{"album first", t2018, "only-album.jpg"},
	} {
		d, err := store.Get(ctx, shaOf(c.data))
		if err != nil || d == nil {
			t.Fatal(c.data, err)
		}
		if !d.HasMetadata || d.TakenAt.Unix() != c.taken || d.Title != c.title || d.Geo == nil ||
			len(d.People) != 1 || d.Accounts[0] != "me@example.com" {
			t.Errorf("%s: %+v", c.data, d)
		}
		fi, err := os.Stat(filepath.Join(dest, d.File))
		if err != nil || fi.ModTime().Unix() != c.taken {
			t.Errorf("%s: mtime %v %v", c.data, fi.ModTime(), err)
		}
	}
	one, _ := store.Get(ctx, shaOf("one"))
	if len(one.Albums) != 1 || one.Albums[0] != "Trip" || len(one.TakeoutPaths) != 2 {
		t.Errorf("album sightings %+v", one)
	}

	// A later export with the same files writes nothing new.
	st3, err := im.ImportArchive(ctx, p1)
	if err != nil {
		t.Fatal(err)
	}
	if st3.New != 0 || st3.Duplicates != st3.Media {
		t.Errorf("re-import %+v", st3)
	}
	counts, err := store.Counts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if counts["photos"] != int64(7) || counts["without_metadata"] != int64(0) {
		t.Errorf("counts %v", counts)
	}
}

type fakeDrive struct {
	mu       sync.Mutex
	files    map[string][]byte
	archives []RemoteArchive
	// failAt cuts the first download after this many bytes, to test resuming.
	failAt int
}

func (f *fakeDrive) Account(context.Context) (string, error) { return "me@example.com", nil }

func (f *fakeDrive) ListArchives(context.Context) ([]RemoteArchive, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]RemoteArchive(nil), f.archives...), nil
}

func (f *fakeDrive) Download(_ context.Context, id string, offset int64, w io.Writer) (int64, error) {
	f.mu.Lock()
	data := f.files[id][offset:]
	fail := f.failAt
	f.failAt = 0
	f.mu.Unlock()
	if fail > 0 && fail < len(data) {
		n, _ := w.Write(data[:fail])
		return int64(n), io.ErrUnexpectedEOF
	}
	n, err := w.Write(data)
	return int64(n), err
}

func TestComponentDriveAndInbox(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)
	dest := t.TempDir()
	inbox := filepath.Join(dest, "takeout-inbox")
	if err := os.MkdirAll(inbox, 0o755); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	writeZip(t, filepath.Join(src, "a.zip"), part1)
	writeTgz(t, filepath.Join(inbox, "takeout-Y-001.tgz"), part2)
	zipBytes, _ := os.ReadFile(filepath.Join(src, "a.zip"))
	fd := &fakeDrive{
		files:    map[string][]byte{"id1": zipBytes},
		archives: []RemoteArchive{{ID: "id1", Name: "takeout-X-001.zip", Size: int64(len(zipBytes))}},
		failAt:   len(zipBytes) / 2,
	}
	tokenPath := filepath.Join(t.TempDir(), "tok.json")
	c := newComponentWith(generic.Named("photos"), store, dest, inbox, time.Hour, nil, tokenPath, 0,
		nil, logging.NewTestLogger(t))
	c.drive = fd // signed in
	c.start()
	defer func() { _ = c.Close(ctx) }()

	waitPass := func(n int) map[string]interface{} {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			c.mu.Lock()
			done := c.passes >= n
			c.mu.Unlock()
			if done {
				s, err := c.Status(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("never went idle")
		return nil
	}
	s := waitPass(1)
	// The first download was cut off halfway.
	if !strings.Contains(fmt.Sprint(s["last_error"]), "downloading") {
		t.Errorf("want a download error, got %v", s)
	}
	// The inbox archive was imported and moved.
	if _, err := os.Stat(filepath.Join(inbox, "imported", "takeout-Y-001.tgz")); err != nil {
		t.Error(err)
	}
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "sync_now"}); err != nil {
		t.Fatal(err)
	}
	s = waitPass(2)
	if s["last_error"] != nil || s["account"] != "me@example.com" || s["stored_archives_imported"] != int64(2) {
		t.Errorf("status %v", s)
	}
	if s["stored_photos"] != int64(7) {
		t.Errorf("stored_photos %v", s["stored_photos"])
	}
	if ents, _ := os.ReadDir(filepath.Join(dest, ".photos-syncer", "downloads")); len(ents) != 0 {
		t.Errorf("downloads left behind: %v", ents)
	}
	if d := readFile(t, filepath.Join(dest, "2019/IMG_2.jpg")); d != "two" {
		t.Error(d)
	}
	// Without an OAuth client there is no sign-in.
	if _, err := c.DoCommand(ctx, map[string]interface{}{"command": "auth_url"}); err == nil {
		t.Error("auth_url without a client should fail")
	}
}
