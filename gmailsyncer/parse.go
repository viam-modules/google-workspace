package gmailsyncer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // decode non-UTF-8 charsets
	"github.com/emersion/go-message/mail"
)

// maxBodyBytes caps text/html bodies stored inline in the message document (Mongo docs max out at 16MB).
// The full message is always kept in GridFS, so nothing is lost.
const maxBodyBytes = 2 << 20

// Address is a parsed email address.
type Address struct {
	Name    string `bson:"name,omitempty" json:"name,omitempty"`
	Address string `bson:"address" json:"address"`
}

// HeaderField is one raw header line.
type HeaderField struct {
	Key   string `bson:"k"`
	Value string `bson:"v"`
}

// Attachment is one non-body MIME part. Data is uploaded to GridFS and not stored in the message doc.
type Attachment struct {
	PartPath    string `bson:"partPath"`
	Filename    string `bson:"filename,omitempty"`
	ContentType string `bson:"contentType"`
	ContentID   string `bson:"contentId,omitempty"`
	Disposition string `bson:"disposition,omitempty"`
	Size        int64  `bson:"size"`
	SHA256      string `bson:"sha256"`
	Data        []byte `bson:"-"`
}

// ParsedMessage is the structured view of a raw RFC 822 message.
type ParsedMessage struct {
	Subject       string
	From          []Address
	To            []Address
	Cc            []Address
	Bcc           []Address
	ReplyTo       []Address
	Date          time.Time
	MessageID     string
	InReplyTo     []string
	References    []string
	Headers       []HeaderField
	TextBody      string
	HTMLBody      string
	BodyTruncated bool
	Attachments   []Attachment
	ParseErrors   []string
}

// ParseMessage parses raw RFC 822 bytes. It is best-effort: problems are recorded in ParseErrors and
// whatever could be extracted is returned. It only returns an error if the headers can't be read at all.
func ParseMessage(raw []byte) (*ParsedMessage, error) {
	ent, err := message.Read(bytes.NewReader(raw))
	pm := &ParsedMessage{}
	if err != nil {
		if ent == nil {
			return nil, err
		}
		pm.ParseErrors = append(pm.ParseErrors, err.Error())
	}

	h := mail.Header{Header: ent.Header}
	pm.Subject, err = h.Subject()
	if err != nil {
		pm.Subject = h.Get("Subject")
	}
	pm.From = addrs(h, "From", pm)
	pm.To = addrs(h, "To", pm)
	pm.Cc = addrs(h, "Cc", pm)
	pm.Bcc = addrs(h, "Bcc", pm)
	pm.ReplyTo = addrs(h, "Reply-To", pm)
	if d, err := h.Date(); err == nil {
		pm.Date = d
	}
	if id, err := h.MessageID(); err == nil {
		pm.MessageID = id
	} else {
		pm.MessageID = strings.Trim(h.Get("Message-Id"), "<> ")
	}
	pm.InReplyTo, _ = h.MsgIDList("In-Reply-To")
	pm.References, _ = h.MsgIDList("References")

	fields := ent.Header.Fields()
	for fields.Next() {
		v, err := fields.Text()
		if err != nil {
			v = fields.Value()
		}
		pm.Headers = append(pm.Headers, HeaderField{Key: fields.Key(), Value: v})
	}

	walkErr := ent.Walk(func(path []int, part *message.Entity, err error) error {
		if err != nil {
			pm.ParseErrors = append(pm.ParseErrors, fmt.Sprintf("part %s: %v", partPath(path), err))
		}
		if part.MultipartReader() != nil {
			return nil // container; its children are visited next
		}
		return pm.addPart(path, part)
	})
	if walkErr != nil {
		pm.ParseErrors = append(pm.ParseErrors, walkErr.Error())
	}
	pm.sanitize()
	return pm, nil
}

// sanitize replaces invalid UTF-8 in every stored string. Headers with
// undeclared 8-bit charsets otherwise reach Mongo as invalid UTF-8, which
// makes building a text index over the collection fail.
func (pm *ParsedMessage) sanitize() {
	fix := func(s *string) { *s = strings.ToValidUTF8(*s, "\uFFFD") }
	fixAll := func(ss []string) {
		for i := range ss {
			fix(&ss[i])
		}
	}
	fixAddrs := func(as []Address) {
		for i := range as {
			fix(&as[i].Name)
			fix(&as[i].Address)
		}
	}
	fix(&pm.Subject)
	fixAddrs(pm.From)
	fixAddrs(pm.To)
	fixAddrs(pm.Cc)
	fixAddrs(pm.Bcc)
	fixAddrs(pm.ReplyTo)
	fix(&pm.MessageID)
	fixAll(pm.InReplyTo)
	fixAll(pm.References)
	for i := range pm.Headers {
		fix(&pm.Headers[i].Key)
		fix(&pm.Headers[i].Value)
	}
	fix(&pm.TextBody)
	fix(&pm.HTMLBody)
	for i := range pm.Attachments {
		a := &pm.Attachments[i]
		fix(&a.Filename)
		fix(&a.ContentType)
		fix(&a.ContentID)
		fix(&a.Disposition)
	}
	fixAll(pm.ParseErrors)
}

func (pm *ParsedMessage) addPart(path []int, part *message.Entity) error {
	data, err := io.ReadAll(part.Body)
	if err != nil {
		pm.ParseErrors = append(pm.ParseErrors, fmt.Sprintf("part %s: reading body: %v", partPath(path), err))
		if len(data) == 0 {
			return nil
		}
	}

	ctype, ctParams, cterr := part.Header.ContentType()
	if cterr != nil || ctype == "" {
		ctype = "text/plain"
	}
	disp, dParams, _ := part.Header.ContentDisposition()
	filename := dParams["filename"]
	if filename == "" {
		filename = ctParams["name"]
	}

	isBodyText := (ctype == "text/plain" || ctype == "text/html") && filename == "" && disp != "attachment"
	if isBodyText {
		if ctype == "text/plain" && pm.TextBody == "" {
			pm.TextBody = pm.capBody(data)
			return nil
		}
		if ctype == "text/html" && pm.HTMLBody == "" {
			pm.HTMLBody = pm.capBody(data)
			return nil
		}
		// Additional body parts (e.g. a second text/plain) are kept as attachments below.
	}

	sum := sha256.Sum256(data)
	pm.Attachments = append(pm.Attachments, Attachment{
		PartPath:    partPath(path),
		Filename:    filename,
		ContentType: ctype,
		ContentID:   strings.Trim(part.Header.Get("Content-Id"), "<> "),
		Disposition: disp,
		Size:        int64(len(data)),
		SHA256:      hex.EncodeToString(sum[:]),
		Data:        data,
	})
	return nil
}

func (pm *ParsedMessage) capBody(data []byte) string {
	if len(data) > maxBodyBytes {
		data = data[:maxBodyBytes]
		for len(data) > 0 && !utf8.Valid(data) {
			data = data[:len(data)-1]
		}
		pm.BodyTruncated = true
	}
	return strings.ToValidUTF8(string(data), "�")
}

func addrs(h mail.Header, key string, pm *ParsedMessage) []Address {
	if h.Get(key) == "" {
		return nil
	}
	list, err := h.AddressList(key)
	if err != nil {
		// Malformed header: keep the raw text so nothing is lost.
		pm.ParseErrors = append(pm.ParseErrors, fmt.Sprintf("%s: %v", key, err))
		raw, terr := h.Text(key)
		if terr != nil {
			raw = h.Get(key)
		}
		return []Address{{Address: raw}}
	}
	out := make([]Address, 0, len(list))
	for _, a := range list {
		out = append(out, Address{Name: a.Name, Address: strings.ToLower(a.Address)})
	}
	return out
}

func partPath(path []int) string {
	if len(path) == 0 {
		return "0"
	}
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = fmt.Sprint(p + 1)
	}
	return strings.Join(parts, ".")
}

var errEmptyRaw = errors.New("empty raw message")
