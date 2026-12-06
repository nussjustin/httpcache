package ioutil_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/nussjustin/httpcache/internal/ioutil"
)

type errAfterReader struct {
	R io.Reader
	N int
}

var errLimitReached = errors.New("read limit reached")

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.N == 0 {
		return 0, errLimitReached
	}
	var limited bool
	if len(p) > r.N {
		p, limited = p[:r.N], true
	}
	n, err := r.R.Read(p)
	r.N -= n
	if err == nil && r.N == 0 && limited {
		err = errLimitReached
	}
	return n, err
}

type readCloserWrapper struct {
	io.ReadCloser
	Closed bool
}

func (r *readCloserWrapper) Close() error {
	if r.Closed {
		return errors.New("already closed")
	}
	r.Closed = true
	return r.ReadCloser.Close()
}

func (r *readCloserWrapper) Read(p []byte) (int, error) {
	if r.Closed {
		return 0, errors.New("already closed")
	}
	return r.ReadCloser.Read(p)
}

type readSeekCloserWrapper struct {
	io.ReadSeekCloser
	Closed bool
}

func (r *readSeekCloserWrapper) Close() error {
	if r.Closed {
		return errors.New("already closed")
	}
	r.Closed = true
	return r.ReadSeekCloser.Close()
}

func (r *readSeekCloserWrapper) Read(p []byte) (int, error) {
	if r.Closed {
		return 0, errors.New("already closed")
	}
	return r.ReadSeekCloser.Read(p)
}

type readErrReadSeekCloser struct {
	io.ReadSeeker
	After int
}

func (r *readErrReadSeekCloser) Close() error {
	if c, ok := r.ReadSeeker.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func (r *readErrReadSeekCloser) Read(p []byte) (int, error) {
	curr, err := r.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	return (&errAfterReader{R: r.ReadSeeker, N: r.After - int(curr)}).Read(p)
}

type seekErrReadSeeker struct {
	io.ReadSeeker
	Whence  int
	Allowed int
}

var errSeekFailed = errors.New("seek failed")

func (r *seekErrReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if whence == r.Whence {
		if r.Allowed <= 0 {
			return 0, errSeekFailed
		}
		r.Allowed--
	}
	return r.ReadSeeker.Seek(offset, whence)
}

type wrappedReader struct {
	io.Reader
}

type wrappedReadSeeker struct {
	io.ReadSeeker
}

func TestCloneBody(t *testing.T) {
	type testCase struct {
		name    string
		reader  func() io.ReadCloser
		len     int64
		want    []byte
		wantErr error
	}

	tests := []testCase{
		{
			name:   "nil body",
			reader: func() io.ReadCloser { return nil },
			len:    -1,
		},
		{
			name:   "empty body",
			reader: func() io.ReadCloser { return io.NopCloser(strings.NewReader("")) },
			len:    -1,
		},
		{
			name:   "empty body with content length",
			reader: func() io.ReadCloser { return io.NopCloser(wrappedReader{strings.NewReader("")}) },
		},
		{
			name:   "non-empty body",
			reader: func() io.ReadCloser { return io.NopCloser(wrappedReader{strings.NewReader("hello world")}) },
			len:    -1,
			want:   []byte("hello world"),
		},
		{
			name:   "non-empty body with content length",
			reader: func() io.ReadCloser { return io.NopCloser(wrappedReader{strings.NewReader("hello world")}) },
			len:    int64(len("hello world")),
			want:   []byte("hello world"),
		},
		{
			name:   "optimized body type",
			reader: func() io.ReadCloser { return io.NopCloser(strings.NewReader("hello world")) },
			want:   []byte("hello world"),
		},
		{
			name: "error during read",
			reader: func() io.ReadCloser {
				return io.NopCloser(&errAfterReader{R: strings.NewReader("hello world"), N: 5})
			},
			want:    []byte("hello"),
			wantErr: errLimitReached,
		},
		{
			name: "error during read with optimized type",
			reader: func() io.ReadCloser {
				return &readErrReadSeekCloser{ReadSeeker: strings.NewReader("hello world"), After: 5}
			},
			want:    []byte("hello"),
			wantErr: errLimitReached,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rcw *readCloserWrapper
			var rscw *readSeekCloserWrapper

			req := &http.Request{ContentLength: tt.len}

			switch rc := tt.reader().(type) {
			case io.ReadSeekCloser:
				rscw = &readSeekCloserWrapper{ReadSeekCloser: rc}
				defer func() { _ = rscw.Close() }()
				req.Body = rscw
			case io.ReadCloser:
				rcw = &readCloserWrapper{ReadCloser: rc}
				defer func() { _ = rcw.Close() }()
				req.Body = rcw
			}

			gotBytes, gotErr := ioutil.CloneBody(&req.Body, req.ContentLength)
			if !errors.Is(gotErr, tt.wantErr) {
				t.Errorf("CloneBody() error = %v, want %v", gotErr, tt.wantErr)
			}

			if !bytes.Equal(gotBytes, tt.want) {
				t.Errorf("CloneBody() = %q, want %q", gotBytes, tt.want)
			}

			if rcw == nil && rscw == nil {
				if req.Body != nil {
					t.Error("CloneBody() set body, when it was nil before")
				}
				return
			}

			if gotErr != nil {
				return
			}

			switch {
			case rcw != nil && !rcw.Closed:
				t.Error("CloneBody() did not close original body")
			case rscw != nil && !rscw.Closed:
				t.Error("CloneBody() did not close original body")
			case rcw == nil && rscw == nil:
				if req.Body != nil {
					t.Error("CloneBody() set body, when it was nil before")
				}
				return
			}

			bodyBytes, bodyErr := io.ReadAll(req.Body)
			if bodyErr != nil {
				t.Errorf("CloneBody() error when reading from updated body: %v", bodyErr)
			}
			if !bytes.Equal(bodyBytes, tt.want) {
				t.Errorf("CloneBody() bytes from updated body %q, want %q", bodyBytes, tt.want)
			}
		})
	}
}

func TestAppendAllWithoutConsuming(t *testing.T) {
	type testCase struct {
		name       string
		reader     func() io.Reader
		readerData []byte
		want       []byte
		wantErr    error
	}

	tests := []testCase{
		{
			name:       "bytes.Buffer",
			reader:     func() io.Reader { return bytes.NewBufferString("hello world") },
			readerData: []byte("hello world"),
			want:       []byte("hello world"),
		},
		{
			name:       "bytes.Reader",
			reader:     func() io.Reader { return bytes.NewReader([]byte("hello world")) },
			readerData: []byte("hello world"),
			want:       []byte("hello world"),
		},
		{
			name:       "strings.Reader",
			reader:     func() io.Reader { return strings.NewReader("hello world") },
			readerData: []byte("hello world"),
			want:       []byte("hello world"),
		},
		{
			name:       "io.Seeker",
			reader:     func() io.Reader { return wrappedReadSeeker{ReadSeeker: strings.NewReader("hello world")} },
			readerData: []byte("hello world"),
			want:       []byte("hello world"),
		},
		{
			name: "io.Seeker at offset",
			reader: func() io.Reader {
				r := strings.NewReader("hello world")

				if _, err := r.Seek(int64(len("hello ")), io.SeekStart); err != nil {
					panic(err)
				}

				return wrappedReadSeeker{ReadSeeker: r}
			},
			readerData: []byte("world"),
			want:       []byte("world"),
		},
		{
			name:       "empty io.Seeker",
			reader:     func() io.Reader { return wrappedReadSeeker{ReadSeeker: strings.NewReader("")} },
			readerData: []byte(""),
			want:       []byte(""),
		},
		{
			name: "io.Seeker error getting current offset",
			reader: func() io.Reader {
				return &seekErrReadSeeker{ReadSeeker: strings.NewReader("hello world"), Whence: io.SeekCurrent}
			},
			readerData: []byte("hello world"),
			wantErr:    ioutil.ErrWouldConsume,
		},
		{
			name: "io.Seeker error seeking to end",
			reader: func() io.Reader {
				return &seekErrReadSeeker{ReadSeeker: strings.NewReader("hello world"), Whence: io.SeekEnd}
			},
			readerData: []byte("hello world"),
			wantErr:    errSeekFailed,
		},
		{
			name: "io.Seeker error during read",
			reader: func() io.Reader {
				return &readErrReadSeekCloser{ReadSeeker: strings.NewReader("hello world"), After: 5}
			},
			readerData: []byte("hello world"),
			want:       []byte("hello"),
			wantErr:    errLimitReached,
		},
		{
			name: "io.Seeker error seeking back",
			reader: func() io.Reader {
				return &seekErrReadSeeker{ReadSeeker: strings.NewReader("hello world"), Whence: io.SeekStart, Allowed: 1}
			},
			readerData: []byte("hello world"),
			want:       []byte("hello world"),
			wantErr:    errSeekFailed,
		},
		{
			name:       "unsupported",
			reader:     func() io.Reader { return wrappedReader{bytes.NewBufferString("hello world")} },
			readerData: []byte("hello world"),
			wantErr:    ioutil.ErrWouldConsume,
		},
	}

	run := func(t *testing.T, tt testCase, wrapReader bool) {
		r := tt.reader()
		if wrapReader {
			r = io.NopCloser(r)
			r = io.NopCloser(r)
		}

		gotBytes, gotErr := ioutil.AppendAllWithoutConsuming([]byte("prefix:"), r)
		if !errors.Is(gotErr, tt.wantErr) {
			t.Errorf("AppendAllWithoutConsuming() error = %v, want %v", gotErr, tt.wantErr)
		}

		if got, want := string(gotBytes), "prefix:"+string(tt.want); got != want {
			t.Errorf("AppendAllWithoutConsuming() = %q, want %q", got, want)
		}

		if gotErr == nil || errors.Is(gotErr, ioutil.ErrWouldConsume) {
			remaining, err := io.ReadAll(r)
			if err != nil {
				t.Errorf("failed to read from reader: %s", err)
			}

			if got, want := string(remaining), string(tt.readerData); got != want {
				t.Errorf("reading returned unexpected data after AppendAllWithoutConsuming(). got %q, want %q", got, want)
			}
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run(t, tt, false)
		})

		t.Run(tt.name+" (wrapped)", func(t *testing.T) {
			run(t, tt, true)
		})
	}
}

func TestAppendAll(t *testing.T) {
	t.Run("dst with exact capacity", func(t *testing.T) {
		s := strings.Repeat("a", 4096)
		r := strings.NewReader(s)
		b := make([]byte, len("prefix:"), len("prefix:")+r.Len())
		copy(b, "prefix:")

		gotBytes, gotErr := ioutil.AppendAll(b, r)
		if gotErr != nil {
			t.Fatalf("AppendAll() err = %v, want nil", gotErr)
		}

		if got, want := string(gotBytes), "prefix:"+s; got != want {
			t.Errorf("AppendAll() got = %q, want %q", got, want)
		}
	})

	t.Run("dst with extra capacity", func(t *testing.T) {
		s := strings.Repeat("a", 4096)
		r := strings.NewReader(s)
		b := make([]byte, len("prefix:"), len("prefix:")+r.Len()+32)
		copy(b, "prefix:")

		gotBytes, gotErr := ioutil.AppendAll(b, r)
		if gotErr != nil {
			t.Fatalf("AppendAll() err = %v, want nil", gotErr)
		}

		if got, want := string(gotBytes), "prefix:"+s; got != want {
			t.Errorf("AppendAll() got = %q, want %q", got, want)
		}

		if &b[0] != &gotBytes[0] {
			t.Error("AppendAll() returned different slice")
		}
	})

	t.Run("dst with not enough capacity", func(t *testing.T) {
		s := strings.Repeat("a", 4096)
		r := strings.NewReader(s)
		b := make([]byte, len("prefix:"), len("prefix:")+r.Len()/2)
		copy(b, "prefix:")

		gotBytes, gotErr := ioutil.AppendAll(b, r)
		if gotErr != nil {
			t.Fatalf("AppendAll() err = %v, want nil", gotErr)
		}

		if got, want := string(gotBytes), "prefix:"+s; got != want {
			t.Errorf("AppendAll() got = %q, want %q", got, want)
		}
	})

	t.Run("error", func(t *testing.T) {
		s := strings.Repeat("a", 8)
		r := strings.NewReader(s)
		b := make([]byte, len("prefix:"), len("prefix:")+r.Len())
		copy(b, "prefix:")

		gotBytes, gotErr := ioutil.AppendAll(b, &errAfterReader{R: r, N: 4})
		if !errors.Is(gotErr, errLimitReached) {
			t.Errorf("AppendAll() err = %v, want %v", gotErr, errLimitReached)
		}

		if got, want := string(gotBytes), "prefix:aaaa"; got != want {
			t.Errorf("AppendAll() got = %q, want %q", got, want)
		}
	})
}

func TestAppendAll_Allocations(t *testing.T) {
	t.Run("dst with exact capacity", func(t *testing.T) {
		s := strings.Repeat("a", 4096)
		r := strings.NewReader(s)
		b := make([]byte, len("prefix:"), len("prefix:")+r.Len())
		copy(b, "prefix:")

		allocs := testing.AllocsPerRun(1000, func() {
			r.Reset(s)

			if _, err := ioutil.AppendAll(b, r); err != nil {
				t.Fatalf("AppendAll() err = %v, want nil", err)
			}
		})

		if got, want := allocs, 3.0; got > want {
			t.Errorf("AppendAll() allocs = %f, want <= %f", got, want)
		}
	})

	t.Run("dst with extra capacity", func(t *testing.T) {
		s := strings.Repeat("a", 4096)
		r := strings.NewReader(s)
		b := make([]byte, len("prefix:"), len("prefix:")+r.Len()+32)
		copy(b, "prefix:")

		allocs := testing.AllocsPerRun(1000, func() {
			r.Reset(s)

			if _, err := ioutil.AppendAll(b, r); err != nil {
				t.Fatalf("AppendAll() err = %v, want nil", err)
			}
		})

		if got, want := allocs, 0.0; got != want {
			t.Errorf("AppendAll() allocs = %f, want %f", got, want)
		}
	})
}
