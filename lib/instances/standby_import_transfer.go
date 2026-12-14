package instances

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"

	"github.com/kernel/hypeman/lib/standbyarchive"
	"golang.org/x/sys/unix"
)

// canonicalStandbyOrigins normalizes configured peers. Config validation rejects
// malformed entries at startup, so dropping them here cannot widen trust.
func canonicalStandbyOrigins(sources []string) []string {
	origins := make([]string, 0, len(sources))
	for _, source := range sources {
		if origin, err := standbyarchive.CanonicalOrigin(source); err == nil {
			origins = append(origins, origin)
		}
	}
	return origins
}

func newStandbyPullClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (m *manager) pullStandbyExport(ctx context.Context, req StandbyImportRequest) (*http.Response, error) {
	u, err := url.Parse(req.SourceURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.EscapedPath() != "/instances/"+req.ID+"/export" || req.SourceBearerToken == "" {
		return nil, fmt.Errorf("%w: source_url must be an HTTPS export URL for id, with a bearer token", ErrInvalidRequest)
	}
	origin, err := standbyarchive.CanonicalOrigin(u.Scheme + "://" + u.Host)
	if err != nil || !slices.Contains(m.standbyImportSources, origin) {
		return nil, fmt.Errorf("%w: source origin is not a trusted standby peer", ErrInvalidRequest)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrInvalidRequest
	}
	r.Header.Set("Accept", standbyarchive.MediaType)
	r.Header.Set("Authorization", "Bearer "+req.SourceBearerToken)
	resp, err := m.standbyPullClient.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, ErrImportSourceCanceled
		}
		return nil, ErrImportSource
	}
	if resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Type") == standbyarchive.MediaType {
		return resp, nil
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case 499:
		return nil, ErrImportSourceCanceled
	case http.StatusConflict:
		return nil, fmt.Errorf("%w: source instance is not in standby", ErrImportSource)
	}
	return nil, fmt.Errorf("%w: unexpected source response (%d)", ErrImportSource, resp.StatusCode)
}

// importStreamError classifies a failure while reading or extracting the export.
// Transport failures and truncation mean the transfer was canceled. Context and
// disk errors pass through unchanged. Remaining errors come from the archive contents.
func importStreamError(resp *http.Response, wire *byteCounter, err error) error {
	switch resp.Trailer.Get(standbyarchive.StatusTrailer) {
	case "failed":
		return ErrImportSource
	case "canceled":
		return ErrImportSourceCanceled
	}
	if errors.Is(wire.err, context.Canceled) || errors.Is(wire.err, context.DeadlineExceeded) {
		return wire.err
	}
	if wire.err != nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return ErrImportSourceCanceled
	}
	if errors.Is(err, standbyarchive.ErrInvalidArchive) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, unix.ENOSPC) {
		return err
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	return fmt.Errorf("%w: %v", standbyarchive.ErrInvalidArchive, err)
}

type byteCounter struct {
	io.Reader
	bytes int64
	// err is the first non-EOF error returned by the HTTP body, which is a transport failure.
	err error
}

func (r *byteCounter) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.bytes += int64(n)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}
