package worker

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/pablocolson/k8shark/pkg/api"
)

type httpBody struct {
	preview   string
	observed  int64
	truncated bool
	state     api.HTTPBodyState
}

func (p *pipeline) readHTTPBody(r io.ReadCloser, encoding string, closeDelimited bool) httpBody {
	if r == http.NoBody {
		return httpBody{state: api.HTTPBodyComplete}
	}
	var preview bytes.Buffer
	limit := 0
	if p.captureBodies {
		limit = p.bodyCap
	}
	var result httpBody
	var buf [4096]byte
	for {
		n, err := r.Read(buf[:])
		result.observed += int64(n)
		if keep := min(n, limit-preview.Len()); keep > 0 {
			preview.Write(buf[:keep])
		}
		if err != nil {
			// Close on success only: net/http may try to drain after a read
			// error. It does not own the underlying captured connection.
			if err == io.EOF && !closeDelimited {
				err = r.Close()
			}
			result.state = api.HTTPBodyComplete
			if err != nil {
				result.state = api.HTTPBodyIncomplete
				if err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
					p.log.Debug("HTTP body framing interrupted", "err", err)
				}
			}
			break
		}
	}
	result.truncated = limit > 0 && result.observed > int64(limit)
	body, truncated := decompressBody(preview.String(), result.truncated, encoding, limit)
	result.preview, result.truncated = safeBody(body), truncated
	if result.state == api.HTTPBodyComplete && truncated {
		result.state = api.HTTPBodyTruncatedPreview
	}
	return result
}

func (b httpBody) apply(payload *api.Payload, trailers http.Header) {
	payload.Body, payload.Truncated = b.preview, b.truncated
	payload.Size = int(b.observed)
	payload.HTTP.BodyState, payload.HTTP.ObservedBytes = b.state, new(b.observed)
	if b.state == api.HTTPBodyComplete || b.state == api.HTTPBodyTruncatedPreview {
		payload.HTTP.Trailers = httpTrailers(trailers)
	}
}

func httpTrailers(trailers http.Header) map[string]string {
	var out map[string]string
	for _, name := range []string{"Grpc-Status", "Server-Timing", "Digest", "Content-Digest"} {
		if values := trailers.Values(name); len(values) > 0 {
			if out == nil {
				out = make(map[string]string)
			}
			out[strings.ToLower(name)] = truncate(values[0], 1024)
		}
	}
	return out
}

func isEventStream(contentType string) bool {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(media), "text/event-stream")
}
