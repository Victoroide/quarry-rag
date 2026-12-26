package ocr

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Victoroide/quarry-rag/internal/domain"
	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/outage"
)

const (
	maxTikaAnswerBytes  = 8 << 20
	maxTikaHeaderBytes  = 64 << 10
	maxTikaVersionBytes = 1 << 10
	maxTikaDepth        = 64
	tikaCheckTimeout    = 5 * time.Second
	tikaDialTimeout     = 10 * time.Second
	tikaIdleTimeout     = 30 * time.Second
)

// ErrHardScan marks the error of a scan that the server could not read in time or that ended its parser. Its second
// counted attempt is the last.
var ErrHardScan = errors.New("ocr: the scan is hard to read")

type hardScan struct{ error }

func (e hardScan) Unwrap() []error { return []error{ErrHardScan, e.error} }

// ScanSource gives the file of a claimed scan and its number of pages.
type ScanSource interface {
	WaitingScan(context.Context, domain.Job) (file []byte, pages int, err error)
}

// Tika reads scans with an Apache Tika 4 server. Its errors hold fixed words and a status, but no address and nothing
// from an answer.
type Tika struct {
	base    string
	client  *http.Client
	timeout time.Duration
	scans   ScanSource
}

// NewTika creates a client for the server at base, which reads up to concurrency scans at once. timeout bounds one scan.
func NewTika(base string, timeout time.Duration, concurrency int, scans ScanSource) *Tika {
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: tikaDialTimeout}).DialContext,
		TLSHandshakeTimeout:    tikaDialTimeout,
		IdleConnTimeout:        tikaIdleTimeout,
		MaxIdleConnsPerHost:    concurrency + 1,
		MaxResponseHeaderBytes: maxTikaHeaderBytes,
		DisableCompression:     true,
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Tika{base: strings.TrimRight(base, "/"), client: client, timeout: timeout, scans: scans}
}

// Check asks the server for its version. Its error tells whether the server is away.
func (t *Tika) Check(ctx context.Context) error {
	answer, err := t.ask(ctx, tikaCheckTimeout, http.MethodGet, "/version", nil, "", maxTikaVersionBytes)
	if err != nil {
		return err
	}
	return outage.KeepStatus(statusError(answer.status), answer.status)
}

// scanType returns the type of a scan, which is a PDF unless the document says that it is a picture.
func scanType(job domain.Job) extractor.FileType {
	if job.Document.FileType != nil && extractor.IsPicture(extractor.FileType(*job.Document.FileType)) {
		return extractor.FileType(*job.Document.FileType)
	}
	return extractor.FileTypePDF
}

// Extract returns the text of a scan. A form feed separates its pages, as it does the slides of a presentation. A picture
// is one page.
func (t *Tika) Extract(ctx context.Context, job domain.Job) (string, error) {
	file, pages, err := t.scans.WaitingScan(ctx, job)
	if err != nil {
		return "", err
	}
	kind := scanType(job)
	answer, err := t.ask(ctx, t.timeout, http.MethodPut, "/tika/json/xml", file, extractor.ContentTypeFromFileType(kind), maxTikaAnswerBytes+1)
	if err != nil {
		return "", err
	}
	if answer.status != http.StatusOK {
		return "", answer.refusal()
	}
	if len(answer.body) > maxTikaAnswerBytes {
		return "", domain.Permanent(ErrTextLimit)
	}
	return tikaText(answer.body, pages, extractor.IsPicture(kind))
}

type serverAnswer struct {
	status int
	header http.Header
	body   []byte
}

// ask makes one request and reads up to most bytes of its answer. Both can take up to limit together.
func (t *Tika) ask(caller context.Context, limit time.Duration, method, path string, file []byte, contentType string, most int64) (*serverAnswer, error) {
	ctx, cancel := context.WithTimeout(caller, limit)
	defer cancel()
	var body io.Reader
	if file != nil {
		body = bytes.NewReader(file)
	}
	request, err := http.NewRequestWithContext(ctx, method, t.base+path, body)
	if err != nil {
		return nil, errors.New("ocr: the address of the text recognition server is not valid")
	}
	// An empty User-Agent is not sent.
	request.Header = http.Header{"Accept-Encoding": {"identity"}, "User-Agent": {""}}
	if file != nil {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := t.client.Do(request)
	if err != nil {
		return nil, connectionError(caller, ctx, err)
	}
	defer func() { _ = response.Body.Close() }()
	answer := &serverAnswer{status: response.StatusCode, header: response.Header}
	if answer.body, err = io.ReadAll(io.LimitReader(response.Body, most)); err != nil {
		return nil, connectionError(caller, ctx, err)
	}
	return answer, nil
}

// connectionError replaces the error of a connection, which names an address. ctx is that of the request.
func connectionError(caller, ctx context.Context, err error) error {
	if callerErr := caller.Err(); callerErr != nil {
		return callerErr
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return hardScan{outage.Unanswered(caller, fmt.Errorf("ocr: the text recognition server did not answer within OCR_TIMEOUT: %w", context.DeadlineExceeded))}
	}
	text := "ocr: no answer from the text recognition server"
	if cause := domain.ClassifyNetError(err); cause != domain.NetCauseNone {
		text += ": " + cause.String()
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF // A connection that ends in the answer is lost like one that ends before it.
	}
	return outage.Keep(errors.New(text), err)
}

func statusError(code int) error {
	if code >= 200 && code < 400 {
		return nil
	}
	return fmt.Errorf("ocr: the text recognition server answered with status %d", code)
}

// refusal is the error for an answer without a text.
func (a *serverAnswer) refusal() error {
	code := a.status
	switch code {
	case http.StatusTooManyRequests:
		seconds, err := strconv.Atoi(a.header.Get("Retry-After"))
		if err != nil || seconds < 0 {
			seconds = 0
		}
		return fmt.Errorf("ocr: the text recognition server is busy: %w", domain.UpstreamThrottled(time.Duration(min(seconds, 3600))*time.Second))
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return domain.Permanent(fmt.Errorf("ocr: the text recognition server refused the file (status %d)", code))
	case http.StatusServiceUnavailable:
		var own struct{ Status string }
		if json.Unmarshal(a.body, &own) == nil && own.Status != "" {
			return hardScan{fmt.Errorf("ocr: the text recognition server stopped while it read the file (status %d)", code)}
		}
	}
	return outage.KeepStatus(fmt.Errorf("ocr: the text recognition server answered with status %d", code), code)
}

var errTikaAnswer = errors.New("ocr: the answer is not readable")

// tikaText returns the text of an answer that has every page of the scan. The answer for a picture has no pages, only the
// text that was recognized.
func tikaText(body []byte, pages int, picture bool) (string, error) {
	var answer map[string]json.RawMessage
	if json.Unmarshal(body, &answer) != nil {
		return "", errTikaAnswer
	}
	var content string
	contentErr := json.Unmarshal(answer["tk:content"], &content)
	var texts []string
	var err error
	if picture {
		texts, err = tikaPictureTexts(content)
	} else {
		texts, err = tikaPageTexts(content)
	}
	late, faulty := tikaMarks(answer)
	switch {
	case late:
		return "", hardScan{errors.New("ocr: the text recognition server ran out of time" + emptyPages(texts))}
	case faulty:
		return "", domain.Permanent(errors.New("ocr: the text recognition server reported an error in the file" + emptyPages(texts)))
	case contentErr != nil:
		return "", errTikaAnswer
	case err != nil:
		return "", err
	case len(texts) != pages:
		return "", domain.Permanent(fmt.Errorf("ocr: the text recognition server returned %d of %d pages", len(texts), pages))
	}
	text := strings.Join(texts, domain.SlideBreak)
	if len(text) > domain.MaxContentBytes {
		return "", domain.Permanent(ErrTextLimit)
	}
	readable := 0
	for _, page := range texts {
		readable += len(page)
	}
	if readable < domain.MinPDFTextBytes {
		return "", domain.Permanent(ErrNoText)
	}
	return text, nil
}

// tikaMarks reports whether an answer says that time ran out, and whether it says that something was not read.
func tikaMarks(answer map[string]json.RawMessage) (late, faulty bool) {
	for key, value := range answer {
		switch {
		case key == "tk:task-deadline-reached":
			late = true
		case strings.HasPrefix(key, "tk:exception:"):
			faulty = true
			late = late || bytes.Contains(value, []byte("TikaTimeoutException"))
		case key == "tk:ocr-warnings", key == "tk:rendering:failed-page", key == "tk:write-limit-reached":
			faulty = true
		}
	}
	return late, faulty
}

// emptyPages names the pages without text, for a reason that an operator reads.
func emptyPages(texts []string) string {
	var ranges []string
	for i := 0; i < len(texts); i++ {
		if texts[i] != "" {
			continue
		}
		first := i + 1
		for i+1 < len(texts) && texts[i+1] == "" {
			i++
		}
		if first == i+1 {
			ranges = append(ranges, strconv.Itoa(first))
		} else {
			ranges = append(ranges, fmt.Sprintf("%d-%d", first, i+1))
		}
	}
	const most = 20
	if len(ranges) == 0 {
		return ""
	}
	more := ""
	if len(ranges) > most {
		ranges, more = ranges[:most], " and more"
	}
	return "; pages without text: " + strings.Join(ranges, ", ") + more
}

// tikaPageTexts returns the text of each page in Tika's XHTML, without bookmarks and attached files. An empty element
// names an attached file, and its text follows, also with pages of its own. For a file of the document it follows after the
// last page, and for one of a page inside of that page, before the recognized text of the page itself.
func tikaPageTexts(content string) ([]string, error) {
	decoder := xml.NewDecoder(strings.NewReader(content))
	var texts []string
	var page bytes.Buffer
	depth, pageDepth, skipDepth, size := 0, 0, 0, 0
	ended := false            // An attached file followed the last page.
	attached, own := false, 0 // A file is attached to this page, whose own text before it has this length.
	for {
		token, err := decoder.RawToken()
		if errors.Is(err, io.EOF) && depth == 0 {
			return texts, nil
		}
		if err != nil {
			return nil, errTikaAnswer
		}
		switch element := token.(type) {
		case xml.StartElement:
			depth++
			if depth > maxTikaDepth {
				return nil, errTikaAnswer
			}
			switch {
			case pageDepth == 0 && isAttachment(element):
				ended = true
			case pageDepth == 0 && !ended && hasClass(element, "page"):
				pageDepth, attached = depth, false
				page.Reset()
			case pageDepth > 0 && !attached && isAttachment(element):
				attached, own, skipDepth = true, page.Len(), pageDepth
			case pageDepth > 0 && attached && depth == pageDepth+1 && hasClass(element, "ocr"):
				page.Truncate(own)
				skipDepth = 0
			case pageDepth > 0 && skipDepth == 0 && hasClass(element, "embedded"):
				skipDepth = depth
			}
			startLine(&page, element.Name.Local)
		case xml.EndElement:
			if depth == 0 {
				return nil, errTikaAnswer
			}
			if depth == skipDepth {
				skipDepth = 0
			}
			if depth == pageDepth {
				if len(texts) == domain.MaxPDFPages {
					return nil, errTikaAnswer
				}
				texts, pageDepth = append(texts, strings.TrimSpace(page.String())), 0
			}
			startLine(&page, element.Name.Local)
			depth--
		case xml.CharData:
			if pageDepth == 0 || skipDepth > 0 {
				continue
			}
			if size += len(element); size > domain.MaxContentBytes {
				return nil, domain.Permanent(ErrTextLimit)
			}
			page.Write(element)
		}
	}
}

// isAttachment reports whether an element names a file that is attached to the document or to a page.
func isAttachment(element xml.StartElement) bool {
	return hasClass(element, "embedded") && slices.ContainsFunc(element.Attr, func(a xml.Attr) bool {
		return a.Name.Local == "source" && (a.Value == "attachment" || a.Value == "annotationFileAttachment")
	})
}

func hasClass(element xml.StartElement, class string) bool {
	return slices.ContainsFunc(element.Attr, func(a xml.Attr) bool {
		return a.Name.Local == "class" && slices.Contains(strings.Fields(a.Value), class)
	})
}

// startLine ends the line of the text before and after an element that has lines of its own.
func startLine(page *bytes.Buffer, element string) {
	switch element {
	case "p", "div", "br", "li", "tr":
		if text := page.Bytes(); len(text) > 0 && text[len(text)-1] != '\n' {
			page.WriteByte('\n')
		}
	}
}

// tikaPictureTexts returns the one text of a picture in Tika's XHTML: what its elements of the class ocr hold, or the
// text of the body if it has none. The head is left out.
func tikaPictureTexts(content string) ([]string, error) {
	decoder := xml.NewDecoder(strings.NewReader(content))
	var recognized, body bytes.Buffer
	depth, ocrDepth, headDepth, size := 0, 0, 0, 0
	seen := false // An element of the class ocr was there.
	for {
		token, err := decoder.RawToken()
		if errors.Is(err, io.EOF) && depth == 0 {
			if seen {
				return []string{strings.TrimSpace(recognized.String())}, nil
			}
			return []string{strings.TrimSpace(body.String())}, nil
		}
		if err != nil {
			return nil, errTikaAnswer
		}
		switch element := token.(type) {
		case xml.StartElement:
			depth++
			if depth > maxTikaDepth {
				return nil, errTikaAnswer
			}
			switch {
			case headDepth == 0 && element.Name.Local == "head":
				headDepth = depth
			case ocrDepth == 0 && hasClass(element, "ocr"):
				ocrDepth, seen = depth, true
			}
			startLine(&body, element.Name.Local)
			if ocrDepth > 0 {
				startLine(&recognized, element.Name.Local)
			}
		case xml.EndElement:
			if depth == 0 {
				return nil, errTikaAnswer
			}
			startLine(&body, element.Name.Local)
			if ocrDepth > 0 {
				startLine(&recognized, element.Name.Local)
			}
			switch depth {
			case headDepth:
				headDepth = 0
			case ocrDepth:
				ocrDepth = 0
			}
			depth--
		case xml.CharData:
			if headDepth > 0 {
				continue
			}
			if size += len(element); size > domain.MaxContentBytes {
				return nil, domain.Permanent(ErrTextLimit)
			}
			body.Write(element)
			if ocrDepth > 0 {
				recognized.Write(element)
			}
		}
	}
}
