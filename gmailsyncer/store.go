package gmailsyncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Collection and bucket names.
const (
	CollMessages      = "messages"
	CollSyncState     = "sync_state"
	CollLabels        = "labels"
	CollSkipped       = "sync_skipped" // messages given up on after repeated permanent failures
	BucketRaw         = "raw"          // full RFC 822 message per Gmail message id
	BucketAttachments = "attachments"  // attachment bytes, deduplicated by sha256
)

// Store persists mail in MongoDB. Message metadata and bodies go in "messages"; raw messages and
// attachment bytes go in GridFS.
type Store struct {
	client      *mongo.Client
	db          *mongo.Database
	messages    *mongo.Collection
	state       *mongo.Collection
	labels      *mongo.Collection
	skipped     *mongo.Collection
	raw         *mongo.GridFSBucket
	attachments *mongo.GridFSBucket
}

// SyncState is the per-account sync bookmark.
type SyncState struct {
	Account          string    `bson:"_id"`
	HistoryID        uint64    `bson:"historyId"`
	BackfillComplete bool      `bson:"backfillComplete"`
	BackfillStartHID uint64    `bson:"backfillStartHistoryId,omitempty"`
	LastSyncAt       time.Time `bson:"lastSyncAt,omitempty"`
	LastError        string    `bson:"lastError,omitempty"`
}

// MessageDoc is the stored form of one Gmail message.
type MessageDoc struct {
	ID            string        `bson:"_id"` // DocID(account, gmailId)
	GmailID       string        `bson:"gmailId"`
	Account       string        `bson:"account"`
	ThreadID      string        `bson:"threadId"`
	LabelIDs      []string      `bson:"labelIds"`
	HistoryID     int64         `bson:"historyId"`
	InternalDate  time.Time     `bson:"internalDate"`
	SizeEstimate  int64         `bson:"sizeEstimate"`
	RawSize       int64         `bson:"rawSize"`
	Subject       string        `bson:"subject"`
	From          []Address     `bson:"from,omitempty"`
	To            []Address     `bson:"to,omitempty"`
	Cc            []Address     `bson:"cc,omitempty"`
	Bcc           []Address     `bson:"bcc,omitempty"`
	ReplyTo       []Address     `bson:"replyTo,omitempty"`
	Date          time.Time     `bson:"date,omitempty"`
	MessageID     string        `bson:"messageId,omitempty"`
	InReplyTo     []string      `bson:"inReplyTo,omitempty"`
	References    []string      `bson:"references,omitempty"`
	Headers       []HeaderField `bson:"headers"`
	TextBody      string        `bson:"textBody,omitempty"`
	HTMLBody      string        `bson:"htmlBody,omitempty"`
	BodyTruncated bool          `bson:"bodyTruncated,omitempty"`
	Attachments   []Attachment  `bson:"attachments,omitempty"`
	ParseErrors   []string      `bson:"parseErrors,omitempty"`
	Deleted       bool          `bson:"deleted"`
	DeletedAt     *time.Time    `bson:"deletedAt,omitempty"`
	SyncedAt      time.Time     `bson:"syncedAt"`
}

// OpenStore connects to Mongo and makes sure indexes exist.
func OpenStore(ctx context.Context, uri, database string) (*Store, error) {
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx, nil); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, fmt.Errorf("connecting to mongo: %w", err)
	}
	db := client.Database(database)
	s := &Store{
		client:      client,
		db:          db,
		messages:    db.Collection(CollMessages),
		state:       db.Collection(CollSyncState),
		labels:      db.Collection(CollLabels),
		skipped:     db.Collection(CollSkipped),
		raw:         db.GridFSBucket(options.GridFSBucket().SetName(BucketRaw)),
		attachments: db.GridFSBucket(options.GridFSBucket().SetName(BucketAttachments)),
	}
	if err := s.migrateLegacyIDs(ctx); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	if err := s.ensureIndexes(ctx); err != nil {
		_ = client.Disconnect(context.Background())
		return nil, err
	}
	return s, nil
}

func (s *Store) ensureIndexes(ctx context.Context) error {
	_, err := s.messages.Indexes().CreateMany(ctx, []mongo.IndexModel{
		// Per-account access paths (sync, status counts, per-mailbox browsing).
		{
			Keys:    bson.D{{Key: "account", Value: 1}, {Key: "gmailId", Value: 1}},
			Options: options.Index().SetUnique(true),
		},
		{Keys: bson.D{{Key: "account", Value: 1}, {Key: "internalDate", Value: -1}}},
		{Keys: bson.D{{Key: "account", Value: 1}, {Key: "threadId", Value: 1}}},
		{Keys: bson.D{{Key: "account", Value: 1}, {Key: "labelIds", Value: 1}}},
		{Keys: bson.D{{Key: "account", Value: 1}, {Key: "deleted", Value: 1}}},
		// Cross-account queries (the AI side asks about people and threads regardless of mailbox).
		{Keys: bson.D{{Key: "internalDate", Value: -1}}},
		{Keys: bson.D{{Key: "from.address", Value: 1}, {Key: "internalDate", Value: -1}}},
		{Keys: bson.D{{Key: "to.address", Value: 1}, {Key: "internalDate", Value: -1}}},
		{Keys: bson.D{{Key: "cc.address", Value: 1}, {Key: "internalDate", Value: -1}}},
		{Keys: bson.D{{Key: "cc.address", Value: 1}}},
		{Keys: bson.D{{Key: "messageId", Value: 1}}},
		{Keys: bson.D{{Key: "attachments.sha256", Value: 1}}},
	})
	if err != nil {
		return fmt.Errorf("creating indexes: %w", err)
	}
	if _, err := s.labels.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "account", Value: 1}}}); err != nil {
		return fmt.Errorf("creating indexes: %w", err)
	}
	// GridFSBucket lazily creates its indexes on the first write, and that path is not safe for
	// concurrent use. Do one write per bucket now, before any workers start.
	for _, b := range []*mongo.GridFSBucket{s.raw, s.attachments} {
		const warmupID = "__warmup__"
		if err := upload(ctx, b, warmupID, warmupID, nil); err != nil &&
			!mongo.IsDuplicateKeyError(err) {
			return fmt.Errorf("initializing gridfs: %w", err)
		}
		if err := b.Delete(ctx, warmupID); err != nil && !errors.Is(err, mongo.ErrFileNotFound) {
			return fmt.Errorf("initializing gridfs: %w", err)
		}
	}
	return nil
}

// Close disconnects from Mongo.
func (s *Store) Close(ctx context.Context) error {
	return s.client.Disconnect(ctx)
}

// Database returns the underlying database (for stats and tests).
func (s *Store) Database() *mongo.Database { return s.db }

// DocID is the Mongo _id for a Gmail message: Gmail ids are only unique within one mailbox, so
// the account is part of the key. The same id is used for the raw message in GridFS.
func DocID(account, gmailID string) string { return account + "/" + gmailID }

// ExistingIDs returns which of the Gmail ids are already stored for account.
func (s *Store) ExistingIDs(ctx context.Context, account string, ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	cur, err := s.messages.Find(ctx, bson.M{"account": account, "gmailId": bson.M{"$in": ids}},
		options.Find().SetProjection(bson.M{"gmailId": 1}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var d struct {
			GmailID string `bson:"gmailId"`
		}
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		out[d.GmailID] = true
	}
	return out, cur.Err()
}

// SaveMessage stores the raw message and attachments in GridFS, then upserts the message document.
// It is idempotent: re-saving a message replaces it.
func (s *Store) SaveMessage(ctx context.Context, account string, m *RawMessage, pm *ParsedMessage) error {
	// Raw message, keyed by Gmail id so retries overwrite instead of orphaning files.
	id := DocID(account, m.ID)
	if err := s.raw.Delete(ctx, id); err != nil && !errors.Is(err, mongo.ErrFileNotFound) {
		return fmt.Errorf("replacing raw %s: %w", m.ID, err)
	}
	err := upload(ctx, s.raw, id, m.ID+".eml", m.Raw, options.GridFSUpload().SetMetadata(bson.M{
		"account": account, "gmailId": m.ID, "threadId": m.ThreadID, "contentType": "message/rfc822",
	}))
	if err != nil {
		return fmt.Errorf("uploading raw %s: %w", m.ID, err)
	}

	for i := range pm.Attachments {
		if err := s.putAttachment(ctx, &pm.Attachments[i]); err != nil {
			return fmt.Errorf("uploading attachment %s of %s: %w", pm.Attachments[i].PartPath, m.ID, err)
		}
	}

	doc := MessageDoc{
		ID:            id,
		GmailID:       m.ID,
		Account:       account,
		ThreadID:      m.ThreadID,
		LabelIDs:      nonNil(m.LabelIDs),
		HistoryID:     int64(m.HistoryID), //nolint:gosec
		InternalDate:  time.UnixMilli(m.InternalDate).UTC(),
		SizeEstimate:  m.SizeEstimate,
		RawSize:       int64(len(m.Raw)),
		Subject:       pm.Subject,
		From:          pm.From,
		To:            pm.To,
		Cc:            pm.Cc,
		Bcc:           pm.Bcc,
		ReplyTo:       pm.ReplyTo,
		Date:          pm.Date,
		MessageID:     pm.MessageID,
		InReplyTo:     pm.InReplyTo,
		References:    pm.References,
		Headers:       pm.Headers,
		TextBody:      pm.TextBody,
		HTMLBody:      pm.HTMLBody,
		BodyTruncated: pm.BodyTruncated,
		Attachments:   pm.Attachments,
		ParseErrors:   pm.ParseErrors,
		SyncedAt:      time.Now().UTC(),
	}
	_, err = s.messages.ReplaceOne(ctx, bson.M{"_id": id}, doc, options.Replace().SetUpsert(true))
	return err
}

// putAttachment uploads attachment bytes under _id = sha256, skipping ones already stored.
func (s *Store) putAttachment(ctx context.Context, a *Attachment) error {
	n, err := s.attachments.GetFilesCollection().CountDocuments(ctx, bson.M{"_id": a.SHA256})
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	err = upload(ctx, s.attachments, a.SHA256, a.Filename, a.Data,
		options.GridFSUpload().SetMetadata(bson.M{"contentType": a.ContentType}))
	if mongo.IsDuplicateKeyError(err) {
		return nil // another worker stored the same bytes concurrently
	}
	return err
}

// upload writes data to GridFS. GridFSBucket.UploadFromStream* share one read buffer per bucket and
// are not safe for concurrent use, so we drive an upload stream directly.
func upload(ctx context.Context, b *mongo.GridFSBucket, id any, name string, data []byte,
	opts ...options.Lister[options.GridFSUploadOptions],
) error {
	us, err := b.OpenUploadStreamWithID(ctx, id, name, opts...)
	if err != nil {
		return err
	}
	if _, err := us.Write(data); err != nil {
		_ = us.Abort()
		return err
	}
	return us.Close()
}

// ReadAttachment returns attachment bytes by sha256.
func (s *Store) ReadAttachment(ctx context.Context, sha string) ([]byte, error) {
	var buf bytes.Buffer
	_, err := s.attachments.DownloadToStream(ctx, sha, &buf)
	return buf.Bytes(), err
}

// ReadRaw returns the raw RFC 822 bytes of a message.
func (s *Store) ReadRaw(ctx context.Context, account, gmailID string) ([]byte, error) {
	var buf bytes.Buffer
	_, err := s.raw.DownloadToStream(ctx, DocID(account, gmailID), &buf)
	return buf.Bytes(), err
}

// RecordSkipped notes a message the syncer gave up on, so later passes
// don't retry it and someone can look at why.
func (s *Store) RecordSkipped(ctx context.Context, account, gmailID, reason string, attempts int) error {
	_, err := s.skipped.ReplaceOne(ctx, bson.M{"_id": DocID(account, gmailID)}, bson.M{
		"account": account, "gmailId": gmailID, "reason": reason, "attempts": attempts, "at": time.Now().UTC(),
	}, options.Replace().SetUpsert(true))
	return err
}

// SkippedIDs returns the Gmail ids RecordSkipped has noted for account.
func (s *Store) SkippedIDs(ctx context.Context, account string) (map[string]bool, error) {
	cur, err := s.skipped.Find(ctx, bson.M{"account": account}, options.Find().SetProjection(bson.M{"gmailId": 1}))
	if err != nil {
		return nil, err
	}
	var docs []struct {
		GmailID string `bson:"gmailId"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(docs))
	for _, d := range docs {
		out[d.GmailID] = true
	}
	return out, nil
}

// MarkDeleted flags a message as deleted in Gmail. Content is kept.
func (s *Store) MarkDeleted(ctx context.Context, account, gmailID string) error {
	now := time.Now().UTC()
	_, err := s.messages.UpdateOne(ctx, bson.M{"_id": DocID(account, gmailID), "deleted": false},
		bson.M{"$set": bson.M{"deleted": true, "deletedAt": now}})
	return err
}

// SetLabels updates a message's labels. It reports whether the message exists.
func (s *Store) SetLabels(ctx context.Context, account, gmailID string, labels []string) (bool, error) {
	res, err := s.messages.UpdateOne(ctx, bson.M{"_id": DocID(account, gmailID)}, bson.M{"$set": bson.M{"labelIds": nonNil(labels)}})
	if err != nil {
		return false, err
	}
	return res.MatchedCount > 0, nil
}

// SaveLabels replaces the stored label list for an account.
func (s *Store) SaveLabels(ctx context.Context, account string, labels []Label) error {
	for _, l := range labels {
		key := account + "/" + l.ID
		_, err := s.labels.ReplaceOne(ctx, bson.M{"_id": key},
			bson.M{"_id": key, "account": account, "labelId": l.ID, "name": l.Name, "type": l.Type},
			options.Replace().SetUpsert(true))
		if err != nil {
			return err
		}
	}
	return nil
}

// LoadState returns the sync state for an account, or nil if there is none.
func (s *Store) LoadState(ctx context.Context, account string) (*SyncState, error) {
	var st SyncState
	err := s.state.FindOne(ctx, bson.M{"_id": account}).Decode(&st)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// SaveState writes the sync state.
func (s *Store) SaveState(ctx context.Context, st *SyncState) error {
	_, err := s.state.ReplaceOne(ctx, bson.M{"_id": st.Account}, st, options.Replace().SetUpsert(true))
	return err
}

// Counts returns simple totals for status reporting.
func (s *Store) Counts(ctx context.Context, account string) (map[string]any, error) {
	msgs, err := s.messages.CountDocuments(ctx, bson.M{"account": account})
	if err != nil {
		return nil, err
	}
	deleted, err := s.messages.CountDocuments(ctx, bson.M{"account": account, "deleted": true})
	if err != nil {
		return nil, err
	}
	atts, err := s.attachments.GetFilesCollection().EstimatedDocumentCount(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"messages": msgs, "deleted_messages": deleted, "attachment_files": atts}, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// migrateLegacyIDs converts messages stored by the first version, which used the bare Gmail id as
// _id, to the account-scoped DocID. It moves the raw GridFS file too. Safe to rerun.
func (s *Store) migrateLegacyIDs(ctx context.Context) error {
	cur, err := s.messages.Find(ctx, bson.M{"gmailId": bson.M{"$exists": false}})
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	rawFiles := s.raw.GetFilesCollection()
	rawChunks := s.raw.GetChunksCollection()
	for cur.Next(ctx) {
		var doc bson.M
		if err := cur.Decode(&doc); err != nil {
			return err
		}
		oldID, _ := doc["_id"].(string)
		account, _ := doc["account"].(string)
		if oldID == "" || account == "" {
			continue
		}
		newID := DocID(account, oldID)

		var file bson.M
		err := rawFiles.FindOne(ctx, bson.M{"_id": oldID}).Decode(&file)
		switch {
		case err == nil:
			if _, err := rawChunks.UpdateMany(ctx, bson.M{"files_id": oldID}, bson.M{"$set": bson.M{"files_id": newID}}); err != nil {
				return fmt.Errorf("migrating raw %s: %w", oldID, err)
			}
			file["_id"] = newID
			if _, err := rawFiles.InsertOne(ctx, file); err != nil && !mongo.IsDuplicateKeyError(err) {
				return fmt.Errorf("migrating raw %s: %w", oldID, err)
			}
			if _, err := rawFiles.DeleteOne(ctx, bson.M{"_id": oldID}); err != nil {
				return err
			}
		case !errors.Is(err, mongo.ErrNoDocuments):
			return err
		}

		doc["_id"] = newID
		doc["gmailId"] = oldID
		if _, err := s.messages.ReplaceOne(ctx, bson.M{"_id": newID}, doc, options.Replace().SetUpsert(true)); err != nil {
			return fmt.Errorf("migrating message %s: %w", oldID, err)
		}
		if _, err := s.messages.DeleteOne(ctx, bson.M{"_id": oldID}); err != nil {
			return err
		}
	}
	return cur.Err()
}
