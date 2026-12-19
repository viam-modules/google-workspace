package photosyncer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Collection names.
const (
	CollPhotos   = "photos"
	CollSidecars = "photos_sidecars"
	CollImports  = "photos_imports"
)

// PhotoDoc is one photo or video on disk. The same file in several albums, or in several
// exports, is one doc.
type PhotoDoc struct {
	ID           string   `bson:"_id"`  // sha256 of the file
	File         string   `bson:"file"` // path under dest_dir
	Size         int64    `bson:"size"`
	CRC32        uint32   `bson:"crc32,omitempty"`
	MatchKeys    []string `bson:"matchKeys"`
	TakeoutPaths []string `bson:"takeoutPaths"`
	Albums       []string `bson:"albums,omitempty"`
	Accounts     []string `bson:"accounts,omitempty"`

	// From the sidecar, once it has been seen.
	HasMetadata bool      `bson:"hasMetadata"`
	Title       string    `bson:"title,omitempty"`
	Description string    `bson:"description,omitempty"`
	TakenAt     time.Time `bson:"takenAt,omitempty"`
	CreatedAt   time.Time `bson:"createdAt,omitempty"`
	Geo         *Geo      `bson:"geo,omitempty"`
	People      []string  `bson:"people,omitempty"`
	URL         string    `bson:"url,omitempty"`
	Favorited   bool      `bson:"favorited,omitempty"`
	Archived    bool      `bson:"archived,omitempty"`
	Trashed     bool      `bson:"trashed,omitempty"`

	ImportedAt time.Time `bson:"importedAt"`
}

// SidecarDoc keeps a sidecar until (and after) its media file arrives, since a file and its
// sidecar can be in different archive parts.
type SidecarDoc struct {
	ID      string    `bson:"_id"` // MatchKey(dir, title)
	Dir     string    `bson:"dir"`
	Title   string    `bson:"title"`
	Sidecar Sidecar   `bson:"sidecar"`
	SavedAt time.Time `bson:"savedAt"`
}

// ImportDoc records an archive that was imported completely.
type ImportDoc struct {
	ID         string    `bson:"_id"` // "drive:<file id>" or "file:<path>:<size>:<mtime>"
	Name       string    `bson:"name"`
	Group      string    `bson:"group"`
	Account    string    `bson:"account,omitempty"`
	Size       int64     `bson:"size"`
	Stats      Stats     `bson:"stats"`
	ImportedAt time.Time `bson:"importedAt"`
}

// Stats counts what an import did.
type Stats struct {
	Media      int   `bson:"media" json:"media"`           // media entries seen
	New        int   `bson:"new" json:"new"`               // written to disk
	Duplicates int   `bson:"duplicates" json:"duplicates"` // already on disk
	Sidecars   int   `bson:"sidecars" json:"sidecars"`
	BytesNew   int64 `bson:"bytesNew" json:"bytes_new"`
}

// Store is the photo index in MongoDB.
type Store struct {
	client   *mongo.Client
	db       *mongo.Database
	photos   *mongo.Collection
	sidecars *mongo.Collection
	imports  *mongo.Collection
}

// OpenStore connects to Mongo and makes sure indexes exist.
func OpenStore(ctx context.Context, uri, database string) (*Store, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, fmt.Errorf("connecting to mongo: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, nil); err != nil {
		_ = client.Disconnect(ctx)
		return nil, fmt.Errorf("pinging mongo at %s: %w", uri, err)
	}
	db := client.Database(database)
	s := &Store{
		client:   client,
		db:       db,
		photos:   db.Collection(CollPhotos),
		sidecars: db.Collection(CollSidecars),
		imports:  db.Collection(CollImports),
	}
	_, err = s.photos.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{Keys: bson.D{{Key: "matchKeys", Value: 1}}},
		{Keys: bson.D{{Key: "takeoutPaths", Value: 1}}},
		{Keys: bson.D{{Key: "takenAt", Value: -1}}},
		{Keys: bson.D{{Key: "file", Value: 1}}},
	})
	if err != nil {
		_ = client.Disconnect(ctx)
		return nil, fmt.Errorf("creating indexes: %w", err)
	}
	return s, nil
}

// Close disconnects.
func (s *Store) Close(ctx context.Context) error { return s.client.Disconnect(ctx) }

// Database is the underlying database.
func (s *Store) Database() *mongo.Database { return s.db }

// Get returns a photo by sha256, or nil.
func (s *Store) Get(ctx context.Context, sha string) (*PhotoDoc, error) {
	var d PhotoDoc
	err := s.photos.FindOne(ctx, bson.M{"_id": sha}).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// FindByTakeoutPath finds a photo already imported from this path with this size (and CRC32,
// when known), so a later export can skip it without reading it.
func (s *Store) FindByTakeoutPath(ctx context.Context, takeoutPath string, size int64, crc uint32) (*PhotoDoc, error) {
	filter := bson.M{"takeoutPaths": takeoutPath, "size": size}
	if crc != 0 {
		filter["crc32"] = crc
	}
	var d PhotoDoc
	err := s.photos.FindOne(ctx, filter).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// Insert adds a new photo.
func (s *Store) Insert(ctx context.Context, d *PhotoDoc) error {
	_, err := s.photos.InsertOne(ctx, d)
	return err
}

// AddSighting records that a known photo also appears at another Takeout path (another album,
// a later export, another account).
func (s *Store) AddSighting(ctx context.Context, sha, takeoutPath, matchKey, album, account string, crc uint32) error {
	add := bson.M{"takeoutPaths": takeoutPath, "matchKeys": matchKey}
	if album != "" {
		add["albums"] = album
	}
	if account != "" {
		add["accounts"] = account
	}
	update := bson.M{"$addToSet": add}
	if crc != 0 {
		update["$set"] = bson.M{"crc32": crc}
	}
	_, err := s.photos.UpdateByID(ctx, sha, update)
	return err
}

// SetFile records where a photo's file now lives.
func (s *Store) SetFile(ctx context.Context, sha, file string) error {
	_, err := s.photos.UpdateByID(ctx, sha, bson.M{"$set": bson.M{"file": file}})
	return err
}

// SaveSidecar keeps a sidecar by its match key.
func (s *Store) SaveSidecar(ctx context.Context, dir string, sc *Sidecar) (string, error) {
	key := MatchKey(dir, sc.Title)
	doc := SidecarDoc{ID: key, Dir: dir, Title: sc.Title, Sidecar: *sc, SavedAt: time.Now().UTC()}
	_, err := s.sidecars.ReplaceOne(ctx, bson.M{"_id": key}, doc, options.Replace().SetUpsert(true))
	return key, err
}

// Sidecar returns the sidecar for a match key, or nil.
func (s *Store) Sidecar(ctx context.Context, key string) (*Sidecar, error) {
	var d SidecarDoc
	err := s.sidecars.FindOne(ctx, bson.M{"_id": key}).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d.Sidecar, nil
}

// PhotosByMatchKey returns the photos a sidecar describes (an original and its edit share one).
func (s *Store) PhotosByMatchKey(ctx context.Context, key string) ([]PhotoDoc, error) {
	cur, err := s.photos.Find(ctx, bson.M{"matchKeys": key})
	if err != nil {
		return nil, err
	}
	var out []PhotoDoc
	err = cur.All(ctx, &out)
	return out, err
}

// ApplySidecar copies a sidecar's metadata onto a photo.
func (s *Store) ApplySidecar(ctx context.Context, sha string, sc *Sidecar) error {
	set := bson.M{
		"hasMetadata": true,
		"title":       sc.Title,
		"description": sc.Description,
		"takenAt":     sc.TakenAt(),
		"createdAt":   sc.CreationTime.time(),
		"people":      sc.PeopleNames(),
		"url":         sc.URL,
		"favorited":   sc.Favorited,
		"archived":    sc.Archived,
		"trashed":     sc.Trashed,
	}
	if g := sc.Location(); g != nil {
		set["geo"] = g
	}
	_, err := s.photos.UpdateByID(ctx, sha, bson.M{"$set": set})
	return err
}

// Imported says whether an archive was already imported completely.
func (s *Store) Imported(ctx context.Context, id string) (bool, error) {
	n, err := s.imports.CountDocuments(ctx, bson.M{"_id": id})
	return n > 0, err
}

// MarkImported records a finished archive.
func (s *Store) MarkImported(ctx context.Context, d *ImportDoc) error {
	_, err := s.imports.ReplaceOne(ctx, bson.M{"_id": d.ID}, d, options.Replace().SetUpsert(true))
	return err
}

// Counts returns totals for status.
func (s *Store) Counts(ctx context.Context) (map[string]interface{}, error) {
	photos, err := s.photos.EstimatedDocumentCount(ctx)
	if err != nil {
		return nil, err
	}
	imports, err := s.imports.EstimatedDocumentCount(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{"photos": photos, "archives_imported": imports}
	cur, err := s.photos.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$group", Value: bson.M{
			"_id":    nil,
			"bytes":  bson.M{"$sum": "$size"},
			"noMeta": bson.M{"$sum": bson.M{"$cond": bson.A{"$hasMetadata", 0, 1}}},
		}}},
	})
	if err != nil {
		return nil, err
	}
	var agg []struct {
		Bytes  int64 `bson:"bytes"`
		NoMeta int64 `bson:"noMeta"`
	}
	if err := cur.All(ctx, &agg); err != nil {
		return nil, err
	}
	if len(agg) == 1 {
		out["bytes"] = agg[0].Bytes
		out["without_metadata"] = agg[0].NoMeta
	}
	return out, nil
}
