// Package termtext turns a child program's terminal output into plain text:
// it removes terminal escape sequences (colors, cursor moves, window titles,
// hyperlinks) and the control characters a page, a log or a pasted value
// must not carry. Every place that captures an agent CLI's output for display
// passes it through here.
package termtext

import (
	"io"
	"strings"
)

// Strip returns s with every terminal escape sequence and control character
// removed, keeping newlines and tabs. A carriage return ends a line.
func Strip(s string) string {
	if !needsStrip(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	var st state
	for i := 0; i < len(s); i++ {
		if c, keep := st.next(s[i]); keep {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func needsStrip(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f {
			return true
		}
	}
	return false
}

// Writer strips escapes from everything written through it, keeping its
// place across writes, so a sequence split between two writes is removed too.
type Writer struct {
	dst io.Writer
	st  state
	buf []byte
}

// NewWriter returns a Writer that writes the plain text of its input to dst.
func NewWriter(dst io.Writer) *Writer { return &Writer{dst: dst} }

// Write strips p and writes what is left; it reports len(p) on success.
func (w *Writer) Write(p []byte) (int, error) {
	w.buf = w.buf[:0]
	for _, c := range p {
		if out, keep := w.st.next(c); keep {
			w.buf = append(w.buf, out)
		}
	}
	if len(w.buf) > 0 {
		if _, err := w.dst.Write(w.buf); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// state is where a byte stream stands in the escape-sequence grammar
// (ECMA-48): plain text, just after ESC, inside a control sequence (CSI),
// or inside a string (OSC, DCS, APC, PM, SOS) that ends at BEL or ESC \.
type state struct {
	mode    mode
	afterCR bool
}

type mode uint8

const (
	text mode = iota
	escape
	escapeIntermediate
	control
	str
	strEscape
)

// next consumes c and says which byte, if any, the plain text gets.
func (s *state) next(c byte) (byte, bool) {
	switch s.mode {
	case escape:
		switch {
		case c == '[':
			s.mode = control
		case c == ']' || c == 'P' || c == '_' || c == '^' || c == 'X':
			s.mode = str
		case c >= 0x20 && c <= 0x2f:
			s.mode = escapeIntermediate
		default:
			s.mode = text
		}
		return 0, false
	case escapeIntermediate:
		if c < 0x20 || c > 0x2f {
			s.mode = text
		}
		return 0, false
	case control:
		if c >= 0x40 && c <= 0x7e {
			s.mode = text
		}
		return 0, false
	case str:
		switch c {
		case 0x07:
			s.mode = text
		case 0x1b:
			s.mode = strEscape
		}
		return 0, false
	case strEscape:
		if c == '\\' {
			s.mode = text
		} else {
			s.mode = str
		}
		return 0, false
	}
	wasCR := s.afterCR
	s.afterCR = false
	switch {
	case c == 0x1b:
		s.mode = escape
		return 0, false
	case c == '\r':
		s.afterCR = true
		return '\n', true
	case c == '\n':
		if wasCR {
			return 0, false
		}
		return c, true
	case c == '\t':
		return c, true
	case c < 0x20 || c == 0x7f:
		return 0, false
	}
	return c, true
}
