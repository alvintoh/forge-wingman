package runner

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// maxExpressionBytes is GitHub's limit on one expression.
const maxExpressionBytes = 21000

// maxExpressionDepth is more brackets than any workflow nests.
const maxExpressionDepth = 50

var (
	expressionToken = regexp.MustCompile(`^(?:'(?:[^']|'')*'|[-+]?(?:0x[0-9a-fA-F]+|0o[0-7]+|\d+(?:\.\d+)?(?:[eE][-+]?\d+)?)\b|[A-Za-z_][\w-]*|&&|\|\||[=!<>]=|[!<>()\[\],.*])`)
	expressionWord  = regexp.MustCompile(`^[A-Za-z_]`)
	contextNames    = []string{"github", "env", "vars", "job", "jobs", "steps", "runner", "secrets", "strategy", "matrix", "needs", "inputs"}
	literalNames    = []string{"true", "false", "null", "nan", "infinity"}
	functionNames   = []string{
		"contains", "startswith", "endswith", "format", "join", "tojson", "fromjson", "hashfiles", "success", "always", "cancelled", "failure",
	}
)

var errExpression = errors.New("the file has an expression that does not parse")

// checkExpressions refuses a value under n that holds an expression GitHub would
// not read. Such a file runs none of its jobs, a required one included.
func checkExpressions(n *yaml.Node) error {
	for _, s := range scalars(n) {
		for {
			_, after, found := strings.Cut(s, "${{")
			if !found {
				break
			}
			end := expressionEnd(after)
			if end < 0 {
				return errExpression
			}
			if err := checkExpression(after[:end]); err != nil {
				return err
			}
			s = after[end+len("}}"):]
		}
	}
	return nil
}

// checkIf refuses an if that is an expression without its ${{ }} and does not parse.
func checkIf(n *yaml.Node) error {
	if s := value(n); !hasExpression(s) && strings.TrimSpace(s) != "" {
		return checkExpression(s)
	}
	return nil
}

// checkExpression refuses e unless it is one expression of known contexts and
// functions.
func checkExpression(e string) error {
	if len(e) > maxExpressionBytes {
		return errExpression
	}
	var p expressionParser
	for e = strings.TrimSpace(e); e != ""; e = strings.TrimSpace(e) {
		token := expressionToken.FindString(e)
		if token == "" {
			return errExpression
		}
		p.tokens, e = append(p.tokens, token), e[len(token):]
	}
	if !p.expression(0) || len(p.tokens) > 0 {
		return errExpression
	}
	return nil
}

// expressionParser holds the tokens not read yet. Its methods read what they are
// named for from the front and report whether it was there.
type expressionParser struct{ tokens []string }

func (p *expressionParser) take(any ...string) bool {
	if len(p.tokens) == 0 || !slices.Contains(any, p.tokens[0]) {
		return false
	}
	p.tokens = p.tokens[1:]
	return true
}

func (p *expressionParser) word() (string, bool) {
	if len(p.tokens) == 0 || !expressionWord.MatchString(p.tokens[0]) {
		return "", false
	}
	word := strings.ToLower(p.tokens[0])
	p.tokens = p.tokens[1:]
	return word, true
}

func (p *expressionParser) expression(depth int) bool {
	for {
		for p.take("!") {
			continue
		}
		if depth > maxExpressionDepth || !p.operand(depth) {
			return false
		}
		if !p.take("&&", "||", "==", "!=", "<", ">", "<=", ">=") {
			return true
		}
	}
}

func (p *expressionParser) operand(depth int) bool {
	if p.take("(") {
		return p.expression(depth+1) && p.take(")") && p.path(depth)
	}
	name, isWord := p.word()
	switch {
	case !isWord:
		// Only a string or a number is left: any other token is an operator.
		if len(p.tokens) == 0 || !strings.ContainsAny(p.tokens[0], "'0123456789") {
			return false
		}
		p.tokens = p.tokens[1:]
		return true
	case slices.Contains(literalNames, name):
		return true
	case slices.Contains(functionNames, name):
		return p.take("(") && p.arguments(depth) && p.path(depth)
	}
	return slices.Contains(contextNames, name) && p.path(depth)
}

func (p *expressionParser) arguments(depth int) bool {
	if p.take(")") {
		return true
	}
	for p.expression(depth + 1) {
		if !p.take(",") {
			return p.take(")")
		}
	}
	return false
}

// path is each .name, .* and [index] after a value.
func (p *expressionParser) path(depth int) bool {
	for {
		switch {
		case p.take("."):
			if _, isWord := p.word(); !isWord && !p.take("*") {
				return false
			}
		case p.take("["):
			if !p.take("*") && !p.expression(depth+1) || !p.take("]") {
				return false
			}
		default:
			return true
		}
	}
}
