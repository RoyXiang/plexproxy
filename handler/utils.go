package handler

import (
	"context"
	"mime"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"

	"github.com/RoyXiang/plexproxy/common"
)

type responseWriter struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (w *responseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func (w *responseWriter) Status() int {
	return w.status
}

func (w *responseWriter) BytesWritten() int {
	return w.bytes
}

func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func wrapResponseWriter(w http.ResponseWriter) *responseWriter {
	if nw, ok := w.(*responseWriter); ok {
		return nw
	}
	return &responseWriter{ResponseWriter: w}
}

func modifyResponse(resp *http.Response) error {
	var mediaType string
	if contentType := resp.Header.Get(headerContentType); contentType != "" {
		mediaType, _, _ = mime.ParseMediaType(contentType)
	}
	switch {
	case mediaType == "text/css",
		mediaType == "text/javascript",
		strings.HasPrefix(mediaType, "image/"),
		strings.HasPrefix(mediaType, "font/"):
		resp.Header.Set(headerCacheControl, "public, max-age=86400, s-maxage=259200")
	default:
		resp.Header.Set(headerCacheControl, "no-cache, no-store, no-transform, must-revalidate, private, max-age=0, s-maxage=0")
	}
	ensureVaryOrigin(resp.Header)
	return nil
}

func ensureVaryOrigin(headers http.Header) {
	for _, v := range headers.Values(headerVary) {
		for _, field := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(field), headerOrigin) {
				return
			}
		}
	}
	headers.Add(headerVary, headerOrigin)
}

func proxyErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	ctxErr := r.Context().Err()
	switch ctxErr {
	case context.Canceled:
		w.WriteHeader(http.StatusBadRequest)
	case context.DeadlineExceeded:
		w.WriteHeader(http.StatusGatewayTimeout)
	default:
		common.GetLogger().Printf("proxy error: %v\n%s", err, debug.Stack())
		w.WriteHeader(http.StatusInternalServerError)
	}
}

func cloneRequest(r *http.Request, headers http.Header, query url.Values) *http.Request {
	nr := r.Clone(r.Context())
	if headers != nil {
		nr.Header = headers
	}
	if query != nil {
		nr.URL.RawQuery = query.Encode()
		nr.RequestURI = nr.URL.RequestURI()
	}
	if fwd := getIP(headers); fwd != "" {
		nr.RemoteAddr = fwd
	}
	if scheme := getScheme(headers); scheme != "" {
		nr.URL.Scheme = scheme
	}
	return nr
}

func getIP(headers http.Header) (addr string) {
	if fwd := headers.Get(headerForwardedFor); fwd != "" {
		s := strings.Index(fwd, ", ")
		if s == -1 {
			s = len(fwd)
		}
		addr = fwd[:s]
	} else if fwd = headers.Get(headerRealIP); fwd != "" {
		addr = fwd
	}
	return
}

func getScheme(headers http.Header) (scheme string) {
	if proto := headers.Get(headerForwardedProto); proto != "" {
		scheme = strings.ToLower(proto)
	} else if proto = headers.Get(headerForwardedScheme); proto != "" {
		scheme = strings.ToLower(proto)
	}
	return
}

func getAcceptContentType(r *http.Request) string {
	accept := r.Header.Get(headerAccept)
	if accept == "" {
		return contentTypeXml
	}
	fields := strings.FieldsFunc(accept, func(r rune) bool {
		return r == ',' || r == ' '
	})
	for _, field := range fields {
		if field == contentTypeAny {
			continue
		}
		parts := strings.Split(field, "/")
		if len(parts) == 2 {
			return parts[1]
		}
	}
	return contentTypeXml
}

func hasHeaderToken(headers http.Header, key, token string) bool {
	for _, v := range headers.Values(key) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func isWebSocketUpgrade(r *http.Request) bool {
	return hasHeaderToken(r.Header, headerConnection, "upgrade") &&
		hasHeaderToken(r.Header, headerUpgrade, "websocket")
}
