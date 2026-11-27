package ioutil

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
)

// CloneBody clones the given body in a way that the body can still be read from the request.
func CloneBody(bodyPtr *io.ReadCloser, contentLength int64) ([]byte, error) {
	body := *bodyPtr

	if body == nil {
		return nil, nil
	}

	data, err := AppendAllWithoutConsuming(nil, body)
	if !errors.Is(err, ErrWouldConsume) {
		return data, err
	}

	defer func() { _ = body.Close() }()

	var buf []byte
	if contentLength > 0 {
		buf = make([]byte, 0, contentLength+1) // + 1 so that AppendAll cat detect EOF without an extra allocation
	}

	data, err = AppendAll(buf, body)
	if err != nil {
		return data, err
	}

	*bodyPtr = io.NopCloser(bytes.NewReader(data))

	return data, nil
}

// ErrWouldConsume is returned by AppendAllWithoutConsuming when reading the data is not possible without consuming
// the data from the given [io.Reader].
var ErrWouldConsume = errors.New("would consume data for reading")

// AppendAllWithoutConsuming tries to append all data from r to the given byte slice, without consuming any data, if
// possible.
//
// It will try different methods to read the data without consuming it.
//
// If AppendAllWithoutConsuming determines that it can not read the data without consuming it, but did not actually
// consume any data or change the offset in r, it will return [ErrWouldConsume].
//
// Otherwise, if there was an error, it will be returned.
func AppendAllWithoutConsuming(dst []byte, r io.Reader) ([]byte, error) {
	r = unwrapReader(r)

	switch x := r.(type) {
	case *bytes.Buffer:
		return append(dst, x.Bytes()...), nil
	case *bytes.Reader:
		n := x.Len()
		dst = slices.Grow(dst, n)
		// Guaranteed to not fail
		_, _ = x.ReadAt(dst[len(dst):len(dst)+n], x.Size()-int64(n))
		return dst[:len(dst)+n], nil
	case *strings.Reader:
		n := x.Len()
		dst = slices.Grow(dst, n)
		// Guaranteed to not fail
		_, _ = x.ReadAt(dst[len(dst):len(dst)+n], x.Size()-int64(n))
		return dst[:len(dst)+n], nil
	}

	s, ok := r.(io.Seeker)
	if !ok {
		return dst, ErrWouldConsume
	}

	start, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return dst, ErrWouldConsume
	}

	end, err := s.Seek(0, io.SeekEnd)
	if err != nil {
		return dst, err
	}

	if start == end {
		return dst, nil
	}

	if _, err := s.Seek(start, io.SeekStart); err != nil {
		return dst, err
	}

	dst = slices.Grow(dst, int(end-start)+1) // + 1 so that AppendAll can detect EOF without an extra allocation

	b, err := AppendAll(dst, r)
	if err != nil {
		return b, err
	}

	if _, err := s.Seek(start, io.SeekStart); err != nil {
		return b, err
	}

	return b, nil
}

// AppendAll is like [io.ReadAll] but appends the data to the given byte slice, using its initial remaining capacity
// if possible.
func AppendAll(dst []byte, r io.Reader) ([]byte, error) {
	for cap(dst) != len(dst) {
		n, err := r.Read(dst[len(dst):cap(dst)])
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return dst[:len(dst)+n], err
		}
		dst = dst[:len(dst)+n]
	}

	// Based on the implementation of [io.ReadAll].
	next := 256
	var chunks [][]byte
	var finalSize int

	if len(dst) != 0 {
		chunks = make([][]byte, 1, 4)
		chunks[0] = dst
		finalSize = len(dst)
	}

	b := make([]byte, 0, 512)

	for {
		n, err := r.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			if len(chunks) == 0 {
				return b, err
			}

			// Build our final right-sized slice.
			finalSize += len(b)
			final := append([]byte(nil), make([]byte, finalSize)...)[:0]
			for _, chunk := range chunks {
				final = append(final, chunk...)
			}
			final = append(final, b...)
			return final, err
		}

		if cap(b)-len(b) < cap(b)/16 {
			if chunks == nil {
				chunks = make([][]byte, 0, 4)
			}
			// Move to the next intermediate slice.
			chunks = append(chunks, b)
			finalSize += len(b)
			b = append([]byte(nil), make([]byte, next)...)[:0]
			next += next / 2
		}
	}
}

func unwrapReader(r io.Reader) io.Reader {
	for r != nil {
		v := reflect.ValueOf(r)

		t := v.Type()

		if t.PkgPath() != "io" {
			return r
		}

		if n := t.Name(); n != "nopCloser" && n != "nopCloserWriterTo" {
			return r
		}

		r = v.Field(0).Interface().(io.Reader)
	}

	return nil
}
