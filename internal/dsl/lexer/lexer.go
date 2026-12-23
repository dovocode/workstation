package lexer

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dovocode/workstation/internal/dsl/diag"
)

// Kind identifies a lexical token kind.
type Kind int

const (
	EOF Kind = iota
	Illegal
	Newline
	Comment

	Ident
	String    // double-quoted string (raw token text inside quotes; interpolation parsed in parser)
	RawString // triple-quoted dedented string
	Int
	Octal

	// Keywords
	KwWorkstation
	KwImport
	KwLet
	KwOn
	KwWhen
	KwOverride
	KwIf
	KwTrue
	KwFalse
	KwNull
	KwAnd
	KwOr
	KwNot

	// Punctuation & operators
	LBrace   // {
	RBrace   // }
	LBrack   // [
	RBrack   // ]
	LParen   // (
	RParen   // )
	Assign   // =
	Colon    // :
	Comma    // ,
	Dot      // .
	Arrow    // ->
	Bang     // !
	Minus    // -
	AndAnd   // &&
	OrOr     // ||
	EqEq     // ==
	BangEq   // !=
)

var keywords = map[string]Kind{
	"workstation": KwWorkstation,
	"import":      KwImport,
	"let":         KwLet,
	"on":          KwOn,
	"when":        KwWhen,
	"override":    KwOverride,
	"if":          KwIf,
	"true":        KwTrue,
	"false":       KwFalse,
	"null":        KwNull,
	"and":         KwAnd,
	"or":          KwOr,
	"not":         KwNot,
}

// Token is one lexical unit with its exact source span.
type Token struct {
	Kind Kind
	Text string
	Span diag.Span
}

// String returns a readable name for diagnostics.
func (k Kind) String() string {
	switch k {
	case EOF:
		return "end of file"
	case Newline:
		return "newline"
	case Comment:
		return "comment"
	case Ident:
		return "identifier"
	case String:
		return "string"
	case RawString:
		return "multiline string"
	case Int:
		return "integer"
	case Octal:
		return "octal literal"
	case KwWorkstation:
		return "'workstation'"
	case KwImport:
		return "'import'"
	case KwLet:
		return "'let'"
	case KwOn:
		return "'on'"
	case KwWhen:
		return "'when'"
	case KwOverride:
		return "'override'"
	case KwIf:
		return "'if'"
	case KwTrue:
		return "'true'"
	case KwFalse:
		return "'false'"
	case KwNull:
		return "'null'"
	case KwAnd:
		return "'and'"
	case KwOr:
		return "'or'"
	case KwNot:
		return "'not'"
	case LBrace:
		return "'{'"
	case RBrace:
		return "'}'"
	case LBrack:
		return "'['"
	case RBrack:
		return "']'"
	case LParen:
		return "'('"
	case RParen:
		return "')'"
	case Assign:
		return "'='"
	case Colon:
		return "':'"
	case Comma:
		return "','"
	case Dot:
		return "'.'"
	case Arrow:
		return "'->'"
	case Bang:
		return "'!'"
	case Minus:
		return "'-'"
	case AndAnd:
		return "'&&'"
	case OrOr:
		return "'||'"
	case EqEq:
		return "'=='"
	case BangEq:
		return "'!='"
	default:
		return "token"
	}
}

// Lex tokenizes a .ws source file and appends any lexical diagnostics to bag.
func Lex(file, src string, bag *diag.Bag) []Token {
	l := &scanner{file: file, src: src, line: 1, col: 1, bag: bag}
	var tokens []Token
	for {
		tok := l.next()
		tokens = append(tokens, tok)
		if tok.Kind == EOF {
			break
		}
	}
	return tokens
}

type scanner struct {
	file string
	src  string
	pos  int
	line int
	col  int
	bag  *diag.Bag
}

func (s *scanner) peek() rune {
	if s.pos >= len(s.src) {
		return 0
	}
	r, _ := utf8.DecodeRuneInString(s.src[s.pos:])
	return r
}

func (s *scanner) peekAt(offset int) byte {
	idx := s.pos + offset
	if idx >= len(s.src) {
		return 0
	}
	return s.src[idx]
}

func (s *scanner) advance() rune {
	if s.pos >= len(s.src) {
		return 0
	}
	r, w := utf8.DecodeRuneInString(s.src[s.pos:])
	s.pos += w
	if r == '\n' {
		s.line++
		s.col = 1
	} else {
		s.col++
	}
	return r
}

func (s *scanner) span(startLine, startCol int) diag.Span {
	return diag.Span{
		File:    s.file,
		Line:    startLine,
		Col:     startCol,
		EndLine: s.line,
		EndCol:  s.col,
	}
}

func (s *scanner) next() Token {
	for s.pos < len(s.src) {
		r := s.peek()
		if r == ' ' || r == '\t' || r == '\r' {
			s.advance()
			continue
		}
		break
	}
	if s.pos >= len(s.src) {
		return Token{Kind: EOF, Span: s.span(s.line, s.col)}
	}

	startLine, startCol := s.line, s.col
	r := s.peek()

	if r == '\n' {
		s.advance()
		return Token{Kind: Newline, Text: "\n", Span: s.span(startLine, startCol)}
	}

	// Line comment: // ...
	if r == '/' && s.peekAt(1) == '/' {
		start := s.pos
		for s.pos < len(s.src) && s.peek() != '\n' {
			s.advance()
		}
		return Token{Kind: Comment, Text: strings.TrimRight(s.src[start:s.pos], "\r"), Span: s.span(startLine, startCol)}
	}

	// Triple-quoted raw multiline string: """..."""
	if r == '"' && s.peekAt(1) == '"' && s.peekAt(2) == '"' {
		return s.scanRawString(startLine, startCol)
	}

	// Double-quoted string (supports escapes and ${...} interpolation)
	if r == '"' {
		return s.scanString(startLine, startCol)
	}

	// Numbers: octal (0o...) or decimal int
	if unicode.IsDigit(r) {
		return s.scanNumber(startLine, startCol)
	}

	// Identifiers and keywords
	if isIdentStart(r) {
		return s.scanIdent(startLine, startCol)
	}

	// Two-character operators
	switch {
	case r == '-' && s.peekAt(1) == '>':
		s.advance()
		s.advance()
		return Token{Kind: Arrow, Text: "->", Span: s.span(startLine, startCol)}
	case r == '&' && s.peekAt(1) == '&':
		s.advance()
		s.advance()
		return Token{Kind: AndAnd, Text: "&&", Span: s.span(startLine, startCol)}
	case r == '|' && s.peekAt(1) == '|':
		s.advance()
		s.advance()
		return Token{Kind: OrOr, Text: "||", Span: s.span(startLine, startCol)}
	case r == '=' && s.peekAt(1) == '=':
		s.advance()
		s.advance()
		return Token{Kind: EqEq, Text: "==", Span: s.span(startLine, startCol)}
	case r == '!' && s.peekAt(1) == '=':
		s.advance()
		s.advance()
		return Token{Kind: BangEq, Text: "!=", Span: s.span(startLine, startCol)}
	}

	// Single-character punctuation
	s.advance()
	switch r {
	case '{':
		return Token{Kind: LBrace, Text: "{", Span: s.span(startLine, startCol)}
	case '}':
		return Token{Kind: RBrace, Text: "}", Span: s.span(startLine, startCol)}
	case '[':
		return Token{Kind: LBrack, Text: "[", Span: s.span(startLine, startCol)}
	case ']':
		return Token{Kind: RBrack, Text: "]", Span: s.span(startLine, startCol)}
	case '(':
		return Token{Kind: LParen, Text: "(", Span: s.span(startLine, startCol)}
	case ')':
		return Token{Kind: RParen, Text: ")", Span: s.span(startLine, startCol)}
	case '=':
		return Token{Kind: Assign, Text: "=", Span: s.span(startLine, startCol)}
	case ':':
		return Token{Kind: Colon, Text: ":", Span: s.span(startLine, startCol)}
	case ',':
		return Token{Kind: Comma, Text: ",", Span: s.span(startLine, startCol)}
	case '.':
		return Token{Kind: Dot, Text: ".", Span: s.span(startLine, startCol)}
	case '!':
		return Token{Kind: Bang, Text: "!", Span: s.span(startLine, startCol)}
	case '-':
		return Token{Kind: Minus, Text: "-", Span: s.span(startLine, startCol)}
	default:
		sp := s.span(startLine, startCol)
		s.bag.Add(sp, "E0001", fmt.Sprintf("unexpected character %q", r), "")
		return Token{Kind: Illegal, Text: string(r), Span: sp}
	}
}

func (s *scanner) scanIdent(startLine, startCol int) Token {
	start := s.pos
	for s.pos < len(s.src) && isIdentPart(s.peek()) {
		s.advance()
	}
	text := s.src[start:s.pos]
	kind := Ident
	if kw, ok := keywords[text]; ok {
		kind = kw
	}
	return Token{Kind: kind, Text: text, Span: s.span(startLine, startCol)}
}

func (s *scanner) scanNumber(startLine, startCol int) Token {
	start := s.pos
	if s.peek() == '0' && (s.peekAt(1) == 'o' || s.peekAt(1) == 'O') {
		s.advance()
		s.advance()
		digitsStart := s.pos
		for s.pos < len(s.src) && isIdentPart(s.peek()) {
			s.advance()
		}
		text := s.src[start:s.pos]
		digits := s.src[digitsStart:s.pos]
		sp := s.span(startLine, startCol)
		if digits == "" {
			s.bag.Add(sp, "E0002", fmt.Sprintf("invalid octal literal %q", text), "use digits 0-7 after 0o, e.g. 0o600")
			return Token{Kind: Illegal, Text: text, Span: sp}
		}
		for _, ch := range digits {
			if ch < '0' || ch > '7' {
				s.bag.Add(sp, "E0002", fmt.Sprintf("invalid octal digit %q in %q", ch, text), "octal literals only allow digits 0-7, e.g. 0o644")
				return Token{Kind: Illegal, Text: text, Span: sp}
			}
		}
		return Token{Kind: Octal, Text: text, Span: sp}
	}
	for s.pos < len(s.src) && unicode.IsDigit(s.peek()) {
		s.advance()
	}
	return Token{Kind: Int, Text: s.src[start:s.pos], Span: s.span(startLine, startCol)}
}

func (s *scanner) scanString(startLine, startCol int) Token {
	s.advance() // opening "
	start := s.pos
	braceDepth := 0
	for s.pos < len(s.src) {
		r := s.peek()
		if r == '\n' {
			sp := s.span(startLine, startCol)
			s.bag.Add(sp, "E0003", "unterminated string literal", `use """...""" for multiline strings`)
			return Token{Kind: Illegal, Text: s.src[start:s.pos], Span: sp}
		}
		if r == '\\' && braceDepth == 0 {
			s.advance()
			if s.pos < len(s.src) && s.peek() != '\n' {
				s.advance()
			}
			continue
		}
		if r == '$' && s.peekAt(1) == '{' && braceDepth == 0 {
			s.advance()
			s.advance()
			braceDepth = 1
			continue
		}
		if braceDepth > 0 {
			if r == '"' {
				// nested string inside interpolation
				s.advance()
				for s.pos < len(s.src) && s.peek() != '"' && s.peek() != '\n' {
					if s.peek() == '\\' {
						s.advance()
					}
					s.advance()
				}
				if s.peek() == '"' {
					s.advance()
				}
				continue
			}
			if r == '{' {
				braceDepth++
			} else if r == '}' {
				braceDepth--
			}
			s.advance()
			continue
		}
		if r == '"' {
			text := s.src[start:s.pos]
			s.advance()
			return Token{Kind: String, Text: text, Span: s.span(startLine, startCol)}
		}
		s.advance()
	}
	sp := s.span(startLine, startCol)
	s.bag.Add(sp, "E0003", "unterminated string literal", "")
	return Token{Kind: Illegal, Text: s.src[start:s.pos], Span: sp}
}

func (s *scanner) scanRawString(startLine, startCol int) Token {
	s.advance()
	s.advance()
	s.advance()
	start := s.pos
	for s.pos < len(s.src) {
		if s.peek() == '"' && s.peekAt(1) == '"' && s.peekAt(2) == '"' {
			raw := s.src[start:s.pos]
			s.advance()
			s.advance()
			s.advance()
			return Token{Kind: RawString, Text: dedentRawString(raw), Span: s.span(startLine, startCol)}
		}
		s.advance()
	}
	sp := s.span(startLine, startCol)
	s.bag.Add(sp, "E0004", "unterminated multiline string literal", `close multiline strings with """`)
	return Token{Kind: Illegal, Text: s.src[start:s.pos], Span: sp}
}

// dedentRawString strips a leading newline after """ and removes common indentation
// determined by the closing delimiter line (or minimum non-empty line indent).
func dedentRawString(raw string) string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.HasPrefix(raw, "\n") {
		raw = raw[1:]
	}
	lines := strings.Split(raw, "\n")
	// If the last line contains only spaces/tabs (indent before closing """), strip it.
	if len(lines) > 0 && strings.Trim(lines[len(lines)-1], " \t") == "" {
		lines = lines[:len(lines)-1]
	}
	minIndent := -1
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := 0
		for _, ch := range line {
			if ch == ' ' || ch == '\t' {
				indent++
			} else {
				break
			}
		}
		if minIndent == -1 || indent < minIndent {
			minIndent = indent
		}
	}
	if minIndent > 0 {
		for i, line := range lines {
			if len(line) >= minIndent {
				lines[i] = line[minIndent:]
			} else if strings.TrimSpace(line) == "" {
				lines[i] = ""
			}
		}
	}
	return strings.Join(lines, "\n")
}

func isIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

func isIdentPart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
