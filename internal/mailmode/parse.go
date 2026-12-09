package mailmode

import (
	"fmt"
	"strconv"
	"strings"
)

// Verb is what a command line asks for.
type Verb int

const (
	Nothing Verb = iota // an empty line
	Headers             // h
	Type                // N, or t N
	Next                // n
	Reply               // r, R
	Mail                // m ADDRESS
	Quit                // q, x
	Help                // ?, help
)

// MaxList is the most messages one list may name.
const MaxList = 100

// Cmd is one parsed command line.
type Cmd struct {
	Verb Verb
	List []int  // the numbers a list named; none means the current message
	Arg  string // the address of m
}

// Parse reads one command line. The error is the text to show after "? ".
func Parse(line string) (Cmd, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return Cmd{}, nil
	}
	if line[0] >= '0' && line[0] <= '9' {
		return typeCmd(line)
	}
	verb, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)
	switch verb {
	case "h":
		return Cmd{Verb: Headers}, nil
	case "t":
		return typeCmd(rest)
	case "n":
		return Cmd{Verb: Next}, nil
	case "r", "R":
		l, err := ParseList(rest)
		if err != nil {
			return Cmd{}, err
		}
		if len(l) > 1 {
			return Cmd{}, fmt.Errorf("%s answers one message at a time", verb)
		}
		return Cmd{Verb: Reply, List: l}, nil
	case "m":
		if rest == "" || strings.ContainsAny(rest, " \t") {
			return Cmd{}, fmt.Errorf("m needs one address (m owner.group.name)")
		}
		return Cmd{Verb: Mail, Arg: rest}, nil
	case "q", "x":
		return Cmd{Verb: Quit}, nil
	case "?", "help":
		return Cmd{Verb: Help}, nil
	}
	return Cmd{}, fmt.Errorf("unknown command %q (type ? for help)", verb)
}

func typeCmd(rest string) (Cmd, error) {
	l, err := ParseList(rest)
	if err != nil {
		return Cmd{}, err
	}
	return Cmd{Verb: Type, List: l}, nil
}

// ParseList reads a list of messages: numbers (5), spans (2-4), or several of
// either (2 5 7-9). Empty text is an empty list, which means the current message.
func ParseList(s string) ([]int, error) {
	var out []int
	for _, f := range strings.Fields(s) {
		lo, hi, isSpan := strings.Cut(f, "-")
		a, ok := number(lo)
		if !ok {
			return nil, notNumber(f)
		}
		b := a
		if isSpan {
			if b, ok = number(hi); !ok {
				return nil, notNumber(f)
			}
			if b < a {
				return nil, fmt.Errorf("%q is not a span: the lower number goes first (2-4)", f)
			}
		}
		if b-a+1 > MaxList || len(out)+b-a+1 > MaxList {
			return nil, fmt.Errorf("a list names at most %d messages", MaxList)
		}
		for n := a; n <= b; n++ {
			out = append(out, n)
		}
	}
	return out, nil
}

func notNumber(s string) error {
	return fmt.Errorf("%q is not a message number (a number like 5)", s)
}

// number reads a message number: digits only, 1 or more.
func number(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}
