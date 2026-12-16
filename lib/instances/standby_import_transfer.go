package instances

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync/atomic"

	"github.com/kernel/hypeman/lib/peertls"
	"github.com/kernel/hypeman/lib/standbyarchive"
	"golang.org/x/sys/unix"
)

func newStandbyPullClient(tlsConfig *tls.Config) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = tlsConfig
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// validateStandbyImportRequest checks the request before an import job starts, so
// a malformed request or an untrusted source is refused without starting one.
func (m *manager) validateStandbyImportRequest(req StandbyImportRequest) error {
	if validateInstanceName(req.ID) != nil || req.ImportID == "" || len(req.ImportID) > 128 {
		return fmt.Errorf("%w: valid id and import_id are required", ErrInvalidRequest)
	}
	u, err := url.Parse(req.SourceURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.EscapedPath() != "/instances/"+req.ID+"/export" || req.SourceBearerToken == "" {
		return fmt.Errorf("%w: source_url must be an HTTPS export URL for id, with a bearer token", ErrInvalidRequest)
	}
	// Checked before dialing; the TLS client config checks the same patterns again.
	if !peertls.MatchPeer(m.standbyImportPeers, u.Hostname()) {
		return fmt.Errorf("%w: source host does not match peering.peers", ErrInvalidRequest)
	}
	return nil
}

func (m *manager) pullStandbyExport(ctx context.Context, req StandbyImportRequest) (*http.Response, error) {
	if err := m.validateStandbyImportRequest(req); err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, req.SourceURL, nil)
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
	case http.StatusServiceUnavailable:
		return nil, fmt.Errorf("%w: source is at its export limit; retry later", ErrImportSource)
	}
	return nil, fmt.Errorf("%w: unexpected source response (%d)", ErrImportSource, resp.StatusCode)
}

// importStreamError reports transport failures and truncation as a canceled transfer,
// passes context and disk errors through, and treats the rest as archive content errors.
// The source sends a trailer only on success, so a failed or canceled export both
// arrive as truncation.
func importStreamError(wire *byteCounter, err error) error {
	var pathErr *os.PathError
	switch {
	case errors.Is(wire.err, context.Canceled), errors.Is(wire.err, context.DeadlineExceeded):
		return wire.err
	case wire.err != nil, errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return ErrImportSourceCanceled
	case errors.Is(err, standbyarchive.ErrInvalidArchive), errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, unix.ENOSPC), errors.As(err, &pathErr):
		return err
	}
	return fmt.Errorf("%w: %v", standbyarchive.ErrInvalidArchive, err)
}

type byteCounter struct {
	io.Reader
	touch func()        // extends the import's idle timeout on each read with data
	bytes *atomic.Int64 // read by status requests while the import runs
	err   error         // first non-EOF read error, i.e. a transport failure
}

func (r *byteCounter) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.bytes.Add(int64(n))
	if n > 0 {
		r.touch()
	}
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}
