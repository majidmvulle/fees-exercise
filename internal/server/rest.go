package server

import (
	"net/http"
	"strings"
)

// statusWriter rewrites a 200 to 201 or 202 as it is written.
type statusWriter struct {
	http.ResponseWriter

	location    string
	wroteHeader bool
}

// restStatus gives REST responses the status codes their methods' meaning calls for, which the transcoder does not:
// it answers every success with 200.
//
//   - A POST whose response carries a Location header created that resource: 201 Created. The handler sets Location
//     only when it created something, so repeating a create, which returns the existing resource, stays 200.
//   - A POST to a ":close" custom method only starts the close, which completes asynchronously: 202 Accepted, with a
//     Location pointing at the bill, where GetBill shows the total once it is closed.
//
// Errors pass through untouched.
func restStatus(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost {
			next.ServeHTTP(w, request)

			return
		}

		writer := &statusWriter{ResponseWriter: w}
		if bill, closing := strings.CutSuffix(request.URL.Path, ":close"); closing {
			writer.location = bill
		}

		next.ServeHTTP(writer, request)
	})
}

// WriteHeader writes the status, turned into 201 or 202 when restStatus's rules call for it.
func (w *statusWriter) WriteHeader(status int) {
	if w.wroteHeader {
		w.ResponseWriter.WriteHeader(status)

		return
	}

	w.wroteHeader = true

	if status == http.StatusOK {
		switch {
		case w.location != "":
			status = http.StatusAccepted

			w.Header().Set("Location", w.location)
		case w.Header().Get("Location") != "":
			status = http.StatusCreated
		}
	}

	w.ResponseWriter.WriteHeader(status)
}

// Write writes body bytes, sending the status first if the handler has not.
func (w *statusWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}

	return w.ResponseWriter.Write(body) //nolint:wrapcheck // A ResponseWriter's errors are passed on as they are.
}

// Unwrap gives http.ResponseController the underlying writer, for flushing and deadlines.
func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
