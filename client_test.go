package httpcache_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/nussjustin/httpcache"
	"github.com/nussjustin/httpcache/httpcachestore/memstore"
	"github.com/nussjustin/httpcache/httpcacheutil"
)

func headerEqual(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}

	for k := range a {
		if !slices.Equal(a[k], b[k]) {
			return false
		}
	}

	return true
}

type errReader struct{ err error }

func newBytesOrErrReader(body []byte, err error) io.Reader {
	if err == nil {
		return bytes.NewReader(body)
	}
	return errReader{err: err}
}

func (r errReader) Read([]byte) (n int, err error) {
	if r.err != nil {
		return 0, r.err
	}

	return 0, errors.New("read error")
}

type roundTripperFunc func(req *http.Request) (*http.Response, error)

// Do implements the [github.com/nussjustin/httpcache.HTTPClient] interface.
func (f roundTripperFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type testStore struct {
	wrapped           httpcache.Store
	failOnGet         bool
	failOnStore       bool
	invalidated       map[string][]string
	invalidatedGroups map[string][]string
	stored            int
}

var errStoreFail = errors.New("fail on store")

func (t *testStore) Get(ctx context.Context, req *httpcache.RequestData) (resp *httpcache.ResponseData, detail string, err error) {
	if t.failOnGet {
		return nil, "fail-on-get", errStoreFail
	}
	resp, _, err = t.wrapped.Get(ctx, req)
	if resp != nil {
		detail = "hit"
	} else {
		detail = "miss"
	}
	return
}

func (t *testStore) Invalidate(ctx context.Context, origin httpcacheutil.Origin, urls ...url.URL) error {
	for _, u := range urls {
		if t.invalidated == nil {
			t.invalidated = make(map[string][]string)
		}
		t.invalidated[origin.String()] = append(t.invalidated[origin.String()], u.String())
	}
	return t.wrapped.Invalidate(ctx, origin, urls...)
}

func (t *testStore) InvalidateGroups(ctx context.Context, origin httpcacheutil.Origin, groups ...string) error {
	if t.invalidatedGroups == nil {
		t.invalidatedGroups = make(map[string][]string)
	}
	t.invalidatedGroups[origin.String()] = append(t.invalidatedGroups[origin.String()], groups...)
	return t.wrapped.InvalidateGroups(ctx, origin, groups...)
}

func (t *testStore) Set(ctx context.Context, req *httpcache.RequestData, resp *httpcache.ResponseData) (detail string, err error) {
	t.stored++
	if t.failOnStore {
		return "fail-on-store", errStoreFail
	}
	return t.wrapped.Set(ctx, req, resp)
}

type testRequest struct {
	Method    string
	URL       url.URL
	Header    http.Header
	Body      []byte
	BodyError error
	Trailer   http.Header
}

func (t *testRequest) HTTPRequest() *http.Request {
	or := func(a, b string) string {
		if a == "" {
			return b
		}
		return a
	}

	method := or(t.Method, http.MethodGet)

	url_ := new(t.URL)
	url_.Host = or(url_.Host, "localhost")
	url_.Path = or(url_.Path, "/")
	url_.Scheme = or(url_.Scheme, "https")

	header := maps.Clone(t.Header)
	if header == nil {
		header = make(http.Header)
	}

	var getBody func() (io.ReadCloser, error)
	var body io.ReadCloser

	if t.Body != nil {
		getBody = func() (io.ReadCloser, error) {
			return io.NopCloser(newBytesOrErrReader(t.Body, t.BodyError)), nil
		}
		body, _ = getBody()
	}

	trailer := maps.Clone(t.Trailer)

	return &http.Request{
		Method:  method,
		URL:     url_,
		Header:  header,
		Body:    body,
		GetBody: getBody,
		Trailer: trailer,
	}
}

type testResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	BodyError  error
	Trailer    http.Header
}

func (t *testResponse) statusCode() int {
	if t.StatusCode == 0 {
		return http.StatusOK
	}
	return t.StatusCode
}

func (t *testResponse) HTTPResponse(req *http.Request) *http.Response {
	status := t.StatusCode
	if status == 0 {
		status = http.StatusOK
	}

	header := maps.Clone(t.Header)
	if header == nil {
		header = make(http.Header)
	}

	trailer := maps.Clone(t.Trailer)

	return &http.Response{
		Status:     http.StatusText(status),
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(newBytesOrErrReader(t.Body, t.BodyError)),
		Trailer:    trailer,
		Request:    req,
	}
}

func (t *testResponse) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	maps.Copy(w.Header(), t.Header)
	maps.Copy(w.Header(), t.Trailer)
	if keys := slices.Collect(maps.Keys(t.Trailer)); len(keys) != 0 {
		w.Header()["Trailer"] = keys
	}

	if t.StatusCode != 0 {
		w.WriteHeader(t.StatusCode)
	}

	_, _ = w.Write(t.Body)
}

func TestClient_Do(t *testing.T) {
	t.Run("without cache status", func(t *testing.T) {
		testClientDo(t, false)
	})

	t.Run("with cache status", func(t *testing.T) {
		testClientDo(t, true)
	})
}

func testClientDo(t *testing.T, withCacheStatus bool) {
	type transaction struct {
		origReq *testRequest

		forwardedReq        *testRequest
		forwardedReqResp    *testResponse
		forwardedReqRespErr bool

		restoredResp *testResponse

		storeFailOnGet   bool
		storeFailOnStore bool

		wantDetail            string
		wantForwarded         httpcache.ForwardedReason
		wantForwardedStatus   int
		wantHit               bool
		wantInvalidated       map[string][]string
		wantInvalidatedGroups map[string][]string
		wantStored            bool
		wantTTL               time.Duration

		before func(tx *transaction, start time.Time)
	}

	type testCase struct {
		name   string
		config httpcache.Config
		txs    []transaction
	}

	tests := []testCase{
		{
			name: "fresh cached response",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{},

					restoredResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Minute,
				},
			},
		},
		{
			name: "expired response",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq:     &testRequest{},
					forwardedReqResp: &testResponse{Header: http.Header{"Cache-Control": []string{"public, max-age=60"}}},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{},

					forwardedReq:     &testRequest{},
					forwardedReqResp: &testResponse{Header: http.Header{"Cache-Control": []string{"public, max-age=60"}}},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "stale cached response validated by etag",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my tag"`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
							"If-None-Match": []string{`"my tag"`},
						},
					},
					forwardedReqResp: &testResponse{
						StatusCode: http.StatusNotModified,
					},

					restoredResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my tag"`},
						},
					},

					wantDetail:          "hit",
					wantForwarded:       httpcache.ForwardedReasonStale,
					wantForwardedStatus: http.StatusNotModified,
				},
			},
		},
		{
			name: "stale cached response validated by weak etag",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`W/"my tag"`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
							"If-None-Match": []string{`"my tag"`},
						},
					},
					forwardedReqResp: &testResponse{
						StatusCode: http.StatusNotModified,
					},

					restoredResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`W/"my tag"`},
						},
					},

					wantDetail:          "hit",
					wantForwarded:       httpcache.ForwardedReasonStale,
					wantForwardedStatus: http.StatusNotModified,
				},
			},
		},
		{
			name: "failed validation by etag",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my tag"`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
							"If-None-Match": []string{`"my tag"`},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"other tag"`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonStale,
					wantStored:    true,
				},
			},
		},
		{
			name: "stale cached response validated by last-modified",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control":     []string{"max-stale=30"},
							"If-Modified-Since": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},
					forwardedReqResp: &testResponse{
						StatusCode: http.StatusNotModified,
					},

					restoredResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=60"},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantDetail:          "hit",
					wantForwarded:       httpcache.ForwardedReasonStale,
					wantForwardedStatus: http.StatusNotModified,
				},
			},
		},
		{
			name: "failed validation by last-modified",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control":     []string{"max-stale=30"},
							"If-Modified-Since": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Last-Modified": []string{`Mon, 03 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonStale,
					wantStored:    true,
				},
			},
		},
		{
			name: "stale cached response validated by etag and last-modified",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my etag"`},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control":     []string{"max-stale=30"},
							"If-Modified-Since": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
							"If-None-Match":     []string{`"my etag"`},
						},
					},
					forwardedReqResp: &testResponse{
						StatusCode: http.StatusNotModified,
					},

					restoredResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my etag"`},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantDetail:          "hit",
					wantForwarded:       httpcache.ForwardedReasonStale,
					wantForwardedStatus: http.StatusNotModified,
				},
			},
		},
		{
			name: "failed validation by etag only",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my etag"`},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control":     []string{"max-stale=30"},
							"If-Modified-Since": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
							"If-None-Match":     []string{`"my etag"`},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"other etag"`},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonStale,
					wantStored:    true,
				},
			},
		},
		{
			name: "failed validation by last-modified only",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my etag"`},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control":     []string{"max-stale=30"},
							"If-Modified-Since": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
							"If-None-Match":     []string{`"my etag"`},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my etag"`},
							"Last-Modified": []string{`Mon, 03 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonStale,
					wantStored:    true,
				},
			},
		},
		{
			name: "failed validation by etag and last-modified",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my etag"`},
							"Last-Modified": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control":     []string{"max-stale=30"},
							"If-Modified-Since": []string{`Mon, 02 Jan 2006 15:04:05 GMT`},
							"If-None-Match":     []string{`"my etag"`},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"other etag"`},
							"Last-Modified": []string{`Mon, 03 Jan 2006 15:04:05 GMT`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonStale,
					wantStored:    true,
				},
			},
		},
		{
			name: "expires header",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,

					before: func(tx *transaction, start time.Time) {
						tx.forwardedReqResp.Header.Set("Expires", start.Add(time.Hour).UTC().Format(http.TimeFormat))
					},
				},
				{
					origReq: &testRequest{},

					restoredResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Hour - time.Minute,

					before: func(tx *transaction, start time.Time) {
						tx.restoredResp.Header.Set("Expires", start.Add(time.Hour).UTC().Format(http.TimeFormat))
					},
				},
			},
		},
		{
			name: "invalid expires header",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq:     &testRequest{},
					forwardedReqResp: &testResponse{Header: http.Header{"Cache-Control": []string{"public"}, "Expires": []string{"0"}}},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{},

					forwardedReq:     &testRequest{},
					forwardedReqResp: &testResponse{Header: http.Header{"Cache-Control": []string{"public"}, "Expires": []string{"0"}}},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "only if cached",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"only-if-cached"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"only-if-cached"},
						},
					},
					forwardedReqResp: &testResponse{
						StatusCode: http.StatusGatewayTimeout,
					},

					wantDetail:    "miss",
					wantForwarded: httpcache.ForwardedReasonMiss,
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"only-if-cached"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"only-if-cached"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Minute,
				},
			},
		},
		{
			name: "no-store response",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120, no-store"},
						},
					},

					wantDetail:    "miss",
					wantForwarded: httpcache.ForwardedReasonMiss,
				},
			},
		},
		{
			name: "uncacheable headers removed",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control":      []string{"public, max-age=120"},
							"Proxy-Authenticate": []string{"Basis"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Minute,
				},
			},
		},
		{
			name: "unsupported method",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded:   httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{"https://localhost": {"https://localhost/"}},
				},
			},
		},
		{
			name: "custom supported method",
			config: httpcache.Config{
				SupportedRequestMethods: []string{"POST"},
			},
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded:   httpcache.ForwardedReasonMiss,
					wantInvalidated: map[string][]string{"https://localhost": {"https://localhost/"}},
					wantStored:      true,
				},
			},
		},
		{
			name: "request with body",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("second request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("second request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("second request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("second request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Minute,
				},
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"180"},
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Minute,
				},
			},
		},
		{
			name: "request with body on ignored method",
			config: httpcache.Config{
				RequestMethodsWithoutBody: []string{"QUERY"},
			},
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("first request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    3 * time.Minute,
				},
				// Different body, but response should still come from cache
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("second request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("second request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"120"},
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    2 * time.Minute,
				},
			},
		},
		{
			name: "request with body on default ignored method",
			txs: []transaction{
				{
					origReq: &testRequest{
						Body: []byte("first request body"),
					},

					forwardedReq: &testRequest{
						Body: []byte("first request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Body: []byte("first request body"),
					},

					forwardedReq: &testRequest{
						Body: []byte("first request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    3 * time.Minute,
				},
				// Different body, but response should still come from cache
				{
					origReq: &testRequest{
						Body: []byte("second request body"),
					},

					forwardedReq: &testRequest{
						Body: []byte("second request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"120"},
							"Cache-Control": []string{"public, max-age=240"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    2 * time.Minute,
				},
			},
		},
		{
			name: "expect header set",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Expect": []string{"100-continue"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Expect": []string{"100-continue"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonRequest,
				},
			},
		},
		{
			name: "request error",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq:        &testRequest{},
					forwardedReqRespErr: true,
				},
			},
		},
		{
			name: "request error on validation",
			txs: []transaction{
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},

					forwardedReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
						},
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=60"},
							"Etag":          []string{`"my tag"`},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Header: http.Header{
							"Cache-Control": []string{"max-stale=30"},
							"If-None-Match": []string{`"my tag"`},
						},
					},

					forwardedReq:        &testRequest{},
					forwardedReqRespErr: true,
				},
			},
		},
		{
			name: "error when retrieving from store",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					storeFailOnGet: true,

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "error when storing",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					storeFailOnStore: true,

					wantStored:    true,
					wantDetail:    "miss",
					wantForwarded: httpcache.ForwardedReasonMiss,
				},
			},
		},
		{
			name: "error when reading request body",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method:    "QUERY",
						Body:      []byte("request body"),
						BodyError: errors.New("failed to read body"),
					},
				},
			},
		},
		{
			name:   "fresh cached response with heuristic freshness lifetime",
			config: httpcache.Config{HeuristicFreshnessLifetime: 2 * time.Minute},
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Age":           []string{"60"},
							"Cache-Control": []string{"public"},
						},
					},

					wantDetail: "hit",
					wantHit:    true,
					wantTTL:    time.Minute,
				},
			},
		},
		{
			name: "response invalidated",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{},

					wantForwarded:   httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{"https://localhost": {"https://localhost/"}},
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "response invalidated for custom unsafe method",
			config: httpcache.Config{IsSafeMethodFunc: func(string) bool {
				return false
			}},
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded:   httpcache.ForwardedReasonMiss,
					wantInvalidated: map[string][]string{"https://localhost": {"https://localhost/"}},
					wantStored:      true,
				},
			},
		},
		{
			name: "response invalidated with content-location and location",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Content-Location": []string{
								"https://localhost/content-location-1",
								"https://localhost/content-location-2",
							},
							"Location": []string{
								"https://localhost/location-1",
								"https://localhost/location-2",
							},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{
						"https://localhost": {
							"https://localhost/",
							"https://localhost/content-location-1",
							"https://localhost/content-location-2",
							"https://localhost/location-1",
							"https://localhost/location-2",
						},
					},
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "response invalidation skips invalid content-location and location",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Content-Location": []string{
								"://://://",
								"https://localhost/content-location-2",
								"https://localhost:99999/content-location-3",
							},
							"Location": []string{
								"://://://",
								"https://localhost/location-2",
								"https://localhost:99999/location-2",
							},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{
						"https://localhost": {
							"https://localhost/",
							"https://localhost/content-location-2",
							"https://localhost/location-2",
						},
					},
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "response invalidation ignores content-location and location with other origins",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Content-Location": []string{
								"https://other/content-location-1",
							},
							"Location": []string{
								"https://localhost/location-1",
								"https://localhost:443/location-2",
								"https://localhost:10443/location-2",
								"http://localhost/location-3",
							},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{
						"https://localhost": {
							"https://localhost/",
							"https://localhost/location-1",
							"https://localhost:443/location-2",
						},
					},
				},
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "response not invalidated on error",
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						StatusCode: http.StatusNotFound,
					},

					wantForwarded: httpcache.ForwardedReasonMethod,
				},
			},
		},
		{
			name: "response invalidated for cache groups",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control":            []string{"public, max-age=120"},
							"Cache-Group-Invalidation": []string{`"group-a";parameter=ignored, "group-b"`},
						},
					},

					wantForwarded:         httpcache.ForwardedReasonMethod,
					wantInvalidated:       map[string][]string{"https://localhost": {"https://localhost/"}},
					wantInvalidatedGroups: map[string][]string{"https://localhost": {"group-a", "group-b"}},
				},
			},
		},
		{
			name: "response invalidated for cache groups and custom unsafe method",
			config: httpcache.Config{IsSafeMethodFunc: func(string) bool {
				return false
			}},
			txs: []transaction{
				{
					origReq: &testRequest{},

					forwardedReq: &testRequest{},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control":            []string{"public, max-age=120"},
							"Cache-Group-Invalidation": []string{`"group-a", "group-b"`},
						},
					},

					wantForwarded:         httpcache.ForwardedReasonMiss,
					wantInvalidated:       map[string][]string{"https://localhost": {"https://localhost/"}},
					wantInvalidatedGroups: map[string][]string{"https://localhost": {"group-a", "group-b"}},
					wantStored:            true,
				},
			},
		},
		{
			name: "response not invalidated for invalid cache group header",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control":            []string{"public, max-age=120"},
							"Cache-Group-Invalidation": []string{`("list")`},
						},
					},

					wantForwarded:   httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{"https://localhost": {"https://localhost/"}},
				},
			},
		},
		{
			name: "response not invalidated for invalid cache groups",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "POST",
					},

					forwardedReq: &testRequest{
						Method: "POST",
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control":            []string{"public, max-age=120"},
							"Cache-Group-Invalidation": []string{`"valid-1", invalid, "valid-2"`},
						},
					},

					wantForwarded:   httpcache.ForwardedReasonMethod,
					wantInvalidated: map[string][]string{"https://localhost": {"https://localhost/"}},
				},
			},
		},
		// Tests for read optimizations
		{
			name: "body from bytes.Buffer",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
						Body: []byte("response body"),
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "body from bytes.Reader",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
						Body: []byte("response body"),
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
		{
			name: "body from strings.Reader",
			txs: []transaction{
				{
					origReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("request body"),
					},

					forwardedReq: &testRequest{
						Method: "QUERY",
						Body:   []byte("request body"),
					},
					forwardedReqResp: &testResponse{
						Header: http.Header{
							"Cache-Control": []string{"public, max-age=120"},
						},
						Body: []byte("response body"),
					},

					wantForwarded: httpcache.ForwardedReasonMiss,
					wantStored:    true,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tt.config.Name = "my-cache"

				if withCacheStatus {
					tt.config.AddCacheStatus = true
				}

				var sharedStore memstore.Store

				for _, tx := range tt.txs {
					if tx.before != nil {
						tx.before(&tx, time.Now())
					}
				}

				for i, tx := range tt.txs {
					store := &testStore{
						wrapped:     &sharedStore,
						failOnGet:   tx.storeFailOnGet,
						failOnStore: tx.storeFailOnStore,
					}

					server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if tx.forwardedReq == nil {
							t.Errorf("Tx %d: unexpected request", i)
							return
						}

						if tx.forwardedReqRespErr {
							c, _, err := http.NewResponseController(w).Hijack()
							if err != nil {
								t.Errorf("failed to hijack connection: %v", err)
								return
							}
							_ = c.Close()
							return
						}

						wantReq := tx.forwardedReq.HTTPRequest()

						if got, want := req.Method, wantReq.Method; got != want {
							t.Errorf("Tx %d: Server: got method = %s, want %s", i, got, want)
						}

						if got, want := wantReq.URL.ResolveReference(req.URL).String(), wantReq.URL.String(); got != want {
							t.Errorf("Tx %d: Server: got URL = %s, want %s", i, got, want)
						}

						// Added by net/http
						req.Header.Del("Accept-Encoding")
						req.Header.Del("Content-Length")
						req.Header.Del("User-Agent")

						if diff := cmp.Diff(wantReq.Header, req.Header); diff != "" {
							t.Errorf("Tx %d: Server: header mismatch (-want +got):\n%s", i, diff)
						}

						gotBody, err := io.ReadAll(req.Body)
						if err != nil {
							t.Errorf("Tx %d: Server: failed to read body: %s", i, err)
						}

						if diff := cmp.Diff(string(tx.forwardedReq.Body), string(gotBody)); diff != "" {
							t.Errorf("Tx %d: Server: body mismatch (-want +got):\n%s", i, diff)
						}

						if diff := cmp.Diff(wantReq.Trailer, req.Trailer); diff != "" {
							t.Errorf("Tx %d: Server: trailer mismatch (-want +got):\n%s", i, diff)
						}

						tx.forwardedReqResp.ServeHTTP(w, req)
					}))

					wantResp := tx.forwardedReqResp

					// Stale cache entry that was validated
					if tx.restoredResp != nil {
						wantResp = tx.restoredResp
					}

					resp, err := (&httpcache.Client{
						Config:     tt.config,
						HTTPClient: server.Client(),
						Store:      store,
					}).Do(tx.origReq.HTTPRequest().WithContext(t.Context()))
					if err != nil {
						if errors.Is(err, tx.origReq.BodyError) {
							continue
						}

						if wantResp != nil && errors.Is(err, wantResp.BodyError) {
							continue
						}

						if !tx.wantHit && tx.forwardedReqRespErr {
							continue
						}

						t.Fatalf("Tx %d: Client: got error: %s", i, err)
					} else if tx.forwardedReqRespErr {
						t.Fatalf("Tx %d: Client: expected error, got none", i)
					}

					var respBody []byte

					if resp.Body != nil {
						respBody, err = io.ReadAll(resp.Body)
						if err != nil && wantResp.BodyError == nil {
							t.Errorf("Tx %d: Client: failed to read response body: %v", i, err)
						} else if !errors.Is(err, wantResp.BodyError) {
							t.Errorf("Tx %d: Client: got error %v when reading response body, want %v", i, err, wantResp.BodyError)
						}
						_ = resp.Body.Close()
					}

					if got, want := resp.StatusCode, wantResp.statusCode(); got != want {
						t.Errorf("Tx %d: Client: got status code = %d, want %d", i, got, want)
					}

					wantRespHeader := maps.Clone(wantResp.Header)
					if wantRespHeader == nil {
						wantRespHeader = http.Header{}
					}

					if withCacheStatus {
						wantCacheStatus, err := (&httpcache.Status{
							Cache:           "my-cache",
							Detail:          tx.wantDetail,
							Forwarded:       tx.wantForwarded,
							ForwardedStatus: tx.wantForwardedStatus,
							Hit:             tx.wantHit,
							Stored:          tx.wantStored && !tx.storeFailOnStore,
							TTL:             tx.wantTTL,
						}).AppendText(nil)
						if err != nil {
							t.Fatalf("failed to generate Cache-Status header: %s", err)
						}

						wantRespHeader = wantRespHeader.Clone()
						wantRespHeader.Add("Cache-Status", string(wantCacheStatus))
					}

					// Added by net/http
					resp.Header.Del("Content-Length")
					resp.Header.Del("Content-Type")
					resp.Header.Del("Date")

					if diff := cmp.Diff(wantRespHeader, resp.Header); diff != "" {
						t.Errorf("Tx %d: Client: header mismatch (-want +got):\n%s", i, diff)
					}

					if diff := cmp.Diff(string(wantResp.Body), string(respBody)); diff != "" {
						t.Errorf("Tx %d: Client: body mismatch (-want +got):\n%s", i, diff)
					}

					if diff := cmp.Diff(wantResp.Trailer, resp.Trailer); diff != "" {
						t.Errorf("Tx %d: Client: trailer mismatch (-want +got):\n%s", i, diff)
					}

					if diff := cmp.Diff(tx.wantInvalidated, store.invalidated); diff != "" {
						t.Errorf("Tx %d: Store: invalidated mismatch (-want +got):\n%s", i, diff)
					}

					if diff := cmp.Diff(tx.wantInvalidatedGroups, store.invalidatedGroups); diff != "" {
						t.Errorf("Tx %d: Store: invalidated groups mismatch (-want +got):\n%s", i, diff)
					}

					if tx.wantStored && store.stored != 1 {
						t.Errorf("Tx %d: Store: got stored = %v, want %v", i, store.stored, 1)
					}

					if !tx.wantStored && store.stored != 0 {
						t.Errorf("Tx %d: Store: got stored = %v, want %v", i, store.stored, 0)
					}

					synctest.Sleep(time.Minute)
				}
			})
		})
	}
}

type dummyStore struct {
	resp *httpcache.ResponseData
}

var _ httpcache.Store = (*dummyStore)(nil)

func (s *dummyStore) Get(_ context.Context, _ *httpcache.RequestData) (*httpcache.ResponseData, string, error) {
	return s.resp, "", nil
}

func (s *dummyStore) Invalidate(_ context.Context, _ httpcacheutil.Origin, _ ...url.URL) error {
	return nil
}

func (s *dummyStore) InvalidateGroups(_ context.Context, _ httpcacheutil.Origin, _ ...string) error {
	return nil
}

func (s *dummyStore) Set(_ context.Context, _ *httpcache.RequestData, _ *httpcache.ResponseData) (string, error) {
	return "", nil
}

func BenchmarkClient_Do(b *testing.B) {
	b.Run("cache hit", func(b *testing.B) {
		req := (&testRequest{
			Method: "QUERY",
			Header: http.Header{
				"Cache-Control": []string{"no-cache"},
			},
			Body: []byte("request body"),
		}).HTTPRequest()

		store := &dummyStore{
			resp: &httpcache.ResponseData{
				Time:       time.Now(),
				Status:     http.StatusText(http.StatusOK),
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Cache-Control": []string{"public, max-age=86400"},
				},
				Body: []byte("response body"),
			},
		}

		client := &httpcache.Client{
			Config: httpcache.Config{
				Name:           "my-cache",
				AddCacheStatus: true,
			},
			Store: store,
			HTTPClient: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				panic("request not served from cache")
			}),
		}

		b.ReportAllocs()

		for b.Loop() {
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_ = resp.Body.Close()
		}
	})

	b.Run("cache miss", func(b *testing.B) {
		req := (&testRequest{
			Method: "QUERY",
			Header: http.Header{
				"Cache-Control": []string{"no-cache"},
			},
			Body: []byte("request body"),
		}).HTTPRequest()

		resp := (&testResponse{
			Header: http.Header{
				"Cache-Control": []string{"public, max-age=120"},
			},
			Body: []byte("response body"),
		}).HTTPResponse(req)
		defer func() { _ = resp.Body.Close() }()

		store := &dummyStore{}

		client := &httpcache.Client{
			Config: httpcache.Config{
				Name:           "my-cache",
				AddCacheStatus: true,
			},
			Store: store,
			HTTPClient: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return resp, nil
			}),
		}

		b.ReportAllocs()

		for b.Loop() {
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_ = resp.Body.Close()
		}
	})

	b.Run("uncacheable request", func(b *testing.B) {
		req := (&testRequest{
			Method: "QUERY",
			Header: http.Header{
				"Cache-Control": []string{"no-cache"},
			},
			Body: []byte("request body"),
		}).HTTPRequest()

		resp := (&testResponse{
			Header: http.Header{
				"Cache-Control": []string{"public, max-age=120"},
			},
			Body: []byte("response body"),
		}).HTTPResponse(req)
		defer func() { _ = resp.Body.Close() }()

		store := &testStore{
			failOnGet:   true,
			failOnStore: true,
		}

		client := &httpcache.Client{
			Config: httpcache.Config{
				Name:                           "my-cache",
				AddCacheStatus:                 true,
				RespectRequestDirectiveNoCache: true,
			},
			Store: store,
			HTTPClient: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return resp, nil
			}),
		}

		b.ReportAllocs()

		for b.Loop() {
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_ = resp.Body.Close()

			if store.stored != 0 {
				b.Fatalf("unexpected store calls: got %d, want 0", store.stored)
			}
		}
	})

	b.Run("uncacheable response", func(b *testing.B) {
		req := (&testRequest{
			Method: "QUERY",
			Header: http.Header{
				"Cache-Control": []string{"no-cache"},
			},
			Body: []byte("request body"),
		}).HTTPRequest()

		resp := (&testResponse{
			Header: http.Header{
				"Cache-Control": []string{"private"},
			},
			Body: []byte("response body"),
		}).HTTPResponse(req)
		defer func() { _ = resp.Body.Close() }()

		store := &testStore{
			failOnGet:   true,
			failOnStore: true,
		}

		client := &httpcache.Client{
			Config: httpcache.Config{
				Name:           "my-cache",
				AddCacheStatus: true,
			},
			Store: store,
			HTTPClient: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return resp, nil
			}),
		}

		b.ReportAllocs()

		for b.Loop() {
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_ = resp.Body.Close()

			if store.stored != 0 {
				b.Fatalf("unexpected store calls: got %d, want 0", store.stored)
			}
		}
	})
}
