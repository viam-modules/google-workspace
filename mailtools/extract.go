package mailtools

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/viam-modules/google-workspace/gmailsyncer"
)

// Attachment text extraction. Everything runs on this machine: poppler's
// pdftotext/pdftoppm for PDFs, tesseract for OCR of scans and images, and
// pure Go for Office files. No attachment bytes or text leave the host.

// ErrUnsupported means the attachment type has no text extractor.
var ErrUnsupported = errors.New("no text extractor for this attachment type")

// ExtractOptions tune Extract.
type ExtractOptions struct {
	// OCR scanned PDFs and images with tesseract (when installed).
	OCR bool
	// MaxOCRPages caps how many pages of a scanned PDF are OCRed (default 20).
	MaxOCRPages int
	// Timeout for the whole extraction (default 5m).
	Timeout time.Duration
}

// Extracted is the text of one attachment.
type Extracted struct {
	Text   string
	Method string // pdftotext, ocr, docx, xlsx, pptx, text, html, eml
	Pages  int
}

// AttachmentKind classifies an attachment by MIME type and file name:
// pdf, image, docx, xlsx, pptx, text, html, eml, or "" (unsupported).
func AttachmentKind(contentType, filename string) string {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
	switch {
	case ct == "application/pdf" || ext == "pdf":
		return "pdf"
	case ct == "application/vnd.openxmlformats-officedocument.wordprocessingml.document" || ext == "docx":
		return "docx"
	case ct == "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" || ext == "xlsx":
		return "xlsx"
	case ct == "application/vnd.openxmlformats-officedocument.presentationml.presentation" || ext == "pptx":
		return "pptx"
	case ct == "message/rfc822" || ext == "eml":
		return "eml"
	case ct == "text/html" || ext == "html" || ext == "htm":
		return "html"
	case ct == "text/x-watch-html" || ct == "text/x-amp-html":
		return "" // alternate bodies of the message itself
	case strings.HasPrefix(ct, "text/") || ext == "txt" || ext == "csv" || ext == "md" || ext == "json" || ext == "ics" || ext == "vcf":
		return "text"
	case strings.HasPrefix(ct, "image/") || ext == "png" || ext == "jpg" || ext == "jpeg" || ext == "tif" || ext == "tiff" || ext == "gif" || ext == "bmp" || ext == "webp" || ext == "heic" || ext == "heif":
		return "image"
	}
	return ""
}

// Extract returns the text of an attachment.
func Extract(ctx context.Context, data []byte, contentType, filename string, opts ExtractOptions) (*Extracted, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Minute
	}
	if opts.MaxOCRPages <= 0 {
		opts.MaxOCRPages = 20
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	var (
		out *Extracted
		err error
	)
	switch AttachmentKind(contentType, filename) {
	case "pdf":
		out, err = extractPDF(ctx, data, opts)
	case "image":
		if !opts.OCR {
			return nil, errors.New("OCR is off")
		}
		var txt string
		txt, err = ocrImage(ctx, data, isHEIF(contentType, filename))
		out = &Extracted{Text: txt, Method: "ocr", Pages: 1}
	case "docx":
		out, err = extractOOXML(data, "docx")
	case "xlsx":
		out, err = extractXLSX(data)
	case "pptx":
		out, err = extractOOXML(data, "pptx")
	case "eml":
		var pm *gmailsyncer.ParsedMessage
		if pm, err = gmailsyncer.ParseMessage(data); err == nil {
			var b strings.Builder
			fmt.Fprintf(&b, "Subject: %s\nDate: %s\n", pm.Subject, pm.Date.Format(time.RFC1123Z))
			for _, a := range pm.From {
				fmt.Fprintf(&b, "From: %s <%s>\n", a.Name, a.Address)
			}
			body := pm.TextBody
			if strings.TrimSpace(body) == "" {
				body = htmlToText(pm.HTMLBody)
			}
			b.WriteString("\n" + body)
			for _, at := range pm.Attachments {
				if at.Filename != "" {
					fmt.Fprintf(&b, "\n[attachment: %s]", at.Filename)
				}
			}
			out = &Extracted{Text: b.String(), Method: "eml"}
		}
	case "html":
		out = &Extracted{Text: htmlToText(string(data)), Method: "html"}
	case "text":
		out = &Extracted{Text: string(data), Method: "text"}
	default:
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	out.Text = cleanText(out.Text)
	return out, nil
}

var reManyBlank = regexp.MustCompile(`\n[ \t]*\n([ \t]*\n)+`)

func cleanText(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	s = strings.ReplaceAll(s, "\x00", "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reManyBlank.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// autoInstallTools lets EnsureExtractTools apt-get install (off in tests).
var autoInstallTools = true

// tools on PATH, looked up once.
var (
	toolMu    sync.Mutex
	toolPaths = map[string]string{}
)

func lookTool(name string) (string, error) {
	toolMu.Lock()
	defer toolMu.Unlock()
	if p, ok := toolPaths[name]; ok && p != "" {
		return p, nil
	}
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s is not installed (apt-get install %s)", name, aptPackage[name])
	}
	toolPaths[name] = p
	return p, nil
}

var aptPackage = map[string]string{
	"pdftotext": "poppler-utils", "pdftoppm": "poppler-utils", "pdfinfo": "poppler-utils", "tesseract": "tesseract-ocr",
	// heif-convert needs the HEVC decoder plugin to read iPhone photos.
	"heif-convert": "libheif-examples libheif-plugin-libde265",
}

// EnsureExtractTools installs poppler-utils and tesseract-ocr with apt when
// they are missing and we are root on a Debian/Ubuntu host. Best effort.
func EnsureExtractTools(ctx context.Context) error {
	if !autoInstallTools {
		return nil
	}
	var missing []string
	for _, t := range []string{"pdftotext", "pdftoppm", "tesseract", "heif-convert"} {
		if _, err := exec.LookPath(t); err != nil {
			missing = append(missing, strings.Fields(aptPackage[t])...)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	apt, err := exec.LookPath("apt-get")
	if err != nil || os.Geteuid() != 0 {
		return fmt.Errorf("install %s to read PDF and scanned attachments", strings.Join(missing, " "))
	}
	sort.Strings(missing)
	missing = compactStrings(missing)
	cmd := exec.CommandContext(ctx, apt, append([]string{"install", "-y", "-q"}, missing...)...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apt-get install %s: %w: %s", strings.Join(missing, " "), err, tail(string(out), 400))
	}
	return nil
}

func compactStrings(xs []string) []string {
	var out []string
	for i, x := range xs {
		if i == 0 || x != xs[i-1] {
			out = append(out, x)
		}
	}
	return out
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	p, err := lookTool(name)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, p, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", name, ctx.Err())
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, tail(strings.TrimSpace(stderr.String()), 300))
	}
	return out, nil
}

// minTextPerPage: below this many letters per page a PDF is treated as a
// scan and OCRed.
const minTextPerPage = 40

func extractPDF(ctx context.Context, data []byte, opts ExtractOptions) (*Extracted, error) {
	out, err := run(ctx, data, "pdftotext", "-layout", "-enc", "UTF-8", "-", "-")
	if err != nil {
		return nil, err
	}
	text := string(out)
	pages := strings.Count(text, "\f")
	if pages == 0 {
		pages = 1
	}
	if letters(text) >= minTextPerPage*pages || !opts.OCR {
		return &Extracted{Text: strings.ReplaceAll(text, "\f", "\n\n"), Method: "pdftotext", Pages: pages}, nil
	}
	ocr, n, err := ocrPDF(ctx, data, opts.MaxOCRPages)
	if err != nil {
		if letters(text) > 0 {
			return &Extracted{Text: text, Method: "pdftotext", Pages: pages}, nil
		}
		return nil, err
	}
	if pages > n {
		ocr += fmt.Sprintf("\n\n[OCR stopped after %d of %d pages]", n, pages)
	}
	return &Extracted{Text: ocr, Method: "ocr", Pages: pages}, nil
}

func letters(s string) int {
	n := 0
	for _, r := range s {
		if r > ' ' {
			n++
		}
	}
	return n
}

func ocrPDF(ctx context.Context, data []byte, maxPages int) (string, int, error) {
	if _, err := lookTool("tesseract"); err != nil {
		return "", 0, err
	}
	dir, err := os.MkdirTemp("", "gw-ocr-")
	if err != nil {
		return "", 0, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return "", 0, err
	}
	if _, err := run(ctx, nil, "pdftoppm", "-r", "300", "-gray", "-png", "-f", "1", "-l", strconv.Itoa(maxPages), in, filepath.Join(dir, "p")); err != nil {
		return "", 0, err
	}
	imgs, _ := filepath.Glob(filepath.Join(dir, "p*.png"))
	sort.Strings(imgs) // pdftoppm zero-pads page numbers
	var b strings.Builder
	for i, img := range imgs {
		txt, err := ocrFile(ctx, img)
		if err != nil {
			return "", 0, err
		}
		fmt.Fprintf(&b, "--- page %d ---\n%s\n", i+1, txt)
	}
	return b.String(), len(imgs), nil
}

func ocrImage(ctx context.Context, data []byte, heif bool) (string, error) {
	dir, err := os.MkdirTemp("", "gw-ocr-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "img")
	if heif {
		in += ".heic"
	}
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return "", err
	}
	if heif {
		// tesseract (leptonica) can't read HEIC/HEIF (iPhone photos):
		// decode to PNG with libheif first.
		png := filepath.Join(dir, "img.png")
		if _, err := run(ctx, nil, "heif-convert", in, png); err != nil {
			return "", err
		}
		in = png
	}
	return ocrFile(ctx, in)
}

func isHEIF(contentType, filename string) bool {
	ct := strings.ToLower(contentType)
	ext := strings.ToLower(filepath.Ext(filename))
	return strings.Contains(ct, "heic") || strings.Contains(ct, "heif") || ext == ".heic" || ext == ".heif"
}

// ocrFile OCRs one image as a document page; when that finds little
// (drawings, floor plans, photos of signs) it retries in sparse-text mode,
// which picks up scattered labels and dimensions, and keeps the longer.
func ocrFile(ctx context.Context, path string) (string, error) {
	// psm 1: page segmentation with orientation detection, so rotated
	// scans (common in signed agreements) read correctly.
	out, err := run(ctx, nil, "tesseract", path, "-", "--psm", "1")
	if err != nil {
		return "", err
	}
	if letters(string(out)) >= 400 {
		return string(out), nil
	}
	sparse, err := run(ctx, nil, "tesseract", path, "-", "--psm", "11")
	if err == nil && letters(string(sparse)) > letters(string(out)) {
		return string(sparse), nil
	}
	return string(out), nil
}

// extractOOXML pulls paragraphs out of a .docx or the slides of a .pptx.
func extractOOXML(data []byte, kind string) (*Extracted, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range zr.File {
		switch kind {
		case "docx":
			if f.Name == "word/document.xml" || strings.HasPrefix(f.Name, "word/header") || strings.HasPrefix(f.Name, "word/footer") ||
				f.Name == "word/footnotes.xml" {
				names = append(names, f.Name)
			}
		case "pptx":
			if (strings.HasPrefix(f.Name, "ppt/slides/slide") || strings.HasPrefix(f.Name, "ppt/notesSlides/")) && strings.HasSuffix(f.Name, ".xml") {
				names = append(names, f.Name)
			}
		}
	}
	sort.Slice(names, func(i, j int) bool { return naturalLess(names[i], names[j]) })
	if kind == "docx" && len(names) > 0 && names[0] != "word/document.xml" {
		// body first
		for i, n := range names {
			if n == "word/document.xml" {
				names = append([]string{n}, append(names[:i:i], names[i+1:]...)...)
				break
			}
		}
	}
	var b strings.Builder
	slide := 0
	for _, n := range names {
		raw, err := readZip(zr, n)
		if err != nil {
			return nil, err
		}
		if kind == "pptx" && strings.HasPrefix(n, "ppt/slides/") {
			slide++
			fmt.Fprintf(&b, "--- slide %d ---\n", slide)
		}
		b.WriteString(xmlText(raw))
		b.WriteString("\n")
	}
	return &Extracted{Text: b.String(), Method: kind, Pages: max(slide, 1)}, nil
}

var reDigits = regexp.MustCompile(`\d+`)

func naturalLess(a, b string) bool {
	pa := reDigits.ReplaceAllStringFunc(a, func(s string) string { return fmt.Sprintf("%08s", s) })
	pb := reDigits.ReplaceAllStringFunc(b, func(s string) string { return fmt.Sprintf("%08s", s) })
	return pa < pb
}

func readZip(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if f.Name == name {
			if f.UncompressedSize64 > 200<<20 {
				return nil, fmt.Errorf("%s is too large", name)
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, 200<<20))
		}
	}
	return nil, nil
}

// xmlText returns the character data of a WordprocessingML or DrawingML
// part, with a newline per paragraph and a tab per table cell or tab.
func xmlText(raw []byte) string {
	d := xml.NewDecoder(bytes.NewReader(raw))
	var b strings.Builder
	cell := 0 // depth of table cells: paragraphs inside a cell join with spaces
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "tab":
				b.WriteString("\t")
			case "br", "cr":
				b.WriteString("\n")
			case "tc":
				cell++
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "p":
				if cell > 0 {
					b.WriteString(" ")
				} else {
					b.WriteString("\n")
				}
			case "tc":
				cell--
				b.WriteString("\t")
			case "tr":
				b.WriteString("\n")
			}
		case xml.CharData:
			b.Write(t)
		}
	}
	return b.String()
}

// extractXLSX renders each sheet as tab-separated rows.
func extractXLSX(data []byte) (*Extracted, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var shared []string
	if raw, err := readZip(zr, "xl/sharedStrings.xml"); err == nil && raw != nil {
		var sst struct {
			SI []struct {
				Inner []byte `xml:",innerxml"`
			} `xml:"si"`
		}
		if err := xml.Unmarshal(raw, &sst); err == nil {
			for _, si := range sst.SI {
				shared = append(shared, strings.TrimSpace(xmlText(append(append([]byte("<x>"), si.Inner...), "</x>"...))))
			}
		}
	}
	var sheets []string
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "xl/worksheets/sheet") && strings.HasSuffix(f.Name, ".xml") {
			sheets = append(sheets, f.Name)
		}
	}
	sort.Slice(sheets, func(i, j int) bool { return naturalLess(sheets[i], sheets[j]) })
	var b strings.Builder
	for i, n := range sheets {
		raw, err := readZip(zr, n)
		if err != nil {
			return nil, err
		}
		var ws struct {
			Rows []struct {
				Cells []struct {
					T  string `xml:"t,attr"`
					V  string `xml:"v"`
					IS struct {
						Inner []byte `xml:",innerxml"`
					} `xml:"is"`
				} `xml:"c"`
			} `xml:"sheetData>row"`
		}
		if err := xml.Unmarshal(raw, &ws); err != nil {
			continue
		}
		fmt.Fprintf(&b, "--- sheet %d ---\n", i+1)
		for _, r := range ws.Rows {
			var cells []string
			for _, c := range r.Cells {
				v := c.V
				switch c.T {
				case "s":
					if k, err := strconv.Atoi(v); err == nil && k >= 0 && k < len(shared) {
						v = shared[k]
					}
				case "inlineStr":
					v = strings.TrimSpace(xmlText(append(append([]byte("<x>"), c.IS.Inner...), "</x>"...)))
				}
				cells = append(cells, v)
			}
			line := strings.TrimRight(strings.Join(cells, "\t"), "\t")
			if line != "" {
				b.WriteString(line + "\n")
			}
		}
	}
	return &Extracted{Text: b.String(), Method: "xlsx", Pages: max(len(sheets), 1)}, nil
}
