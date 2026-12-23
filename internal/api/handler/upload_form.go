package handler

import (
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
)

// failedReadBody remembers the first error of its reads, other than the end.
type failedReadBody struct {
	io.ReadCloser
	err error
}

func (b *failedReadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.err == nil {
		b.err = err
	}
	return n, err
}

// readUploadFile limits the body and reads it as a form, and returns the only
// file part. It writes the refusal and reports false when the body is too large,
// is not a readable form, or has no usable file. The caller removes the form's
// temporary files, which a failed read has already removed.
func readUploadFile(rw http.ResponseWriter, r *http.Request, limit int64) (*multipart.FileHeader, bool) {
	body := &failedReadBody{ReadCloser: http.MaxBytesReader(rw, r.Body, limit)}
	r.Body = body
	if err := r.ParseMultipartForm(multipartMemoryBytes); err != nil {
		// The parser does not keep the error of a read in every part of a form, so
		// the body tells why it stopped.
		if body.err != nil {
			err = body.err
		}
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			writeJSONError(r.Context(), rw, http.StatusRequestEntityTooLarge, "validation", "request body exceeds maximum upload size")
		case errors.Is(err, os.ErrDeadlineExceeded):
			writeReadTimeout(r.Context(), rw)
		case errors.Is(err, http.ErrMissingBoundary):
			writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "Content-Type multipart/form-data requires a boundary parameter")
		default:
			writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "request body is not a valid multipart form")
		}
		return nil, false
	}
	files := r.MultipartForm.File["file"]
	switch {
	case len(files) == 0:
		writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "file field is required")
		return nil, false
	case len(files) > 1:
		writeJSONError(r.Context(), rw, http.StatusBadRequest, "validation", "file field must be supplied exactly once")
		return nil, false
	}
	if nameErr := validateFileName(files[0].Filename); nameErr != nil {
		writeJSONError(r.Context(), rw, http.StatusBadRequest, nameErr.Error, nameErr.Message)
		return nil, false
	}
	return files[0], true
}
