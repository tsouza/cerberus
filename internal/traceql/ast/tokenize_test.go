package ast

import "errors"

// tokenize reads the whole input into a token slice, which ends as a
// tokenSource's tokens do: the tokens the strict parse reads. The error is
// the nesting-depth error, or the lexical error the last token stands for.
func tokenize(input string) ([]token, error) {
	src := newTokenSource(input)
	var toks []token
	for {
		t, err := src.next()
		if err != nil {
			return nil, err
		}
		toks = appendDoubling(toks, t, len(input)+1)
		switch t.kind {
		case tokEOF:
			return toks, nil
		case tokError:
			return toks, errors.New(t.str)
		}
	}
}
