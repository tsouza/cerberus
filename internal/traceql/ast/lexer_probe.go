package ast

import (
	"io"
	"text/scanner"
	"unicode/utf8"
)

// sourceReader feeds the lexer's scanner the input, and records where in the
// input the chunk it last handed the scanner lies, so that a lookahead
// (runeProbe) can read the scanner's unread bytes straight from the input
// rather than from a copy of the scanner.
type sourceReader struct {
	input string
	// off is the offset in input of the next byte to hand out.
	off int
	// handed counts the bytes handed to the scanner itself: its offsets
	// (scanner.Position.Offset) count them.
	handed int
	// chunkStart and chunkEnd delimit, in input, the last chunk handed to
	// the scanner itself.
	chunkStart, chunkEnd int
	// probing marks reads made by a copy of the scanner (probeCopy). Those
	// bytes never reach the scanner itself, so they are not recorded as
	// handed to it.
	probing bool
}

// Read reads as strings.Reader.Read does.
func (r *sourceReader) Read(b []byte) (int, error) {
	if r.off >= len(r.input) {
		return 0, io.EOF
	}
	n := copy(b, r.input[r.off:])
	if !r.probing {
		r.chunkStart, r.chunkEnd = r.off, r.off+n
		r.handed += n
	}
	r.off += n
	return n, nil
}

// runeProbe reads the runes after the scanner's cursor without moving it,
// as a copy of the scanner would, but from the input itself: a copy of a
// text/scanner.Scanner carries its 1 KiB read buffer, and it escapes to the
// heap. It has a copy's Peek and Next.
//
// A copy shares the scanner's reader. When it reads past the bytes the
// scanner has buffered, it takes the next chunk from the reader, which the
// scanner then never sees; and it reports the encoding errors it meets to
// the scanner's error handler. Those reads change what the scanner reads
// next, so the probe stops short of them: before a read that would need
// bytes past the scanner's buffer, or would meet an encoding error, it ends
// its runes (Peek answers scanner.EOF) and sets fellBack. The caller then
// repeats the lookahead on a probe over a copy of the scanner (probeCopy),
// which makes those reads exactly as a copy does.
type runeProbe struct {
	// copied is the copy of the scanner a probeCopy reads through.
	copied *scanner.Scanner
	input  string
	// ch is the rune Peek answers; next is the offset in input of the byte
	// after it, and end the offset of the end of the scanner's buffer.
	ch        rune
	next, end int
	fellBack  bool
}

// probe returns a runeProbe at the scanner's cursor. A cursor whose position
// in the input the probe cannot tell for certain starts fallen back.
func (l *lexer) probe() runeProbe {
	ch := l.scanner.Peek()
	p := runeProbe{input: l.src.input, ch: ch}
	if ch == scanner.EOF {
		return p
	}
	// The scanner reads a replacement character for an invalid byte, one
	// byte wide, and for its own three-byte encoding alike.
	if ch == utf8.RuneError {
		p.fallBack()
		return p
	}
	// The scanner's offsets count the bytes handed to it. Its unread bytes,
	// from the one after ch to the end of its buffer, are the last ones it
	// was handed; they lie in the input at the end of the last chunk, unless
	// a few of them were carried over from an earlier one.
	after := l.scanner.Pos().Offset + utf8.RuneLen(ch)
	unread := l.src.handed - after
	p.next, p.end = l.src.chunkEnd-unread, l.src.chunkEnd
	if p.next < l.src.chunkStart {
		p.fallBack()
	}
	return p
}

func (p *runeProbe) fallBack() {
	p.fellBack = true
	p.ch = scanner.EOF
}

// Peek returns the rune the probe is at.
func (p *runeProbe) Peek() rune {
	if p.copied != nil {
		return p.copied.Peek()
	}
	return p.ch
}

// Next returns the rune the probe is at and moves past it.
func (p *runeProbe) Next() rune {
	if p.copied != nil {
		return p.copied.Next()
	}
	ch := p.ch
	if ch == scanner.EOF {
		return ch
	}
	if p.next >= p.end {
		p.fallBack()
		return ch
	}
	b := p.input[p.next]
	if b < utf8.RuneSelf {
		if b == 0 {
			p.fallBack()
			return ch
		}
		p.next++
		p.ch = rune(b)
		return ch
	}
	rest := p.input[p.next:p.end]
	if !utf8.FullRuneInString(rest) {
		p.fallBack()
		return ch
	}
	r, width := utf8.DecodeRuneInString(rest)
	if r == utf8.RuneError && width == 1 {
		p.fallBack()
		return ch
	}
	p.next += width
	p.ch = r
	return ch
}

// probeCopy returns a probe over a copy of the scanner, for a lookahead a
// runeProbe fell back on. The copy's reads from the shared reader are not
// the scanner's own; endProbeCopy marks the copy's reading done.
func (l *lexer) probeCopy() runeProbe {
	l.src.probing = true
	cp := l.scanner
	return runeProbe{copied: &cp}
}

func (l *lexer) endProbeCopy() { l.src.probing = false }
