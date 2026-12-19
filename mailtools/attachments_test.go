package mailtools

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.viam.com/rdk/logging"

	"github.com/viam-modules/chat-agent/agent"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const docxBody = `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>` +
	`<w:p><w:r><w:t>Garage schedule</w:t></w:r></w:p>` +
	`<w:tbl><w:tr><w:tc><w:p><w:r><w:t>Garage</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>1,250 sq ft</w:t></w:r></w:p></w:tc></w:tr></w:tbl>` +
	`</w:body></w:document>`

func TestExtractOffice(t *testing.T) {
	ctx := context.Background()
	docx := zipOf(t, map[string]string{"word/document.xml": docxBody})
	ex, err := Extract(ctx, docx, "application/octet-stream", "plan.docx", ExtractOptions{})
	if err != nil || ex.Method != "docx" || !strings.Contains(ex.Text, "Garage schedule") || !strings.Contains(ex.Text, "Garage \t1,250 sq ft") {
		t.Fatalf("docx: %+v %v", ex, err)
	}

	xlsx := zipOf(t, map[string]string{
		"xl/sharedStrings.xml":     `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>Room</t></si><si><t>Area</t></si><si><r><t>Gar</t></r><r><t>age</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData><row><c t="s"><v>0</v></c><c t="s"><v>1</v></c></row><row><c t="s"><v>2</v></c><c><v>1250</v></c></row><row><c t="inlineStr"><is><t>Lobby</t></is></c></row></sheetData></worksheet>`,
	})
	ex, err = Extract(ctx, xlsx, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "a.xlsx", ExtractOptions{})
	if err != nil || !strings.Contains(ex.Text, "Room\tArea\nGarage\t1250\nLobby") {
		t.Fatalf("xlsx: %+v %v", ex, err)
	}

	pptx := zipOf(t, map[string]string{
		"ppt/slides/slide2.xml":  `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>Second</a:t></a:r></a:p></p:sld>`,
		"ppt/slides/slide10.xml": `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>Tenth</a:t></a:r></a:p></p:sld>`,
		"ppt/slides/slide1.xml":  `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>First</a:t></a:r></a:p></p:sld>`,
	})
	ex, err = Extract(ctx, pptx, "", "deck.pptx", ExtractOptions{})
	if err != nil || !(strings.Index(ex.Text, "First") < strings.Index(ex.Text, "Second") && strings.Index(ex.Text, "Second") < strings.Index(ex.Text, "Tenth")) {
		t.Fatalf("pptx order: %+v %v", ex, err)
	}

	if _, err := Extract(ctx, []byte("x"), "video/mp4", "a.mp4", ExtractOptions{}); err != ErrUnsupported {
		t.Fatalf("mp4: %v", err)
	}
	ex, err = Extract(ctx, []byte("<p>Hello&amp;bye</p>"), "text/html", "", ExtractOptions{})
	if err != nil || ex.Text != "Hello&bye" {
		t.Fatalf("html: %+v %v", ex, err)
	}
}

// minimalPDF builds a one-page PDF showing text, with a valid xref.
func minimalPDF(text string) []byte {
	stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

func needPdftotext(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext (poppler-utils) not installed")
	}
}

func TestExtractPDF(t *testing.T) {
	needPdftotext(t)
	ex, err := Extract(context.Background(), minimalPDF("The garage is 24 by 40 feet, a total of 960 square feet."), "application/pdf", "survey.pdf", ExtractOptions{})
	if err != nil || ex.Method != "pdftotext" || !strings.Contains(ex.Text, "960 square feet") {
		t.Fatalf("%+v %v", ex, err)
	}
}

func TestAttachmentHelpers(t *testing.T) {
	var d mailDoc
	add := func(name, ct, cid, sha string, size int64) {
		d.Attachments = append(d.Attachments, struct {
			Filename  string `bson:"filename"`
			MimeType  string `bson:"contentType"`
			Size      int64  `bson:"size"`
			ContentID string `bson:"contentId"`
			SHA256    string `bson:"sha256"`
		}{name, ct, size, cid, sha})
	}
	add("image001.jpg", "image/jpeg", "", "s1", 5000)
	add("Survey.pdf", "application/pdf", "", "s2", 100000)
	add("", "message/rfc822", "", "s3", 2000)
	add("Survey copy.pdf", "application/pdf", "", "s2", 100000) // same bytes
	add("photo.jpg", "image/jpeg", "", "s4", 900000)
	add("", "text/x-watch-html", "", "s5", 100)
	add("ABC.png", "image/png", "<cid1>", "s6", 2763412) // pasted screenshot
	atts := d.listedAttachments()
	if len(atts) != 4 || atts[3].Filename != "ABC.png" || atts[0].Filename != "Survey.pdf" || atts[1].Filename != "(unnamed message/rfc822)" || atts[2].Filename != "photo.jpg" {
		t.Fatalf("%+v", atts)
	}
	if a, err := pickAttachment(atts, "1"); err != nil || a.SHA256 != "s2" {
		t.Fatal(a, err)
	}
	if a, err := pickAttachment(atts, "photo"); err != nil || a.SHA256 != "s4" {
		t.Fatal(a, err)
	}
	if _, err := pickAttachment(atts, "9"); err == nil {
		t.Fatal("picked a missing attachment")
	}
	if got := matchContext(strings.Repeat("x ", 500)+"the garage is big", "garage size", 60); !strings.HasPrefix(got, "…") || !strings.Contains(got, "garage is big") {
		t.Fatalf("%q", got)
	}
}

func TestAttachmentTools(t *testing.T) {
	needPdftotext(t)
	client, db := testMongo(t)
	ctx := context.Background()
	coll := client.Database(db).Collection("messages")
	seed(t, coll)

	pdf := minimalPDF("Parking garage: 8 spaces, 3,100 square feet on the ground floor.")
	sum := sha256.Sum256(pdf)
	sha := hex.EncodeToString(sum[:])
	atts := NewAttachments(client.Database(db), false, logging.NewTestLogger(t))
	up, err := atts.Files.OpenUploadStreamWithID(ctx, sha, "Survey.pdf")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = up.Write(pdf)
	if err := up.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = coll.InsertOne(ctx, bson.M{"_id": "me@x.com/9", "account": "me@x.com", "threadId": "t9", "labelIds": bson.A{"INBOX"},
		"internalDate": day("2026-03-06 10:00"), "subject": "Update on the building",
		"from": bson.A{bson.M{"name": "Board", "address": "board@bldg.com"}}, "textBody": "See the attached report.",
		"attachments": bson.A{
			bson.M{"filename": "image001.png", "contentType": "image/png", "size": 3000, "sha256": "logo", "contentId": "<x>"},
			bson.M{"filename": "Survey.pdf", "contentType": "application/pdf", "size": len(pdf), "sha256": sha},
		}})
	if err != nil {
		t.Fatal(err)
	}
	m := &Mail{Messages: coll, Accounts: []string{"me@x.com"}, Atts: atts}
	if err := m.EnsureTextIndex(ctx); err != nil {
		t.Fatal(err)
	}
	tools := map[string]*agent.Tool{}
	for _, tl := range m.Tools() {
		tools[tl.Def.Name] = tl
	}

	out, err := tools["read_message"].Run(ctx, `{"id":"me@x.com/9"}`)
	if err != nil || !strings.Contains(out, "Attachment 1: Survey.pdf") || strings.Contains(out, "image001") {
		t.Fatalf("read_message: %s %v", out, err)
	}
	out, err = tools["read_attachment"].Run(ctx, `{"id":"me@x.com/9","attachment":1}`)
	if err != nil || !strings.Contains(out, "3,100 square feet") {
		t.Fatalf("read_attachment: %s %v", out, err)
	}

	// The background indexer makes the attachment searchable, and redoes a
	// failure from an older extractor version.
	_, _ = atts.Text.DeleteMany(ctx, bson.M{})
	_, _ = atts.Text.InsertOne(ctx, bson.M{"_id": sha, "filename": "Survey.pdf", "contentType": "application/pdf", "text": "", "error": "old failure", "version": 1})
	ictx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { m.RunIndexer(ictx, 2); close(done) }()
	deadline := time.Now().Add(20 * time.Second)
	for !atts.Stats().BackfillOK && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	if st := atts.Stats(); !st.BackfillOK || st.Extracted < 1 || st.Failed != 0 {
		t.Fatalf("indexer: %+v", st)
	}
	n, _ := atts.Text.CountDocuments(ctx, bson.M{"_id": sha, "text": bson.M{"$regex": "square feet"}})
	if n != 1 {
		t.Fatal("attachment text not stored")
	}
	out, err = tools["search_mail"].Run(ctx, `{"query":"garage square feet"}`)
	if err != nil || !strings.Contains(out, "Matches inside attachments") || !strings.Contains(out, "id=me@x.com/9") || !strings.Contains(out, "#1 Survey.pdf") {
		t.Fatalf("search: %s %v", out, err)
	}
	// Account filter applies to attachment matches too.
	m.Accounts = []string{"other@x.com"}
	out, _ = tools["search_mail"].Run(ctx, `{"query":"garage square feet"}`)
	if strings.Contains(out, "me@x.com/9") {
		t.Fatalf("attachment match leaked across accounts: %s", out)
	}
	// Indexer state persists.
	var st indexState
	if err := atts.State.FindOne(ctx, bson.M{"_id": indexerStateID}, options.FindOne()).Decode(&st); err != nil || !st.BackfillOK {
		t.Fatalf("state: %+v %v", st, err)
	}
}

func init() { autoInstallTools = false }

func TestHEIFKind(t *testing.T) {
	if AttachmentKind("application/octet-stream", "IMG_1.HEIC") != "image" || !isHEIF("image/heic", "x") || !isHEIF("", "a.heif") || isHEIF("image/png", "a.png") {
		t.Fatal("heic not recognized")
	}
}
