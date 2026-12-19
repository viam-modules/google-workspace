package photosyncer

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

// RemoteArchive is a Takeout archive part in Google Drive.
type RemoteArchive struct {
	ID      string
	Name    string
	Size    int64
	Created time.Time
}

// DriveAPI is what the syncer needs from Google Drive. Tests fake it.
type DriveAPI interface {
	// Account is the signed-in user's email address.
	Account(ctx context.Context) (string, error)
	// ListArchives lists Takeout archive parts, oldest export first.
	ListArchives(ctx context.Context) ([]RemoteArchive, error)
	// Download copies a file to w, starting at offset.
	Download(ctx context.Context, id string, offset int64, w io.Writer) (int64, error)
}

type driveClient struct {
	svc      *drive.Service
	folderID string
}

// NewDrive builds a DriveAPI. folderID limits the search to one folder; otherwise every file
// named takeout-* that the account owns is a candidate.
func NewDrive(ctx context.Context, hc *http.Client, folderID string) (DriveAPI, error) {
	svc, err := drive.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &driveClient{svc: svc, folderID: folderID}, nil
}

func (d *driveClient) Account(ctx context.Context) (string, error) {
	about, err := d.svc.About.Get().Fields("user(emailAddress)").Context(ctx).Do()
	if err != nil {
		return "", err
	}
	if about.User == nil {
		return "", nil
	}
	return about.User.EmailAddress, nil
}

func (d *driveClient) ListArchives(ctx context.Context) ([]RemoteArchive, error) {
	q := "name contains 'takeout-' and trashed = false and 'me' in owners and " +
		"mimeType != 'application/vnd.google-apps.folder'"
	if d.folderID != "" {
		q += fmt.Sprintf(" and '%s' in parents", strings.ReplaceAll(d.folderID, "'", `\'`))
	}
	var out []RemoteArchive
	err := d.svc.Files.List().Q(q).Spaces("drive").PageSize(1000).
		Fields("nextPageToken, files(id, name, size, createdTime)").
		Pages(ctx, func(fl *drive.FileList) error {
			for _, f := range fl.Files {
				if !IsArchive(f.Name) {
					continue
				}
				created, _ := time.Parse(time.RFC3339, f.CreatedTime)
				out = append(out, RemoteArchive{ID: f.Id, Name: f.Name, Size: f.Size, Created: created})
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	SortArchives(out)
	return out, nil
}

// SortArchives orders archives by export (oldest first), then by part.
func SortArchives(a []RemoteArchive) {
	first := map[string]time.Time{}
	for _, x := range a {
		g := ArchiveGroup(x.Name)
		if t, ok := first[g]; !ok || x.Created.Before(t) {
			first[g] = x.Created
		}
	}
	sort.SliceStable(a, func(i, j int) bool {
		gi, gj := ArchiveGroup(a[i].Name), ArchiveGroup(a[j].Name)
		if !first[gi].Equal(first[gj]) {
			return first[gi].Before(first[gj])
		}
		if gi != gj {
			return gi < gj
		}
		return a[i].Name < a[j].Name
	})
}

func (d *driveClient) Download(ctx context.Context, id string, offset int64, w io.Writer) (int64, error) {
	call := d.svc.Files.Get(id).Context(ctx)
	if offset > 0 {
		call.Header().Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := call.Download()
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if offset > 0 && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("drive ignored the range request (status %d)", resp.StatusCode)
	}
	return io.Copy(w, resp.Body)
}

// downloadTo fetches a remote archive into dir, resuming a partial download from an earlier
// attempt, and returns the finished file's path. progress gets the bytes on disk so far.
func downloadTo(ctx context.Context, api DriveAPI, a RemoteArchive, dir string, progress func(int64)) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	final := dir + "/" + a.ID + "-" + safeName(a.Name)
	if fi, err := os.Stat(final); err == nil && (a.Size == 0 || fi.Size() == a.Size) {
		return final, nil
	}
	part := final + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return "", err
	}
	offset := fi.Size()
	if a.Size > 0 && offset > a.Size {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return "", err
		}
		offset = 0
	}
	cw := &countingWriter{w: f, n: offset, progress: progress}
	_, err = api.Download(ctx, a.ID, offset, cw)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", a.Name, err)
	}
	if a.Size > 0 && cw.n != a.Size {
		return "", fmt.Errorf("downloading %s: got %d of %d bytes", a.Name, cw.n, a.Size)
	}
	if err := os.Rename(part, final); err != nil {
		return "", err
	}
	return final, nil
}

type countingWriter struct {
	w        io.Writer
	n        int64
	progress func(int64)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.progress != nil {
		c.progress(c.n)
	}
	return n, err
}
