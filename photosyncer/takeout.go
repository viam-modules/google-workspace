package photosyncer

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Google Takeout puts Photos under Takeout/Google Photos/<folder>/<file>. The folder is either a
// year folder ("Photos from 2019"), which holds every item, or an album, which repeats items.
// Each media file has a JSON sidecar with the metadata Google keeps outside the file itself
// (when it was taken, where, who is in it, the description), named after the original file with
// one of several suffixes, and both names are cut short when they are long.

// photosRoots are the names Takeout uses for the Photos folder (English and a few locales).
var photosRoots = []string{"Google Photos", "Google Fotos", "Google Foto", "Google Photos (1)"}

var (
	yearFolder = regexp.MustCompile(`^(?:Photos from|Fotos de|Fotos von|Photos de|Foto dal) (\d{4})$`)
	dupSuffix  = regexp.MustCompile(`\(\d+\)$`)
)

// matchKeyStemLen is how much of a file name's stem the match key keeps. Takeout cuts long file
// names (media to 47 characters with the extension; the sidecar keeps the full title), so matching on a prefix pairs a cut name
// with its full title.
const matchKeyStemLen = 40

// Entry is one file in a Takeout archive, relative to the Photos folder.
type Entry struct {
	Dir  string // folder inside Google Photos, e.g. "Photos from 2019" or an album name
	Name string // file name
	Size int64
	// CRC32 is the zip checksum, 0 for tar archives. With Size it identifies a file without
	// reading it.
	CRC32   uint32
	ModTime time.Time
	Open    func() (io.ReadCloser, error)
}

// TakeoutPath is the entry's path inside the Photos folder.
func (e *Entry) TakeoutPath() string { return e.Dir + "/" + e.Name }

// splitPhotosPath finds the Google Photos folder in an archive path and returns the folder and
// file name under it. ok is false for anything else (other Google products, nested folders).
func splitPhotosPath(p string) (dir, name string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(path.Clean(p), "/"), "/")
	for i, part := range parts {
		for _, root := range photosRoots {
			if part == root && len(parts) == i+3 {
				return parts[i+1], parts[i+2], true
			}
		}
	}
	return "", "", false
}

// YearOf returns the year of a "Photos from YYYY" folder, or 0.
func YearOf(dir string) int {
	m := yearFolder.FindStringSubmatch(dir)
	if m == nil {
		return 0
	}
	y, _ := strconv.Atoi(m[1])
	return y
}

// AlbumOf is the album a folder stands for, or "" for year folders.
func AlbumOf(dir string) string {
	if YearOf(dir) != 0 {
		return ""
	}
	return dir
}

// MatchKey pairs a media file with its sidecar: the folder plus the lower-cased file name with
// "(1)" style duplicate markers and "-edited" removed and the stem cut to matchKeyStemLen runes.
// For a media file pass its name; for a sidecar pass its title (the original file name).
func MatchKey(dir, name string) string {
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	stem = dupSuffix.ReplaceAllString(stem, "")
	stem = strings.TrimSuffix(stem, "-edited")
	stem = dupSuffix.ReplaceAllString(stem, "")
	if utf8.RuneCountInString(stem) > matchKeyStemLen {
		stem = string([]rune(stem)[:matchKeyStemLen])
	}
	return dir + "/" + strings.ToLower(stem+ext)
}

// Sidecar is the part of a Takeout JSON sidecar that is kept.
type Sidecar struct {
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	PhotoTakenTime *timestamp `json:"photoTakenTime"`
	CreationTime   *timestamp `json:"creationTime"`
	GeoData        *Geo       `json:"geoData"`
	GeoDataExif    *Geo       `json:"geoDataExif"`
	People         []struct {
		Name string `json:"name"`
	} `json:"people"`
	URL       string `json:"url"`
	Favorited bool   `json:"favorited"`
	Archived  bool   `json:"archived"`
	Trashed   bool   `json:"trashed"`
	// Origin says where the item came from (a phone, a shared album, a partner's library).
	Origin map[string]interface{} `json:"googlePhotosOrigin"`
}

// Geo is a location. Takeout writes 0,0 when there is none.
type Geo struct {
	Latitude  float64 `json:"latitude" bson:"lat"`
	Longitude float64 `json:"longitude" bson:"lng"`
	Altitude  float64 `json:"altitude" bson:"alt"`
}

func (g *Geo) valid() bool { return g != nil && (g.Latitude != 0 || g.Longitude != 0) }

type timestamp struct {
	Timestamp string `json:"timestamp"`
}

func (t *timestamp) time() time.Time {
	if t == nil {
		return time.Time{}
	}
	secs, err := strconv.ParseInt(t.Timestamp, 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}
	}
	return time.Unix(secs, 0).UTC()
}

// TakenAt is when the photo was taken, falling back to when it was uploaded.
func (s *Sidecar) TakenAt() time.Time {
	if t := s.PhotoTakenTime.time(); !t.IsZero() {
		return t
	}
	return s.CreationTime.time()
}

// Location prefers the location Google shows (which the owner may have edited) over EXIF.
func (s *Sidecar) Location() *Geo {
	if s.GeoData.valid() {
		return s.GeoData
	}
	if s.GeoDataExif.valid() {
		return s.GeoDataExif
	}
	return nil
}

// PeopleNames lists the people Google recognized.
func (s *Sidecar) PeopleNames() []string {
	var out []string
	for _, p := range s.People {
		if p.Name != "" {
			out = append(out, p.Name)
		}
	}
	return out
}

// maxSidecarBytes bounds what is read from a .json entry.
const maxSidecarBytes = 4 << 20

// ParseSidecar reads a JSON entry. ok is false for JSON that isn't a media sidecar (album
// metadata.json, print orders, shared album comments).
func ParseSidecar(r io.Reader) (sc *Sidecar, ok bool, err error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSidecarBytes))
	if err != nil {
		return nil, false, err
	}
	var s Sidecar
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, false, nil // not ours to judge; skip it
	}
	if s.Title == "" || (s.PhotoTakenTime == nil && s.CreationTime == nil) {
		return nil, false, nil
	}
	return &s, true, nil
}

// IsArchive says whether a file name looks like a Takeout archive part.
func IsArchive(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".zip") || strings.HasSuffix(n, ".tgz") || strings.HasSuffix(n, ".tar.gz")
}

// WalkArchive calls fn for every Google Photos file in a .zip, .tgz or .tar.gz archive. For tar
// archives Open must be called inside fn, before the next entry.
func WalkArchive(file string, fn func(*Entry) error) error {
	if strings.HasSuffix(strings.ToLower(file), ".zip") {
		return walkZip(file, fn)
	}
	return walkTarGz(file, fn)
}

func walkZip(file string, fn func(*Entry) error) error {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return fmt.Errorf("opening %s: %w", file, err)
	}
	defer func() { _ = zr.Close() }()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		dir, name, ok := splitPhotosPath(f.Name)
		if !ok {
			continue
		}
		f := f
		e := &Entry{
			Dir: dir, Name: name, Size: int64(f.UncompressedSize64), CRC32: f.CRC32,
			ModTime: f.Modified, Open: func() (io.ReadCloser, error) { return f.Open() },
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

func walkTarGz(file string, fn func(*Entry) error) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("opening %s: %w", file, err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", file, err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		dir, name, ok := splitPhotosPath(h.Name)
		if !ok {
			continue
		}
		e := &Entry{
			Dir: dir, Name: name, Size: h.Size, ModTime: h.ModTime,
			Open: func() (io.ReadCloser, error) { return io.NopCloser(tr), nil },
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}

// ArchiveGroup is the export an archive part belongs to: Takeout names parts
// takeout-<time>-001.zip, takeout-<time>-002.zip, ...
func ArchiveGroup(name string) string {
	base := path.Base(name)
	for _, ext := range []string{".zip", ".tgz", ".tar.gz"} {
		if strings.HasSuffix(strings.ToLower(base), ext) {
			base = base[:len(base)-len(ext)]
			break
		}
	}
	if i := strings.LastIndex(base, "-"); i > 0 {
		if _, err := strconv.Atoi(base[i+1:]); err == nil {
			return base[:i]
		}
	}
	return base
}
