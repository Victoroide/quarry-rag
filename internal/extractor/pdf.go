package extractor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/pdf"
)

type pdfExtractor struct{}

func (e *pdfExtractor) Type() FileType { return FileTypePDF }

var multiBlankLine = regexp.MustCompile(`\n{3,}`)

func (e *pdfExtractor) Extract(ctx context.Context, r io.Reader) (string, error) {
	text, undecodable, err := extractPDFText(ctx, r)
	logUndecodablePDFPages(ctx, undecodable)
	return text, err
}

// extractPDFText returns the default text and the number of pages that show
// text of which none can be decoded. The count is also set with ErrNoText.
func extractPDFText(ctx context.Context, r io.Reader) (text string, undecodable int, err error) {
	_, text, undecodable, err = extractPDF(ctx, r, false, pdfSourceBudget, pdf.Limits{})
	return text, undecodable, err
}

// logUndecodablePDFPages reports pages whose text uses only composite fonts
// that the default path cannot decode. The entry holds no document content.
func logUndecodablePDFPages(ctx context.Context, pages int) {
	if pages > 0 {
		slog.WarnContext(ctx, "pdf pages have no decodable text", "pages", pages)
	}
}

// ExtractPDFPages reports page evidence while applying the legacy parser budgets.
func ExtractPDFPages(ctx context.Context, r io.Reader) (domain.PDFPages, error) {
	pages, _, _, err := extractPDF(ctx, r, true, pdfSourceBudget, pdf.Limits{})
	return pages, err
}

// pdfSourceBudget bounds the bytes the parser reads from the document source.
const pdfSourceBudget = 64 << 20

// extractPDF reads every page with one interpreter. The default path reads text
// only and fails on a page it cannot interpret, as the page-aware path does.
// The zero limits are the defaults of the parser.
func extractPDF(ctx context.Context, r io.Reader, pageAware bool, sourceBudget int64, limits pdf.Limits) (pages domain.PDFPages, result string, undecodable int, err error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	var reader *pdf.Reader
	defer func() {
		pages, result, undecodable, err = pdfLimitResult(reader, pages, result, undecodable, err)
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			pages, result, undecodable = nil, "", 0
			err = fmt.Errorf("extractor: pdf: invalid document: %v", recovered)
		}
	}()

	data, err := readSource(ctx, r)
	if err != nil {
		return nil, "", 0, fmt.Errorf("extractor: pdf: read: %w", err)
	}

	source := &pdfSource{ctx: ctx, reader: bytes.NewReader(data), remaining: sourceBudget}
	reader, err = pdf.NewReaderLimits(source, int64(len(data)), limits)
	if err != nil {
		return nil, "", 0, fmt.Errorf("extractor: pdf: %w", err)
	}

	var buf strings.Builder
	numPages := reader.NumPage()
	if numPages > domain.MaxPDFPages {
		return nil, "", 0, fmt.Errorf("extractor: pdf: maximum page count exceeded")
	}
	if pageAware {
		source.encrypted = !reader.Trailer().Key("Encrypt").IsNull()
		pages = make(domain.PDFPages, 0, numPages)
	}
	tree, treeErr := readPDFPageList(ctx, reader.Trailer().Key("Root").Key("Pages"))
	if treeErr != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, "", 0, fmt.Errorf("extractor: pdf: %w", contextErr)
		}
		if pageAware {
			return nil, "", 0, treeErr
		}
		// The default path keeps reading a tree whose count is wrong page by page.
		tree = nil
	}
	decodedBudget := int64(8 << 20)
	widths := newPDFWidths()

	for i := 1; i <= numPages; i++ {
		if err := ctx.Err(); err != nil {
			return nil, "", 0, fmt.Errorf("extractor: pdf: %w", err)
		}
		var page pdf.Page
		if tree != nil {
			page = tree[i-1]
		} else {
			page = reader.Page(i)
		}
		if page.V.IsNull() {
			continue
		}
		// Check expanded streams before the parser allocates text and font maps.
		content, pErr := checkPDFStream(ctx, page.V.Key("Contents"), &decodedBudget)
		if pErr != nil {
			return nil, "", 0, pErr
		}
		paint := pdfPaint{source: source, limit: maxPDFPageText, textOnly: !pageAware, widths: widths}
		pErr = paint.inspectPage(ctx, page, content, &decodedBudget)
		if contextErr := ctx.Err(); contextErr != nil {
			return nil, "", 0, fmt.Errorf("extractor: pdf: %w", contextErr)
		}
		if pErr != nil {
			return nil, "", 0, fmt.Errorf("extractor: pdf: invalid page %d: %w", i, pErr)
		}
		if !pageAware && paint.shown && !paint.decoded {
			undecodable++
		}
		cleaned := strings.TrimSpace(stripControlChars(paint.text.String()))
		if pageAware {
			normalized := multiBlankLine.ReplaceAllString(cleaned, "\n\n")
			pages = append(pages, domain.PDFPage{Number: i, Evidence: paint.evidence(normalized), Text: normalized})
		}
		if cleaned == "" {
			continue
		}
		separator := 0
		if buf.Len() > 0 {
			separator = 2
		}
		if len(cleaned) > domain.MaxContentBytes-buf.Len()-separator {
			return nil, "", 0, fmt.Errorf("extractor: pdf: maximum text size exceeded: %w", ErrContentTooLarge)
		}
		if buf.Len() > 0 {
			buf.WriteString("\n\n")
		}
		buf.WriteString(cleaned)
	}
	if pageAware {
		if err := ctx.Err(); err != nil {
			return nil, "", 0, err
		}
	}
	// The parser recovers from some failed reads, such as a font map that it then
	// treats as missing, so an exhausted budget fails the document on both paths.
	if source.limitErr != nil {
		return nil, "", 0, source.limitErr
	}
	if pageAware {
		return pages, "", 0, nil
	}

	result = multiBlankLine.ReplaceAllString(buf.String(), "\n\n")
	result = strings.TrimSpace(result)
	if len(result) < domain.MinPDFTextBytes {
		return nil, "", undecodable, fmt.Errorf("extractor: pdf: %w", ErrNoText)
	}
	return nil, result, undecodable, nil
}

// pdfLimitResult returns the result of an extraction, or only the limit error
// if the document reached a structure limit. The parser and the page code
// recover from some failed reads, so the limit decides whatever they returned.
func pdfLimitResult(reader *pdf.Reader, pages domain.PDFPages, text string, undecodable int, err error) (finalPages domain.PDFPages, finalText string, finalUndecodable int, finalErr error) {
	if limitErr := reader.LimitError(); limitErr != nil {
		return nil, "", 0, fmt.Errorf("extractor: pdf: %w", limitErr)
	}
	return pages, text, undecodable, err
}

func stripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' || (r >= 0x20 && r != 0x7F) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Stream and source budgets also bound repeated object reads in malformed files.
type pdfSource struct {
	ctx        context.Context
	reader     *bytes.Reader
	remaining  int64
	limitErr   error
	encrypted  bool
	jpegFrames map[int64]pdfJPEGFrame // validated JPEG frames by stream offset for this document
}

func (s *pdfSource) ReadAt(p []byte, offset int64) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > s.remaining {
		s.limitErr = fmt.Errorf("extractor: pdf: maximum source read budget exceeded")
		return 0, s.limitErr
	}
	s.remaining -= int64(len(p))
	return s.reader.ReadAt(p, offset)
}

// pdfContentHead starts a PDF file whose first object is the content stream.
// The gap holds the stream length.
const pdfContentHead = "%PDF-1.4\n1 0 obj\n<</Length           >>\nstream\n"

// pdfContent holds the decoded streams of a page or form, joined with line
// breaks so that no token continues across two streams.
type pdfContent struct {
	file bytes.Buffer // pdfContentHead and the joined streams
}

// checkPDFStream decodes one content stream or an array of them within the
// decoded size budget. The result is valid only without an error.
func checkPDFStream(ctx context.Context, value pdf.Value, remaining *int64) (*pdfContent, error) {
	content := &pdfContent{}
	content.file.WriteString(pdfContentHead)
	if err := content.decode(ctx, value, remaining, 0); err != nil {
		return nil, err
	}
	return content, nil
}

func (c *pdfContent) decode(ctx context.Context, value pdf.Value, remaining *int64, depth int) error {
	if depth > 64 {
		return fmt.Errorf("extractor: pdf: maximum stream nesting exceeded")
	}
	switch value.Kind() {
	case pdf.Array:
		if value.Len() > 4096 {
			return fmt.Errorf("extractor: pdf: maximum stream count exceeded")
		}
		for i := 0; i < value.Len(); i++ {
			if err := c.decode(ctx, value.Index(i), remaining, depth+1); err != nil {
				return err
			}
		}
	case pdf.Stream:
		reader, err := openPDFStream(value)
		if err != nil {
			return err
		}
		count, err := io.Copy(&c.file, io.LimitReader(contextReader{ctx: ctx, reader: reader}, *remaining+1))
		closeErr := reader.Close()
		if err != nil {
			return fmt.Errorf("extractor: pdf: decode stream: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("extractor: pdf: close stream: %w", closeErr)
		}
		*remaining -= count
		if *remaining < 0 {
			return fmt.Errorf("extractor: pdf: maximum decoded stream size exceeded")
		}
		c.file.WriteByte('\n')
	}
	return nil
}

// maxPDFStreamFilters limits the decoders that one stream keeps in memory.
// Documents use one or two.
const maxPDFStreamFilters = pdf.MaxStreamFilters

func openPDFStream(value pdf.Value) (io.ReadCloser, error) {
	if value.Key("Filter").Len() > maxPDFStreamFilters {
		return nil, fmt.Errorf("extractor: pdf: maximum stream filter count exceeded")
	}
	return value.Reader(), nil
}

func (c *pdfContent) data() []byte { return c.file.Bytes()[len(pdfContentHead):] }

// blankInlineImages replaces each inline image, from BI to the end of its EI, with
// spaces, so that text-only reading skips image data of any encoding. Image
// data can contain EI, so EI ends an image only after white space and before 16
// printable bytes. An image without an end is kept, and the page then fails.
func (c *pdfContent) blankInlineImages() {
	data := c.data()
	for i := 0; ; {
		start, end := pdfToken(data, i)
		if start == len(data) {
			return
		}
		i = end
		if string(data[start:end]) != "BI" {
			continue
		}
		for {
			from, to := pdfToken(data, i)
			if from == len(data) {
				return
			}
			i = to
			if string(data[from:to]) == "ID" {
				break
			}
		}
		stop := pdfInlineImageEnd(data, i)
		if stop < 0 {
			return
		}
		for j := start; j < stop; j++ {
			data[j] = ' '
		}
		i = stop
	}
}

// pdfInlineImageEnd returns the offset after the EI that ends image data
// starting after offset, or -1.
func pdfInlineImageEnd(data []byte, offset int) int {
	for i := offset; i+3 <= len(data); i++ {
		if !pdfSpace(data[i]) || data[i+1] != 'E' || data[i+2] != 'I' {
			continue
		}
		after := i + 3
		if after < len(data) && !pdfSpace(data[after]) && !pdfDelimiter(data[after]) {
			continue
		}
		printable := true
		for _, b := range data[after:min(after+16, len(data))] {
			if (b < 0x20 || b > 0x7e) && b != '\t' && b != '\n' && b != '\f' && b != '\r' {
				printable = false
				break
			}
		}
		if printable {
			return after
		}
	}
	return -1
}

// pdfToken returns the bounds of the next content token at or after offset,
// skipping white space and comments, or len(data) twice at the end.
func pdfToken(data []byte, offset int) (start, end int) {
	i := offset
	for i < len(data) {
		switch {
		case pdfSpace(data[i]):
			i++
		case data[i] == '%':
			for i < len(data) && data[i] != '\r' && data[i] != '\n' {
				i++
			}
		default:
			return i, pdfTokenEnd(data, i)
		}
	}
	return len(data), len(data)
}

func pdfTokenEnd(data []byte, start int) int {
	switch data[start] {
	case '(':
		depth := 0
		for i := start; i < len(data); i++ {
			switch data[i] {
			case '\\':
				i++
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return len(data)
	case '<', '>':
		if start+1 < len(data) && data[start+1] == data[start] {
			return start + 2
		}
		if data[start] == '>' {
			return start + 1
		}
		if end := bytes.IndexByte(data[start:], '>'); end >= 0 {
			return start + end + 1
		}
		return len(data)
	case ')', '[', ']', '{', '}':
		return start + 1
	}
	i := start + 1 // a name starts with its delimiter
	for i < len(data) && !pdfSpace(data[i]) && !pdfDelimiter(data[i]) {
		i++
	}
	return i
}

func pdfSpace(b byte) bool {
	return b == 0 || b == '\t' || b == '\n' || b == '\f' || b == '\r' || b == ' '
}

func pdfDelimiter(b byte) bool {
	return strings.IndexByte("()<>[]{}/%", b) >= 0
}

// stream completes the file around the content and returns its only object.
func (c *pdfContent) stream() (pdf.Value, error) {
	length := len(c.data())
	copy(c.file.Bytes()[len("%PDF-1.4\n1 0 obj\n<</Length "):], fmt.Sprintf("%9d", length))
	c.file.WriteString("\nendstream\nendobj\n")
	xref := c.file.Len()
	fmt.Fprintf(&c.file, "xref\n0 2\n0000000000 65535 f \n%010d 00000 n \ntrailer\n<</Size 2/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len("%PDF-1.4\n"), xref)
	reader, err := pdf.NewReader(bytes.NewReader(c.file.Bytes()), int64(c.file.Len()))
	if err != nil {
		return pdf.Value{}, err
	}
	return reader.Trailer().Key("Root"), nil
}

var (
	fontMapCounts = regexp.MustCompile(`(\S+)\s+begin(?:bfchar|bfrange|codespacerange)\b`)
	fontMapHex    = regexp.MustCompile(`<([[:xdigit:][:space:]]*)>`)
)

func checkPDFFonts(ctx context.Context, resources pdf.Value, budget *int64) error {
	fonts := resources.Key("Font")
	names := fonts.Keys()
	if len(names) > 128 {
		return fmt.Errorf("extractor: pdf: maximum font count exceeded")
	}
	for _, name := range names {
		if err := checkPDFFont(ctx, fonts.Key(name), budget); err != nil {
			return err
		}
	}
	return nil
}

func checkPDFFont(ctx context.Context, font pdf.Value, budget *int64) error {
	if font.Key("Encoding").Key("Differences").Len() > 512 {
		return fmt.Errorf("extractor: pdf: maximum font map size exceeded")
	}
	return checkPDFFontMap(ctx, font.Key("ToUnicode"), budget)
}

// CMap declarations can request far more work than their small streams suggest.
func checkPDFFontMap(ctx context.Context, value pdf.Value, remaining *int64) error {
	if value.Kind() != pdf.Stream {
		return nil
	}
	data, err := readPDFFontMap(ctx, value, min(*remaining, maxPDFFontMapBytes))
	if err != nil {
		return err
	}
	*remaining -= int64(len(data))
	if len(data) > maxPDFFontMapBytes || *remaining < 0 {
		return fmt.Errorf("extractor: pdf: maximum font map size exceeded")
	}
	entries := 0
	for _, match := range fontMapCounts.FindAllSubmatch(data, -1) {
		count, parseErr := strconv.Atoi(string(match[1]))
		if parseErr != nil || count < 0 || count > 4096-entries {
			return fmt.Errorf("extractor: pdf: maximum font map work exceeded")
		}
		entries += count
	}
	for _, match := range fontMapHex.FindAllSubmatch(data, -1) {
		digits := 0
		for _, digit := range string(match[1]) {
			if !unicode.IsSpace(digit) {
				digits++
			}
		}
		if digits > 2*maxPDFFontMapReplacement {
			return fmt.Errorf("extractor: pdf: maximum font map character size exceeded")
		}
	}
	// A replacement can also be written as a literal string.
	fontMap := parsePDFFontMap(data)
	if fontMap.replacement > maxPDFFontMapReplacement {
		return fmt.Errorf("extractor: pdf: maximum font map character size exceeded")
	}
	if fontMap.resources > maxPDFFontMapResources {
		return fmt.Errorf("extractor: pdf: maximum font map resource count exceeded")
	}
	return nil
}
