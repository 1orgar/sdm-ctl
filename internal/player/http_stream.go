package player

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// ErrSeekUnsupported is returned when seeking on a live stream or server that does not support HTTP Range.
var ErrSeekUnsupported = errors.New("stream does not support seeking")

// httpStream is a buffered HTTP reader that tracks exact byte offsets and implements io.ReadSeekCloser
// using HTTP Range requests when Content-Length is known.
type httpStream struct {
	ctx           context.Context
	client        *http.Client
	url           string
	contentType   string
	contentLength int64
	acceptRanges  bool

	body io.ReadCloser
	br   *bufio.Reader
	pos  int64
}

func openHTTPStream(ctx context.Context, client *http.Client, url string) (*httpStream, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build http request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch stream %s: %w", url, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("stream HTTP %d %s", resp.StatusCode, resp.Status)
	}

	ar := resp.Header.Get("Accept-Ranges")
	return &httpStream{
		ctx:           ctx,
		client:        client,
		url:           url,
		contentType:   resp.Header.Get("Content-Type"),
		contentLength: resp.ContentLength, // -1 for chunked/live streams
		acceptRanges:  ar != "none" && resp.ContentLength > 0,
		body:          resp.Body,
		br:            bufio.NewReaderSize(resp.Body, 256*1024),
		pos:           0,
	}, nil
}

func (s *httpStream) ContentType() string  { return s.contentType }
func (s *httpStream) ContentLength() int64 { return s.contentLength }
func (s *httpStream) Position() int64      { return s.pos }
func (s *httpStream) Seekable() bool       { return s.acceptRanges && s.contentLength > 0 }

func (s *httpStream) Peek(n int) ([]byte, error) {
	return s.br.Peek(n)
}

func (s *httpStream) Read(p []byte) (int, error) {
	n, err := s.br.Read(p)
	s.pos += int64(n)
	return n, err
}

func (s *httpStream) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = s.pos + offset
	case io.SeekEnd:
		if s.contentLength < 0 {
			return s.pos, ErrSeekUnsupported
		}
		target = s.contentLength + offset
	default:
		return s.pos, fmt.Errorf("invalid whence %d", whence)
	}

	if target < 0 {
		return s.pos, errors.New("negative seek offset")
	}
	if target == s.pos {
		return s.pos, nil
	}

	// Fast path: forward seek within already-buffered bytes avoids a network round-trip.
	if target > s.pos && target-s.pos <= int64(s.br.Buffered()) {
		n, err := s.br.Discard(int(target - s.pos))
		s.pos += int64(n)
		return s.pos, err
	}

	if !s.Seekable() {
		return s.pos, ErrSeekUnsupported
	}
	if target > s.contentLength {
		target = s.contentLength
	}

	req, err := http.NewRequestWithContext(s.ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return s.pos, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", target))

	resp, err := s.client.Do(req)
	if err != nil {
		return s.pos, fmt.Errorf("http range seek: %w", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		s.acceptRanges = false
		return s.pos, fmt.Errorf("%w (server returned HTTP %d)", ErrSeekUnsupported, resp.StatusCode)
	}

	_ = s.body.Close()
	s.body = resp.Body
	s.br.Reset(resp.Body)
	s.pos = target
	return s.pos, nil
}

func (s *httpStream) Close() error {
	if s.body != nil {
		err := s.body.Close()
		s.body = nil
		return err
	}
	return nil
}
