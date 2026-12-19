package photosyncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// unknownDateDir holds files whose year isn't known yet (seen only in an album, before their
// sidecar). They move to their year folder when it turns up.
const unknownDateDir = "unknown-date"

// Importer writes the photos and videos in Takeout archives under a directory, one copy of each
// file however many albums and exports it appears in, and indexes them in Mongo.
//
// Layout: <dest>/<year>/<file name>, the year from Takeout's "Photos from <year>" folder or the
// sidecar. A different file with the same name gets "-<first 8 of its sha256>" added. Each file's
// modification time is set to when it was taken.
type Importer struct {
	Dest    string
	Store   *Store
	Account string // recorded on each photo; "" for archives from a local folder

	// Progress, readable while an import runs.
	entriesDone atomic.Int64
}

// EntriesDone is how many entries the current import has handled.
func (im *Importer) EntriesDone() int64 { return im.entriesDone.Load() }

func (im *Importer) tmpDir() string { return filepath.Join(im.Dest, ".photos-syncer", "tmp") }

// ImportArchive imports one archive part. It is safe to run again on the same archive.
func (im *Importer) ImportArchive(ctx context.Context, file string) (Stats, error) {
	var st Stats
	im.entriesDone.Store(0)
	if err := os.MkdirAll(im.tmpDir(), 0o755); err != nil {
		return st, err
	}
	err := WalkArchive(file, func(e *Entry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		defer im.entriesDone.Add(1)
		if strings.EqualFold(path.Ext(e.Name), ".json") {
			return im.importSidecar(ctx, e, &st)
		}
		if strings.EqualFold(path.Ext(e.Name), ".html") {
			return nil
		}
		return im.importMedia(ctx, e, &st)
	})
	return st, err
}

func (im *Importer) importSidecar(ctx context.Context, e *Entry, st *Stats) error {
	rc, err := e.Open()
	if err != nil {
		return err
	}
	sc, ok, err := ParseSidecar(rc)
	_ = rc.Close()
	if err != nil || !ok {
		return err
	}
	st.Sidecars++
	key, err := im.Store.SaveSidecar(ctx, e.Dir, sc)
	if err != nil {
		return err
	}
	photos, err := im.Store.PhotosByMatchKey(ctx, key)
	if err != nil {
		return err
	}
	for i := range photos {
		if err := im.apply(ctx, &photos[i], sc); err != nil {
			return err
		}
	}
	return nil
}

// apply copies sidecar metadata onto a photo, moves it out of unknown-date if it now has a year,
// and sets its file time.
func (im *Importer) apply(ctx context.Context, p *PhotoDoc, sc *Sidecar) error {
	if err := im.Store.ApplySidecar(ctx, p.ID, sc); err != nil {
		return err
	}
	taken := sc.TakenAt()
	if taken.IsZero() {
		return nil
	}
	if strings.HasPrefix(p.File, unknownDateDir+"/") {
		dest, err := im.place(path.Base(p.File), taken.Year(), p.ID)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(im.Dest, dest)), 0o755); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(im.Dest, p.File), filepath.Join(im.Dest, dest)); err != nil {
			return err
		}
		if err := im.Store.SetFile(ctx, p.ID, dest); err != nil {
			return err
		}
		p.File = dest
	}
	full := filepath.Join(im.Dest, p.File)
	return os.Chtimes(full, taken, taken)
}

func (im *Importer) importMedia(ctx context.Context, e *Entry, st *Stats) error {
	st.Media++
	key := MatchKey(e.Dir, e.Name)
	album := AlbumOf(e.Dir)

	// A later export of the same file: skip it without reading.
	if known, err := im.Store.FindByTakeoutPath(ctx, e.TakeoutPath(), e.Size, e.CRC32); err != nil {
		return err
	} else if known != nil {
		st.Duplicates++
		if im.Account != "" {
			return im.Store.AddSighting(ctx, known.ID, e.TakeoutPath(), key, album, im.Account, e.CRC32)
		}
		return nil
	}

	tmp, sha, size, err := im.copyToTemp(e)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()

	existing, err := im.Store.Get(ctx, sha)
	if err != nil {
		return err
	}
	if existing != nil {
		st.Duplicates++
		if err := im.Store.AddSighting(ctx, sha, e.TakeoutPath(), key, album, im.Account, e.CRC32); err != nil {
			return err
		}
		// A year folder copy settles the year of a file only seen in an album so far.
		if year := YearOf(e.Dir); year != 0 && strings.HasPrefix(existing.File, unknownDateDir+"/") {
			dest, err := im.place(path.Base(existing.File), year, sha)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(im.Dest, dest)), 0o755); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(im.Dest, existing.File), filepath.Join(im.Dest, dest)); err != nil {
				return err
			}
			return im.Store.SetFile(ctx, sha, dest)
		}
		return nil
	}

	sc, err := im.Store.Sidecar(ctx, key)
	if err != nil {
		return err
	}
	year := YearOf(e.Dir)
	if year == 0 && sc != nil && !sc.TakenAt().IsZero() {
		year = sc.TakenAt().Year()
	}
	dest, err := im.place(e.Name, year, sha)
	if err != nil {
		return err
	}
	full := filepath.Join(im.Dest, dest)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, full); err != nil {
		return err
	}
	doc := &PhotoDoc{
		ID: sha, File: dest, Size: size, CRC32: e.CRC32,
		MatchKeys: []string{key}, TakeoutPaths: []string{e.TakeoutPath()},
		ImportedAt: time.Now().UTC(),
	}
	if album != "" {
		doc.Albums = []string{album}
	}
	if im.Account != "" {
		doc.Accounts = []string{im.Account}
	}
	if err := im.Store.Insert(ctx, doc); err != nil {
		return err
	}
	st.New++
	st.BytesNew += size
	if sc != nil {
		return im.apply(ctx, doc, sc)
	}
	if !e.ModTime.IsZero() {
		_ = os.Chtimes(full, e.ModTime, e.ModTime)
	}
	return nil
}

// copyToTemp copies an entry to a temp file in dest (so the final rename stays on one disk) and
// hashes it on the way.
func (im *Importer) copyToTemp(e *Entry) (tmp, sha string, size int64, err error) {
	rc, err := e.Open()
	if err != nil {
		return "", "", 0, err
	}
	defer func() { _ = rc.Close() }()
	f, err := os.CreateTemp(im.tmpDir(), "media-*")
	if err != nil {
		return "", "", 0, err
	}
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(f, h), rc)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", "", 0, fmt.Errorf("extracting %s: %w", e.TakeoutPath(), err)
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), size, nil
}

// place picks a free path for a new file: <year>/<name>, or <year>/<stem>-<sha8><ext> if that
// name is taken by a different file.
func (im *Importer) place(name string, year int, sha string) (string, error) {
	dir := unknownDateDir
	if year > 0 {
		dir = strconv.Itoa(year)
	}
	name = safeName(name)
	rel := dir + "/" + name
	if _, err := os.Lstat(filepath.Join(im.Dest, rel)); errors.Is(err, os.ErrNotExist) {
		return rel, nil
	} else if err != nil {
		return "", err
	}
	ext := path.Ext(name)
	return dir + "/" + strings.TrimSuffix(name, ext) + "-" + sha[:8] + ext, nil
}

// safeName keeps a file name inside its folder.
func safeName(name string) string {
	name = strings.NewReplacer("/", "_", "\\", "_", "\x00", "_").Replace(name)
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".") {
		name = "_" + name
	}
	return name
}
