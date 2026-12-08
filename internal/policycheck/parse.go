package policycheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// node is one JSON value with the byte offset where it starts. The tree is built only from text that is valid JSON.
type node struct {
	kind    byte // 'o' object, 'a' array, 's' string, 'n' number, 'b' true or false, 'z' null
	off     int
	str     string
	members []member
	elems   []*node
}

// member is one key of an object: the offset of its opening quote, and its value.
type member struct {
	key    string
	keyOff int
	val    *node
}

// syntaxProblem is a file that is not one JSON value: what is wrong, and the byte offset where.
type syntaxProblem struct {
	msg string
	off int
}

// validate reports why src is not exactly one JSON value, or nil.
func validate(src []byte) *syntaxProblem {
	dec := json.NewDecoder(bytes.NewReader(src))
	var v any
	if err := dec.Decode(&v); err != nil {
		var se *json.SyntaxError
		switch {
		case errors.Is(err, io.EOF):
			return &syntaxProblem{"the file is empty", 0}
		case errors.Is(err, io.ErrUnexpectedEOF):
			return &syntaxProblem{"the file ends inside a value: " + err.Error(), len(src)}
		case errors.As(err, &se):
			off := int(se.Offset) - 1
			if off < 0 {
				off = 0
			}
			return &syntaxProblem{"not valid JSON: " + se.Error(), off}
		}
		return &syntaxProblem{"not valid JSON: " + err.Error(), 0}
	}
	off := int(dec.InputOffset())
	for off < len(src) && isSpace(src[off]) {
		off++
	}
	if off < len(src) {
		return &syntaxProblem{"trailing data after the JSON object", off}
	}
	return nil
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// parser reads a tree from text validate accepted.
type parser struct {
	b []byte
	i int
}

func parseTree(b []byte) *node {
	p := &parser{b: b}
	return p.value()
}

func (p *parser) skip() {
	for p.i < len(p.b) && isSpace(p.b[p.i]) {
		p.i++
	}
}

func (p *parser) value() *node {
	p.skip()
	n := &node{off: p.i}
	switch c := p.b[p.i]; {
	case c == '{':
		n.kind = 'o'
		p.i++
		for {
			p.skip()
			if p.b[p.i] == '}' {
				p.i++
				return n
			}
			if p.b[p.i] == ',' {
				p.i++
				continue
			}
			k := p.value()
			p.skip()
			p.i++ // the colon
			n.members = append(n.members, member{key: k.str, keyOff: k.off, val: p.value()})
		}
	case c == '[':
		n.kind = 'a'
		p.i++
		for {
			p.skip()
			if p.b[p.i] == ']' {
				p.i++
				return n
			}
			if p.b[p.i] == ',' {
				p.i++
				continue
			}
			n.elems = append(n.elems, p.value())
		}
	case c == '"':
		n.kind = 's'
		j := p.i + 1
		for p.b[j] != '"' {
			if p.b[j] == '\\' {
				j++
			}
			j++
		}
		_ = json.Unmarshal(p.b[p.i:j+1], &n.str)
		p.i = j + 1
	default:
		j := p.i
		for j < len(p.b) && !isSpace(p.b[j]) && p.b[j] != ',' && p.b[j] != '}' && p.b[j] != ']' {
			j++
		}
		switch word := string(p.b[p.i:j]); word {
		case "null":
			n.kind = 'z'
		case "true", "false":
			n.kind = 'b'
		default:
			n.kind = 'n'
		}
		p.i = j
	}
	return n
}

// lineCol is the 1-based line and column of byte offset off; the column counts characters, not bytes.
func lineCol(b []byte, off int) (int, int) {
	if off > len(b) {
		off = len(b)
	}
	line, start := 1, 0
	for i := 0; i < off; i++ {
		if b[i] == '\n' {
			line++
			start = i + 1
		}
	}
	return line, utf8.RuneCount(b[start:off]) + 1
}
