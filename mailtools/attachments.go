package mailtools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.viam.com/rdk/logging"

	"github.com/viam-modules/chat-agent/agent"
	"github.com/viam-modules/chat-agent/agent/llm"
)

// Attachment text lives in the attachment_text collection, keyed by the
// attachment's sha256 (the same _id gmail-syncer uses in GridFS), with a
// text index so search_mail finds mail by what its attachments say.

const (
	// AttachmentTextColl caches extracted attachment text.
	AttachmentTextColl = "attachment_text"
	// AttachmentTextIndex is the full-text index on it.
	AttachmentTextIndex = "attachment_text_search"
	// extractVersion bumps when extraction improves. Failed extractions
	// older than it are retried; successful ones are kept back to
	// minOKVersion.
	extractVersion = 2 // 2: HEIC photos
	minOKVersion   = 1
	// maxStoredText caps the text kept per attachment (Mongo docs max 16 MB).
	maxStoredText = 2 << 20
	// maxAttachmentBytes: larger attachments are not extracted.
	maxAttachmentBytes = 64 << 20
)

type attText struct {
	ID          string    `bson:"_id"`
	Filename    string    `bson:"filename,omitempty"`
	ContentType string    `bson:"contentType,omitempty"`
	Text        string    `bson:"text"`
	Method      string    `bson:"method,omitempty"`
	Pages       int       `bson:"pages,omitempty"`
	Error       string    `bson:"error,omitempty"`
	OCR         bool      `bson:"ocr"` // OCR was allowed when extracting
	Version     int       `bson:"version"`
	ExtractedAt time.Time `bson:"extractedAt"`
}

// Attachments reads and indexes attachment text for the mail tools.
type Attachments struct {
	Files  *mongo.GridFSBucket // gmail-syncer's "attachments" bucket
	Text   *mongo.Collection   // attachment_text
	State  *mongo.Collection   // progress of the background indexer
	OCR    bool
	Logger logging.Logger

	mu       sync.Mutex
	inflight map[string]*inflight
	stats    IndexStats
}

type inflight struct {
	done chan struct{}
	res  *attText
	err  error
}

// IndexStats is the background indexer's progress (status DoCommand).
type IndexStats struct {
	Running    bool   `json:"running"`
	Extracted  int    `json:"extracted"`
	Failed     int    `json:"failed"`
	Skipped    int    `json:"skipped"`
	OldestDone string `json:"oldest_done,omitempty"` // RFC 3339
	NewestDone string `json:"newest_done,omitempty"`
	BackfillOK bool   `json:"backfill_done"`
	LastError  string `json:"last_error,omitempty"`
}

// NewAttachments wires the collections in db.
func NewAttachments(db *mongo.Database, ocr bool, logger logging.Logger) *Attachments {
	return &Attachments{
		Files:  db.GridFSBucket(options.GridFSBucket().SetName("attachments")),
		Text:   db.Collection(AttachmentTextColl),
		State:  db.Collection(AttachmentTextColl + "_state"),
		OCR:    ocr,
		Logger: logger,
	}
}

// EnsureIndex creates the text index on attachment_text.
func (a *Attachments) EnsureIndex(ctx context.Context) error {
	if has, err := hasTextIndex(ctx, a.Text); err != nil || has {
		return err
	}
	_, err := a.Text.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "filename", Value: "text"}, {Key: "text", Value: "text"}},
		Options: options.Index().SetName(AttachmentTextIndex).
			SetWeights(bson.D{{Key: "filename", Value: 3}, {Key: "text", Value: 1}}).
			SetDefaultLanguage("english").SetLanguageOverride("no_language_field"),
	})
	return err
}

// Stats returns the indexer progress.
func (a *Attachments) Stats() IndexStats {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stats
}

// Get returns an attachment's text, extracting and caching it if needed.
// Concurrent calls for the same attachment share one extraction.
func (a *Attachments) Get(ctx context.Context, sha, filename, contentType string, allowOCR bool) (*attText, error) {
	var cached attText
	err := a.Text.FindOne(ctx, bson.M{"_id": sha}).Decode(&cached)
	if err == nil && cacheOK(&cached) && (cached.OCR || !allowOCR || cached.Method == "ocr" || !needsOCR(&cached, contentType, filename)) {
		return &cached, nil
	}
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, err
	}

	a.mu.Lock()
	if a.inflight == nil {
		a.inflight = map[string]*inflight{}
	}
	if f, ok := a.inflight[sha]; ok {
		a.mu.Unlock()
		select {
		case <-f.done:
			return f.res, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &inflight{done: make(chan struct{})}
	a.inflight[sha] = f
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.inflight, sha)
		a.mu.Unlock()
		close(f.done)
	}()
	f.res, f.err = a.extract(ctx, sha, filename, contentType, allowOCR)
	return f.res, f.err
}

func cacheOK(t *attText) bool {
	return t.Version >= extractVersion || (t.Error == "" && t.Version >= minOKVersion)
}

// cacheOKFilter matches attachment_text docs that need no redo (see cacheOK).
func cacheOKFilter() bson.M {
	return bson.M{"$or": bson.A{
		bson.M{"version": bson.M{"$gte": extractVersion}},
		bson.M{"version": bson.M{"$gte": minOKVersion}, "error": bson.M{"$exists": false}},
	}}
}

// needsOCR: a cached non-OCR result that came out (nearly) empty for a
// type OCR could help with.
func needsOCR(t *attText, contentType, filename string) bool {
	k := AttachmentKind(contentType, filename)
	if k != "pdf" && k != "image" {
		return false
	}
	return letters(t.Text) < minTextPerPage*max(t.Pages, 1)
}

func (a *Attachments) extract(ctx context.Context, sha, filename, contentType string, allowOCR bool) (*attText, error) {
	doc := &attText{ID: sha, Filename: filename, ContentType: contentType, OCR: allowOCR, Version: extractVersion, ExtractedAt: time.Now().UTC()}
	data, err := a.download(ctx, sha)
	if err != nil {
		return nil, err
	}
	ex, err := Extract(ctx, data, contentType, filename, ExtractOptions{OCR: allowOCR})
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		doc.Error = err.Error()
	} else {
		doc.Text, doc.Method, doc.Pages = ex.Text, ex.Method, ex.Pages
		if len(doc.Text) > maxStoredText {
			doc.Text = strings.ToValidUTF8(doc.Text[:maxStoredText], "")
		}
	}
	if _, err := a.Text.ReplaceOne(ctx, bson.M{"_id": sha}, doc, options.Replace().SetUpsert(true)); err != nil {
		return nil, err
	}
	return doc, nil
}

func (a *Attachments) download(ctx context.Context, sha string) ([]byte, error) {
	var f struct {
		Length int64 `bson:"length"`
	}
	if err := a.Files.GetFilesCollection().FindOne(ctx, bson.M{"_id": sha}).Decode(&f); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, errors.New("attachment bytes are not in the archive")
		}
		return nil, err
	}
	if f.Length > maxAttachmentBytes {
		return nil, fmt.Errorf("attachment is too large to read (%d MB)", f.Length>>20)
	}
	var buf bytes.Buffer
	if _, err := a.Files.DownloadToStream(ctx, sha, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- tools ----

func (m *Mail) attachmentTool() *agent.Tool {
	return &agent.Tool{
		Def: llm.Tool{
			Name: "read_attachment",
			Description: "Read the text of an email attachment (PDF, scanned PDF or image via OCR, Word, Excel, PowerPoint, text, " +
				"forwarded email). Give the message id and which attachment: its number from read_message or its file name. " +
				"Long documents come back in parts; pass offset to read further.",
			Parameters: agent.Object(map[string]any{
				"id":         agent.String("message id"),
				"attachment": agent.String("attachment number (1, 2, ...) as listed by read_message, or (part of) its file name"),
				"offset":     agent.Integer("character offset to start from, for long documents (default 0)"),
			}, "id", "attachment"),
		},
		ReadOnly: true,
		Run:      m.readAttachment,
	}
}

// readAttachmentChunk is how much text read_attachment returns per call.
const readAttachmentChunk = 60000

func (m *Mail) readAttachment(ctx context.Context, args string) (string, error) {
	var a struct {
		ID         string
		Attachment any
		Offset     int
	}
	if err := llm.ParseArgs(args, &a); err != nil {
		return "", err
	}
	d, err := m.get(ctx, a.ID)
	if err != nil {
		return "", err
	}
	atts := d.listedAttachments()
	if len(atts) == 0 {
		return "", errors.New("that message has no attachments")
	}
	pick, err := pickAttachment(atts, fmt.Sprint(a.Attachment))
	if err != nil {
		return "", err
	}
	if m.Atts == nil {
		return "", errors.New("attachment reading is not configured")
	}
	t, err := m.Atts.Get(ctx, pick.SHA256, pick.Filename, pick.MimeType, true)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Attachment %q (%s, %d bytes) of message %s (%s, %q)\n", pick.Filename, pick.MimeType, pick.Size, d.ID, d.when().Format("2006-01-02"), d.Subject)
	if t.Error != "" {
		fmt.Fprintf(&b, "Could not read it: %s\n", t.Error)
		return b.String(), nil
	}
	if t.Method != "" {
		fmt.Fprintf(&b, "Extracted with %s", t.Method)
		if t.Pages > 0 {
			fmt.Fprintf(&b, ", %d pages", t.Pages)
		}
		b.WriteString(".\n")
	}
	text := t.Text
	if strings.TrimSpace(text) == "" {
		b.WriteString("(no text found)\n")
		return b.String(), nil
	}
	off := min(max(a.Offset, 0), len(text))
	end := min(off+readAttachmentChunk, len(text))
	for end < len(text) && !utf8Start(text[end]) {
		end++
	}
	for off > 0 && off < len(text) && !utf8Start(text[off]) {
		off++
	}
	if off > 0 || end < len(text) {
		fmt.Fprintf(&b, "Characters %d-%d of %d.", off, end, len(text))
		if end < len(text) {
			fmt.Fprintf(&b, " Call again with offset=%d for more.", end)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	b.WriteString(text[off:end])
	return b.String(), nil
}

func utf8Start(c byte) bool { return c&0xC0 != 0x80 }

type listedAtt struct {
	N        int
	Filename string
	MimeType string
	Size     int64
	SHA256   string
}

// listedAttachments are the attachments worth showing: named files and
// non-image parts, deduplicated by content. Inline signature images are
// dropped.
func (d *mailDoc) listedAttachments() []listedAtt {
	var out []listedAtt
	seen := map[string]bool{}
	for _, at := range d.Attachments {
		if at.SHA256 == "" || seen[at.SHA256] {
			continue
		}
		kind := AttachmentKind(at.MimeType, at.Filename)
		if kind == "" && at.Filename == "" {
			continue
		}
		// Small images are logos and signatures. Large ones are kept even
		// when inline: pasted screenshots and scans often hold the facts.
		if kind == "image" && at.Size < bigImage && (at.ContentID != "" || reInlineImage.MatchString(at.Filename) || at.Size < 30000) {
			continue
		}
		seen[at.SHA256] = true
		name := at.Filename
		if name == "" {
			name = "(unnamed " + at.MimeType + ")"
		}
		out = append(out, listedAtt{N: len(out) + 1, Filename: name, MimeType: at.MimeType, Size: at.Size, SHA256: at.SHA256})
	}
	return out
}

// bigImage: images at least this large are listed even when inline, and
// OCRed by the background indexer (screenshots, scans, photos of documents).
const bigImage = 150 << 10

var reInlineImage = regexp.MustCompile(`(?i)^(image\d+|outlook-.*|~wrd\d+)\.(png|jpe?g|gif)$`)

func pickAttachment(atts []listedAtt, sel string) (listedAtt, error) {
	sel = strings.TrimSpace(sel)
	if n, err := strconv.Atoi(strings.TrimSuffix(sel, ".0")); err == nil {
		if n >= 1 && n <= len(atts) {
			return atts[n-1], nil
		}
		return listedAtt{}, fmt.Errorf("attachment %d does not exist; the message has %d", n, len(atts))
	}
	low := strings.ToLower(sel)
	for _, at := range atts {
		if strings.ToLower(at.Filename) == low {
			return at, nil
		}
	}
	for _, at := range atts {
		if strings.Contains(strings.ToLower(at.Filename), low) {
			return at, nil
		}
	}
	var names []string
	for _, at := range atts {
		names = append(names, fmt.Sprintf("%d: %s", at.N, at.Filename))
	}
	return listedAtt{}, fmt.Errorf("no attachment matches %q; have %s", sel, strings.Join(names, "; "))
}

// searchAttachments finds messages whose attachments match query, using
// the attachment_text index. filter is the message filter search_mail
// built (dates, sender, ...).
func (m *Mail) searchAttachments(ctx context.Context, query string, filter bson.M, limit int) (string, error) {
	if m.Atts == nil {
		return "", nil
	}
	cur, err := m.Atts.Text.Find(ctx, bson.M{"$text": bson.M{"$search": query}, "text": bson.M{"$ne": ""}},
		options.Find().
			SetProjection(bson.M{"text": 1, "filename": 1, "score": bson.M{"$meta": "textScore"}}).
			SetSort(bson.D{{Key: "score", Value: bson.M{"$meta": "textScore"}}}).
			SetLimit(int64(limit*4)))
	if err != nil {
		var ce mongo.CommandError
		if errors.As(err, &ce) && strings.Contains(ce.Message, "text index") {
			return "", nil
		}
		return "", err
	}
	var hits []attText
	if err := cur.All(ctx, &hits); err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "", nil
	}
	var b strings.Builder
	n := 0
	for _, h := range hits {
		if n >= limit {
			break
		}
		q := bson.M{}
		for k, v := range filter {
			if k != "$text" {
				q[k] = v
			}
		}
		q["attachments.sha256"] = h.ID
		var d mailDoc
		err := m.Messages.FindOne(ctx, q, options.FindOne().
			SetProjection(bson.M{"internalDate": 1, "date": 1, "subject": 1, "from": 1, "attachments": 1}).
			SetSort(bson.D{{Key: "internalDate", Value: -1}})).Decode(&d)
		if err != nil {
			continue
		}
		name := h.Filename
		for _, at := range d.listedAttachments() {
			if at.SHA256 == h.ID {
				name = fmt.Sprintf("#%d %s", at.N, at.Filename)
			}
		}
		if n == 0 {
			b.WriteString("\nMatches inside attachments (read with read_attachment):\n")
		}
		n++
		fmt.Fprintf(&b, "- id=%s | %s | from %s | %s | attachment %s | %s\n",
			d.ID, d.when().Format("2006-01-02"), addrs(d.From), d.Subject, name, snippet(matchContext(h.Text, query, 300), 300))
	}
	return b.String(), nil
}

// matchContext returns the part of text around the first query word found.
func matchContext(text, query string, n int) string {
	low := strings.ToLower(text)
	best := -1
	for _, w := range strings.Fields(strings.ToLower(strings.NewReplacer(`"`, " ", "-", " ").Replace(query))) {
		if len(w) < 3 {
			continue
		}
		if i := strings.Index(low, w); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best < 0 {
		return text
	}
	start := max(best-n/3, 0)
	for start > 0 && !utf8Start(text[start]) {
		start--
	}
	return "…" + text[start:]
}

// ---- background indexer ----

// indexableKinds are extracted in the background. Images are OCRed in the
// background only when large (see bigImage), and otherwise on demand.
var indexableKinds = map[string]bool{"pdf": true, "docx": true, "xlsx": true, "pptx": true, "text": true, "html": true, "eml": true}

// indexerStateID names the progress doc; a new id re-walks all mail (already
// extracted attachments are skipped), e.g. when new kinds become indexable.
const indexerStateID = "indexer-v2"

type indexState struct {
	ID         string    `bson:"_id"`
	OldestDone time.Time `bson:"oldestDone"`
	NewestDone time.Time `bson:"newestDone"`
	BackfillOK bool      `bson:"backfillDone"`
}

// RunIndexer extracts attachment text for all mail, newest first, then
// keeps up with new mail. workers extractions run at once.
func (m *Mail) RunIndexer(ctx context.Context, workers int) {
	a := m.Atts
	if workers <= 0 {
		workers = 4
	}
	if err := EnsureExtractTools(ctx); autoInstallTools && err != nil {
		a.Logger.Warnf("attachment text: %v", err)
	}
	if err := a.EnsureIndex(ctx); err != nil {
		a.Logger.Warnf("attachment text index: %v", err)
	}
	var st indexState
	_ = a.State.FindOne(ctx, bson.M{"_id": indexerStateID}).Decode(&st)
	st.ID = indexerStateID
	a.mu.Lock()
	a.stats.Running = true
	a.stats.OldestDone, a.stats.NewestDone, a.stats.BackfillOK = fmtTime(st.OldestDone), fmtTime(st.NewestDone), st.BackfillOK
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.stats.Running = false
		a.mu.Unlock()
	}()

	jobs := make(chan listedAtt)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				t, err := a.Get(ctx, j.SHA256, j.Filename, j.MimeType, a.OCR)
				a.mu.Lock()
				switch {
				case err != nil:
					a.stats.Failed++
					a.stats.LastError = err.Error()
				case t.Error != "":
					a.stats.Failed++
					a.stats.LastError = j.Filename + ": " + t.Error
				default:
					a.stats.Extracted++
				}
				a.mu.Unlock()
			}
		}()
	}
	defer func() {
		close(jobs)
		wg.Wait()
	}()

	save := func() {
		a.mu.Lock()
		a.stats.OldestDone, a.stats.NewestDone, a.stats.BackfillOK = fmtTime(st.OldestDone), fmtTime(st.NewestDone), st.BackfillOK
		a.mu.Unlock()
		_, _ = a.State.ReplaceOne(ctx, bson.M{"_id": st.ID}, st, options.Replace().SetUpsert(true))
	}
	// Redo extractions that failed under an older extractor (e.g. HEIC
	// before version 2), including ones in mail already walked.
	if err := a.retryStale(ctx, jobs); err != nil {
		m.indexErr(err)
	}
	for ctx.Err() == nil {
		// New mail since the newest done (or everything, the first time).
		if !st.NewestDone.IsZero() {
			last, err := m.indexRange(ctx, jobs, bson.M{"$gt": st.NewestDone}, 1)
			if err != nil {
				m.indexErr(err)
			} else if !last.IsZero() {
				st.NewestDone = last
				save()
			}
		}
		if !st.BackfillOK {
			r := bson.M{}
			if !st.OldestDone.IsZero() {
				r["$lt"] = st.OldestDone
			}
			// one page at a time, so progress is saved and new mail is not starved
			last, err := m.indexPage(ctx, jobs, r, -1, 2000, func(t time.Time) {
				if st.NewestDone.IsZero() {
					st.NewestDone = t
				}
			})
			if err != nil {
				m.indexErr(err)
			} else if last.IsZero() {
				st.BackfillOK = true
				save()
			} else {
				st.OldestDone = last
				save()
				continue
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Minute):
		}
	}
}

func (a *Attachments) retryStale(ctx context.Context, jobs chan<- listedAtt) error {
	cur, err := a.Text.Find(ctx, bson.M{"$nor": bson.A{cacheOKFilter()}},
		options.Find().SetProjection(bson.M{"filename": 1, "contentType": 1}))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var t attText
		if err := cur.Decode(&t); err != nil {
			continue
		}
		select {
		case jobs <- listedAtt{Filename: t.Filename, MimeType: t.ContentType, SHA256: t.ID}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return cur.Err()
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (m *Mail) indexErr(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	m.Atts.mu.Lock()
	m.Atts.stats.LastError = err.Error()
	m.Atts.mu.Unlock()
	m.Atts.Logger.Warnf("attachment indexer: %v", err)
	time.Sleep(time.Minute)
}

func (m *Mail) indexRange(ctx context.Context, jobs chan<- listedAtt, dates bson.M, dir int) (time.Time, error) {
	var newest time.Time
	for {
		last, err := m.indexPage(ctx, jobs, dates, dir, 2000, nil)
		if err != nil || last.IsZero() {
			return newest, err
		}
		newest = last
		dates = bson.M{"$gt": last}
	}
}

// indexPage queues one page of messages (by internalDate in dir order)
// and returns the last date seen, or zero when there were none.
func (m *Mail) indexPage(ctx context.Context, jobs chan<- listedAtt, dates bson.M, dir int, n int64, first func(time.Time)) (time.Time, error) {
	q := bson.M{"attachments": bson.M{"$elemMatch": bson.M{"$or": bson.A{
		bson.M{"contentType": bson.M{"$not": bson.Regex{Pattern: "^image/"}}},
		bson.M{"size": bson.M{"$gte": bigImage}},
	}}}}
	if len(dates) > 0 {
		q["internalDate"] = dates
	}
	cur, err := m.Messages.Find(ctx, q, options.Find().
		SetProjection(bson.M{"internalDate": 1, "attachments": 1}).
		SetSort(bson.D{{Key: "internalDate", Value: dir}}).
		SetLimit(n))
	if err != nil {
		return time.Time{}, err
	}
	defer cur.Close(ctx)
	var last time.Time
	for cur.Next(ctx) {
		var d mailDoc
		if err := cur.Decode(&d); err != nil {
			continue
		}
		if last.IsZero() && first != nil {
			first(d.InternalDate)
		}
		last = d.InternalDate
		var cand []listedAtt
		for _, at := range d.listedAttachments() {
			kind := AttachmentKind(at.MimeType, at.Filename)
			if (indexableKinds[kind] || (kind == "image" && m.Atts.OCR && at.Size >= bigImage)) && at.Size <= maxAttachmentBytes {
				cand = append(cand, at)
			}
		}
		if len(cand) == 0 {
			continue
		}
		ids := make(bson.A, len(cand))
		for i, c := range cand {
			ids[i] = c.SHA256
		}
		done := map[string]bool{}
		dc, err := m.Atts.Text.Find(ctx, bson.M{"_id": bson.M{"$in": ids}, "$and": bson.A{cacheOKFilter()}}, options.Find().SetProjection(bson.M{"_id": 1}))
		if err == nil {
			var got []struct {
				ID string `bson:"_id"`
			}
			_ = dc.All(ctx, &got)
			for _, g := range got {
				done[g.ID] = true
			}
		}
		for _, c := range cand {
			if done[c.SHA256] {
				m.Atts.mu.Lock()
				m.Atts.stats.Skipped++
				m.Atts.mu.Unlock()
				continue
			}
			select {
			case jobs <- c:
			case <-ctx.Done():
				return time.Time{}, ctx.Err()
			}
		}
	}
	return last, cur.Err()
}
