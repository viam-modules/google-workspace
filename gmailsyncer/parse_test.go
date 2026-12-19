package gmailsyncer

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"unicode/utf8"
)

const testPDF = "%PDF-1.4 fake pdf bytes \x00\x01\x02"

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

var complexMessage = crlf(`From: "Alice Example" <Alice@Example.com>
To: bob@example.com, "Carol" <carol@example.com>
Cc: dave@example.com
Subject: =?UTF-8?B?SGVsbG8g8J+Riw==?=
Date: Mon, 02 Jan 2006 15:04:05 -0700
Message-ID: <abc123@example.com>
In-Reply-To: <parent@example.com>
References: <root@example.com> <parent@example.com>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="outer"

--outer
Content-Type: multipart/alternative; boundary="alt"

--alt
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

Caf=E9 plain body
--alt
Content-Type: multipart/related; boundary="rel"

--rel
Content-Type: text/html; charset=utf-8

<p>html body <img src="cid:img1"></p>
--rel
Content-Type: image/png
Content-ID: <img1>
Content-Transfer-Encoding: base64

iVBORw0KGgo=
--rel--
--alt--
--outer
Content-Type: application/pdf; name="report.pdf"
Content-Disposition: attachment; filename="report.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQgZmFrZSBwZGYgYnl0ZXMgAAEC
--outer
Content-Type: text/plain
Content-Disposition: attachment; filename="notes.txt"

some notes
--outer
Content-Type: message/rfc822
Content-Disposition: attachment; filename="fwd.eml"

From: x@example.com
Subject: forwarded

inner body
--outer--
`)

func TestParseComplexMessage(t *testing.T) {
	pm, err := ParseMessage(complexMessage)
	if err != nil {
		t.Fatal(err)
	}
	if pm.Subject != "Hello 👋" {
		t.Errorf("subject = %q", pm.Subject)
	}
	if len(pm.From) != 1 || pm.From[0].Address != "alice@example.com" || pm.From[0].Name != "Alice Example" {
		t.Errorf("from = %+v", pm.From)
	}
	if len(pm.To) != 2 || pm.To[1].Address != "carol@example.com" {
		t.Errorf("to = %+v", pm.To)
	}
	if len(pm.Cc) != 1 {
		t.Errorf("cc = %+v", pm.Cc)
	}
	if pm.MessageID != "abc123@example.com" {
		t.Errorf("message id = %q", pm.MessageID)
	}
	if len(pm.References) != 2 || len(pm.InReplyTo) != 1 {
		t.Errorf("refs = %v inReplyTo = %v", pm.References, pm.InReplyTo)
	}
	if pm.Date.IsZero() {
		t.Error("date not parsed")
	}
	if !strings.Contains(pm.TextBody, "Café plain body") {
		t.Errorf("text body = %q", pm.TextBody)
	}
	if !strings.Contains(pm.HTMLBody, "html body") {
		t.Errorf("html body = %q", pm.HTMLBody)
	}
	if len(pm.ParseErrors) != 0 {
		t.Errorf("parse errors: %v", pm.ParseErrors)
	}

	byName := map[string]Attachment{}
	for _, a := range pm.Attachments {
		byName[a.Filename+"|"+a.ContentType] = a
	}
	if len(pm.Attachments) != 4 {
		t.Fatalf("want 4 attachments (inline image, pdf, txt, eml), got %d: %+v", len(pm.Attachments), byName)
	}
	pdf, ok := byName["report.pdf|application/pdf"]
	if !ok {
		t.Fatal("pdf missing")
	}
	sum := sha256.Sum256([]byte(testPDF))
	if string(pdf.Data) != testPDF || pdf.SHA256 != hex.EncodeToString(sum[:]) || pdf.Size != int64(len(testPDF)) {
		t.Errorf("pdf data wrong: %q", pdf.Data)
	}
	img, ok := byName["|image/png"]
	if !ok || img.ContentID != "img1" {
		t.Errorf("inline image wrong: %+v", img)
	}
	if a, ok := byName["notes.txt|text/plain"]; !ok || string(a.Data) != "some notes" {
		t.Errorf("notes.txt wrong: %+v", a)
	}
	if a, ok := byName["fwd.eml|message/rfc822"]; !ok || !strings.Contains(string(a.Data), "inner body") {
		t.Errorf("forwarded message wrong: %+v", a)
	}
}

func TestParseSimpleAndMalformed(t *testing.T) {
	pm, err := ParseMessage(crlf("From: not an address <<<\nSubject: hi\n\njust text\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pm.Subject != "hi" || !strings.Contains(pm.TextBody, "just text") {
		t.Errorf("got %+v", pm)
	}
	if len(pm.From) != 1 || pm.From[0].Address == "" {
		t.Errorf("malformed From should be kept raw: %+v", pm.From)
	}
	if len(pm.Attachments) != 0 {
		t.Errorf("unexpected attachments %+v", pm.Attachments)
	}
}

func TestBodyCap(t *testing.T) {
	big := strings.Repeat("é", maxBodyBytes) // 2 bytes each, so 2x the cap
	pm, err := ParseMessage(crlf("Subject: big\nContent-Type: text/plain; charset=utf-8\n\n" + big))
	if err != nil {
		t.Fatal(err)
	}
	if !pm.BodyTruncated || len(pm.TextBody) > maxBodyBytes {
		t.Errorf("truncated=%v len=%d", pm.BodyTruncated, len(pm.TextBody))
	}
}

func TestParseInvalidUTF8Headers(t *testing.T) {
	raw := crlf("From: \"Jos\xe9\" <jose@example.com>\nTo: \"M\xfcller\" <m@example.com>\nSubject: Caf\xe9 menu\nContent-Type: text/plain\n\nbody\n")
	pm, err := ParseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	check := func(field, s string) {
		t.Helper()
		if !utf8.ValidString(s) {
			t.Errorf("%s is not valid UTF-8: %q", field, s)
		}
	}
	check("subject", pm.Subject)
	if !strings.HasPrefix(pm.Subject, "Caf") || !strings.HasSuffix(pm.Subject, " menu") {
		t.Errorf("subject = %q", pm.Subject)
	}
	for _, a := range append(append([]Address{}, pm.From...), pm.To...) {
		check("name", a.Name)
		check("address", a.Address)
	}
	for _, h := range pm.Headers {
		check("header "+h.Key, h.Value)
	}
}
