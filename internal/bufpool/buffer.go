package bufpool

import (
	"bytes"
	"io"
	"slices"
)

// Buffer is a byte buffer that callers may also append to through B.
type Buffer struct {
	B []byte
}

// Len returns the number of bytes in the buffer.
func (b *Buffer) Len() int { return len(b.B) }

// Bytes returns the contents, which the next change of the buffer may overwrite.
func (b *Buffer) Bytes() []byte { return b.B }

// String returns a copy of the contents.
func (b *Buffer) String() string { return string(b.B) }

// Reset empties the buffer and keeps its memory.
func (b *Buffer) Reset() { b.B = b.B[:0] }

// Set replaces the contents with a copy of p.
func (b *Buffer) Set(p []byte) { b.B = append(b.B[:0], p...) }

// SetString replaces the contents with s.
func (b *Buffer) SetString(s string) { b.B = append(b.B[:0], s...) }

// Write appends p. The error is always nil.
func (b *Buffer) Write(p []byte) (int, error) {
	b.B = append(b.B, p...)
	return len(p), nil
}

// WriteByte appends c. The error is always nil.
func (b *Buffer) WriteByte(c byte) error {
	b.B = append(b.B, c)
	return nil
}

// WriteString appends s. The error is always nil.
func (b *Buffer) WriteString(s string) (int, error) {
	b.B = append(b.B, s...)
	return len(s), nil
}

// ReadFrom appends everything r returns until io.EOF or an error.
func (b *Buffer) ReadFrom(r io.Reader) (int64, error) {
	start := len(b.B)
	for {
		b.B = slices.Grow(b.B, bytes.MinRead)
		n, err := r.Read(b.B[len(b.B):cap(b.B)])
		b.B = b.B[:len(b.B)+n]
		if err != nil {
			if err == io.EOF { // an error that only wraps io.EOF is not the end of the input
				err = nil
			}
			return int64(len(b.B) - start), err
		}
	}
}

// WriteTo writes the contents to w and keeps them in the buffer.
func (b *Buffer) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(b.B)
	return int64(n), err
}
