package languages

import (
	"bufio"
	"io"
	"strconv"

	"github.com/ledongthuc/pdf"
)

// pdf.Interpret never returns on two kinds of content stream:
//
//   - an array still open at the end of the stream: the library's readArray
//     appends the io.EOF token it gets back at the end, forever, and memory
//     grows until the process is killed;
//   - a hex string still open at the end of the stream (`<41`): at the end
//     readByte returns '\n' for ever, which counts as space, so readHexString
//     never ends.
//
// The operator callback is never reached while either loop runs, so the
// per-page operator budget cannot stop it. The PDF format lets an array of
// a page's content begin in one stream and end in the next, while the
// library starts a new tokenizer for each stream, so even a valid PDF can
// reach it. pdfStreamEnds therefore reads each stream with the library's
// tokenizer rules before it is interpreted, and a stream that would not end
// is left out.
const (
	// pdfStreamScanMaxBytes bounds the decoded bytes read to check one
	// stream. A longer stream is left out rather than read without limit.
	pdfStreamScanMaxBytes = 32 << 20
	// pdfStreamMaxNesting bounds nested arrays and dictionaries. The library
	// reads them recursively, so a deep enough nesting exhausts the stack,
	// which no recover can catch.
	pdfStreamMaxNesting = 500
)

// pdfScanResult is panicked by the scan to stop at a verdict.
type pdfScanResult bool

const (
	pdfScanEnds  pdfScanResult = true  // pdf.Interpret reaches the end, or panics before it
	pdfScanLoops pdfScanResult = false // pdf.Interpret would never return, or the stream is over a bound
)

// pdfStreamEnds reports whether pdf.Interpret returns on the stream v. A value
// that is not a stream, or whose data cannot be read, counts as not ending, so
// that the caller leaves it out.
func pdfStreamEnds(v pdf.Value) (ends bool) {
	defer func() {
		if recover() != nil {
			ends = false
		}
	}()
	if v.Kind() != pdf.Stream {
		return false
	}
	rd := v.Reader()
	defer func() { _ = rd.Close() }()
	return pdfInterpretEnds(rd)
}

// pdfInterpretEnds reads r the way pdf.Interpret tokenizes and parses a
// stream: the same tokens, including the bytes of inline images, which the
// library reads as tokens too, and the same objects. Wherever the library
// would panic, pdf.Interpret stops, so the scan reports that the stream ends.
// Only the lexer and object syntax are followed; an operator that would panic
// (`end` without `begin`, say) is not, which can only leave out a stream that
// would have stopped early anyway.
func pdfInterpretEnds(r io.Reader) bool {
	return pdfInterpretEndsWithin(r, pdfStreamScanMaxBytes)
}

// pdfInterpretEndsWithin is pdfInterpretEnds with a bound of maxBytes.
func pdfInterpretEndsWithin(r io.Reader, maxBytes int64) (ends bool) {
	s := &pdfStreamScan{r: bufio.NewReaderSize(r, 32<<10), max: maxBytes}
	defer func() {
		if rec := recover(); rec != nil {
			result, ok := rec.(pdfScanResult)
			if !ok {
				panic(rec)
			}
			ends = bool(result)
		}
	}()
	// The open containers, innermost last: 'a' an array, 'k' a dictionary
	// that expects a key (or its end), 'v' one that expects a value.
	var open []byte
	for {
		tok, kw := s.token()
		if len(open) == 0 {
			// Interpret's loop: the end, an operator, or an object.
			if tok == pdfTokEOF {
				return true
			}
			if tok == pdfTokKeyword {
				switch kw {
				case "null", "[", "]", "<<", ">>":
					open = s.object(open, tok, kw)
				}
			}
			continue
		}
		switch top := len(open) - 1; open[top] {
		case 'a': // readArray
			switch {
			case tok == pdfTokKeyword && kw == "]":
				open = open[:top]
			case tok == pdfTokEOF:
				panic(pdfScanLoops)
			default:
				open = s.object(open, tok, kw)
			}
		case 'k': // readDict, at a key
			switch {
			case tok == pdfTokKeyword && kw == ">>":
				open = open[:top]
			case tok == pdfTokEOF:
				// readDict reads one more token and returns.
				s.token()
				open = open[:top]
			case tok != pdfTokName:
				panic(pdfScanEnds) // "unexpected non-name key"
			default:
				open[top] = 'v'
			}
		case 'v': // readDict, at a value
			open[top] = 'k'
			open = s.object(open, tok, kw)
		}
	}
}

const (
	pdfTokEOF = iota
	pdfTokKeyword
	pdfTokName
	pdfTokValue // a number, boolean or string
)

// pdfStreamScan follows the library's buffer: at the end of the data
// readByte returns '\n' and sets eof, and unreading at the end does nothing.
type pdfStreamScan struct {
	r    *bufio.Reader
	n    int64
	max  int64 // bytes read before the stream counts as one that would not end
	eof  bool
	read bool   // the last readByte returned a byte of the data
	word []byte // scratch for keyword
}

func (s *pdfStreamScan) readByte() byte {
	if s.n >= s.max {
		panic(pdfScanLoops)
	}
	c, err := s.r.ReadByte()
	if err != nil {
		if err != io.EOF {
			panic(pdfScanEnds) // the library panics on a read error
		}
		s.eof, s.read = true, false
		return '\n'
	}
	s.n++
	s.read = true
	return c
}

func (s *pdfStreamScan) unreadByte() {
	if s.read {
		_ = s.r.UnreadByte()
		s.n--
		s.read = false
	}
}

// object follows readObject for a token already read: it opens a container
// or completes a value.
func (s *pdfStreamScan) object(open []byte, tok int, kw string) []byte {
	if tok != pdfTokKeyword {
		return open // a value; at the end, the io.EOF token itself
	}
	switch kw {
	case "null", ">>":
		return open
	case "<<":
		open = append(open, 'k')
	case "[":
		open = append(open, 'a')
	default:
		panic(pdfScanEnds) // "unexpected keyword parsing object"
	}
	if len(open) > pdfStreamMaxNesting {
		panic(pdfScanLoops)
	}
	return open
}

// token follows readToken.
func (s *pdfStreamScan) token() (int, string) {
	c := s.readByte()
	for {
		if pdfIsSpace(c) {
			if s.eof {
				return pdfTokEOF, ""
			}
			c = s.readByte()
		} else if c == '%' {
			for c != '\r' && c != '\n' {
				c = s.readByte()
			}
		} else {
			break
		}
	}
	switch c {
	case '<':
		if s.readByte() == '<' {
			return pdfTokKeyword, "<<"
		}
		s.unreadByte()
		s.hexString()
		return pdfTokValue, ""
	case '(':
		s.literalString()
		return pdfTokValue, ""
	case '[':
		return pdfTokKeyword, "["
	case ']':
		return pdfTokKeyword, "]"
	case '{':
		return pdfTokKeyword, "{"
	case '}':
		return pdfTokKeyword, "}"
	case '/':
		s.name()
		return pdfTokName, ""
	case '>':
		if s.readByte() == '>' {
			return pdfTokKeyword, ">>"
		}
		s.unreadByte()
		panic(pdfScanEnds) // "unexpected delimiter"
	}
	if pdfIsDelim(c) {
		panic(pdfScanEnds) // "unexpected delimiter"
	}
	s.unreadByte()
	return s.keyword()
}

// hexString follows readHexString, which never ends once the data does.
func (s *pdfStreamScan) hexString() {
	for {
		c := s.readByte()
		if c == '>' {
			return
		}
		for pdfIsSpace(c) {
			if s.eof {
				panic(pdfScanLoops)
			}
			c = s.readByte()
		}
		if c == '>' {
			return
		}
		c2 := s.readByte()
		for pdfIsSpace(c2) {
			if s.eof {
				panic(pdfScanLoops)
			}
			c2 = s.readByte()
		}
		if pdfUnhex(c)<<4|pdfUnhex(c2) < 0 {
			panic(pdfScanEnds) // "malformed hex string"
		}
	}
}

// literalString follows readLiteralString, which stops at the end.
func (s *pdfStreamScan) literalString() {
	depth := 1
	for !s.eof {
		switch c := s.readByte(); c {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return
			}
		case '\\':
			switch c = s.readByte(); c {
			case 'n', 'r', 'b', 't', 'f', '(', ')', '\\', '\n':
			case '\r':
				if s.readByte() != '\n' {
					s.unreadByte()
				}
			case '0', '1', '2', '3', '4', '5', '6', '7':
				x := int(c - '0')
				for range 2 {
					c = s.readByte()
					if c < '0' || c > '7' {
						s.unreadByte()
						break
					}
					x = x*8 + int(c-'0')
				}
				if x > 255 {
					panic(pdfScanEnds) // "invalid octal escape"
				}
			default:
				panic(pdfScanEnds) // "invalid escape sequence"
			}
		}
	}
}

// name follows readName.
func (s *pdfStreamScan) name() {
	for {
		c := s.readByte()
		if pdfIsDelim(c) || pdfIsSpace(c) {
			s.unreadByte()
			return
		}
		if c == '#' && pdfUnhex(s.readByte())<<4|pdfUnhex(s.readByte()) < 0 {
			panic(pdfScanEnds) // "malformed name"
		}
	}
}

// keyword follows readKeyword, including its number parsing, which panics
// on an integer or real out of range. Of the keywords it returns only "null"
// by name, the only one the object syntax treats apart; any other is an
// operator, returned as "". The scan runs over every content stream of every
// PDF, so the common case allocates nothing: a number is parsed only when it
// is long enough to be out of range.
func (s *pdfStreamScan) keyword() (int, string) {
	word := s.word[:0]
	for {
		c := s.readByte()
		if pdfIsDelim(c) || pdfIsSpace(c) {
			s.unreadByte()
			break
		}
		word = append(word, c)
	}
	s.word = word
	switch {
	case string(word) == "true" || string(word) == "false":
		return pdfTokValue, ""
	case pdfIsInteger(word):
		// Up to 18 digits, with a sign or not, always fit an int64.
		if len(word) > 18 {
			if _, err := strconv.ParseInt(string(word), 10, 64); err != nil {
				panic(pdfScanEnds) // "invalid integer"
			}
		}
		return pdfTokValue, ""
	case pdfIsReal(word):
		// Digits and one dot overflow a float64 only past 308 digits.
		if len(word) > 300 {
			if _, err := strconv.ParseFloat(string(word), 64); err != nil {
				panic(pdfScanEnds) // "invalid real"
			}
		}
		return pdfTokValue, ""
	case string(word) == "null":
		return pdfTokKeyword, "null"
	}
	return pdfTokKeyword, ""
}

func pdfIsSpace(c byte) bool {
	switch c {
	case '\x00', '\t', '\n', '\f', '\r', ' ':
		return true
	}
	return false
}

func pdfIsDelim(c byte) bool {
	switch c {
	case '<', '>', '(', ')', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

func pdfUnhex(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c) - '0'
	case 'a' <= c && c <= 'f':
		return int(c) - 'a' + 10
	case 'A' <= c && c <= 'F':
		return int(c) - 'A' + 10
	}
	return -1
}

func pdfIsInteger(s []byte) bool {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func pdfIsReal(s []byte) bool {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if len(s) == 0 {
		return false
	}
	dots := 0
	for _, c := range s {
		if c == '.' {
			dots++
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return dots == 1
}
