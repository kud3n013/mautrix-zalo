// SPDX-License-Identifier: AGPL-3.0-or-later

package configval

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type yamlItem struct {
	num     int
	indent  int
	content string
}

// parseMap parses the indentation subset this bridge accepts for its own
// config: maps, scalars, comments, and empty flow collections. Anchors, tags,
// multiline scalars, and tabs are rejected so a value cannot smuggle past the
// validator.
func parseMap(text string) (map[string]any, error) {
	lines := strings.Split(text, "\n")
	var items []yamlItem
	for i, line := range lines {
		indent, content, err := stripLine(line, i+1)
		if err != nil {
			return nil, err
		}
		if content == "" {
			continue
		}
		items = append(items, yamlItem{num: i + 1, indent: indent, content: content})
	}
	m, next, err := parseMapAt(items, 0, -1)
	if err != nil {
		return nil, err
	}
	if next != len(items) {
		return nil, fmt.Errorf("%w: line %d: unexpected trailing content", ErrSyntax, items[next].num)
	}
	return m, nil
}

func parseMapAt(items []yamlItem, start, parentIndent int) (map[string]any, int, error) {
	out := map[string]any{}
	i := start
	blockIndent := -1
	for i < len(items) {
		it := items[i]
		if parentIndent >= 0 && it.indent <= parentIndent {
			break
		}
		if blockIndent < 0 {
			blockIndent = it.indent
		}
		if it.indent != blockIndent {
			return nil, i, fmt.Errorf("%w: line %d: bad indent", ErrSyntax, it.num)
		}
		if strings.HasPrefix(it.content, "-") {
			return nil, i, fmt.Errorf("%w: line %d: sequences belong in the bridge walker, not a network map", ErrSyntax, it.num)
		}
		key, value, has, err := splitKeyVal(it.content)
		if err != nil {
			return nil, i, fmt.Errorf("%w: line %d: %v", ErrSyntax, it.num, err)
		}
		if !has {
			return nil, i, fmt.Errorf("%w: line %d: expected key", ErrSyntax, it.num)
		}
		if err := validKey(key); err != nil {
			return nil, i, fmt.Errorf("%w: line %d: %v", ErrSyntax, it.num, err)
		}
		if _, dup := out[key]; dup {
			return nil, i, fmt.Errorf("%w: line %d: duplicate key %q", ErrSyntax, it.num, key)
		}
		i++
		if strings.TrimSpace(value) == "" {
			if i < len(items) && items[i].indent > it.indent {
				child, next, err := parseMapAt(items, i, it.indent)
				if err != nil {
					return nil, next, err
				}
				out[key] = child
				i = next
				continue
			}
			out[key] = nil
			continue
		}
		scalar, err := parseScalar(value)
		if err != nil {
			return nil, i, fmt.Errorf("%w: line %d: %v", ErrSyntax, it.num, err)
		}
		out[key] = scalar
	}
	return out, i, nil
}

func stripLine(line string, num int) (indent int, content string, err error) {
	if strings.ContainsRune(line, '\t') {
		return 0, "", fmt.Errorf("%w: line %d: tabs are not allowed", ErrSyntax, num)
	}
	i := 0
	for i < len(line) && line[i] == ' ' {
		i++
	}
	raw := line[i:]
	content, err = stripComment(raw)
	if err != nil {
		return 0, "", fmt.Errorf("%w: line %d: %v", ErrSyntax, num, err)
	}
	return i, strings.TrimSpace(content), nil
}

func stripComment(s string) (string, error) {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\'':
			if inDouble {
				continue
			}
			if inSingle && i+1 < len(s) && s[i+1] == '\'' {
				i++
				continue
			}
			inSingle = !inSingle
		case '"':
			if inSingle {
				continue
			}
			inDouble = !inDouble
		case '\\':
			if inDouble {
				if i+1 >= len(s) {
					return "", fmt.Errorf("dangling escape")
				}
				i++
			}
		case '#':
			if !inSingle && !inDouble && (i == 0 || s[i-1] == ' ') {
				return strings.TrimRight(s[:i], " "), nil
			}
		}
	}
	if inSingle || inDouble {
		return "", fmt.Errorf("unterminated string")
	}
	return strings.TrimRight(s, " "), nil
}

func splitKeyVal(s string) (key, value string, has bool, err error) {
	if s == "" {
		return "", "", false, nil
	}
	if s[0] == '"' || s[0] == '\'' {
		q := s[0]
		i := 1
		var b strings.Builder
		for i < len(s) {
			if q == '\'' && s[i] == '\'' && i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			if s[i] == q {
				key = b.String()
				rest := strings.TrimSpace(s[i+1:])
				if rest == "" {
					return "", "", false, fmt.Errorf("quoted key without value separator")
				}
				if rest[0] != ':' {
					return "", "", false, fmt.Errorf("expected ':' after key")
				}
				return key, strings.TrimSpace(rest[1:]), true, nil
			}
			if q == '"' && s[i] == '\\' {
				return "", "", false, fmt.Errorf("escapes in keys are not accepted")
			}
			b.WriteByte(s[i])
			i++
		}
		return "", "", false, fmt.Errorf("unterminated key")
	}
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case ':':
			if !inSingle && !inDouble {
				key = strings.TrimSpace(s[:i])
				return key, strings.TrimSpace(s[i+1:]), true, nil
			}
		}
	}
	return "", "", false, nil
}

func validKey(key string) error {
	if key == "*" {
		return nil
	}
	if key == "" {
		return fmt.Errorf("empty key")
	}
	r, size := utf8.DecodeRuneInString(key)
	if !unicode.IsLetter(r) && r != '_' {
		return fmt.Errorf("invalid key %q", key)
	}
	for _, r := range key[size:] {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			continue
		}
		return fmt.Errorf("invalid key %q", key)
	}
	return nil
}

func classifyLine(content string) (isSeq bool, key, value string, hasColon bool, err error) {
	s := content
	if s == "-" || strings.HasPrefix(s, "- ") {
		isSeq = true
		s = strings.TrimSpace(strings.TrimPrefix(s, "-"))
		if s == "" {
			return true, "", "", false, nil
		}
	}
	key, value, hasColon, err = splitKeyVal(s)
	if err != nil {
		return false, "", "", false, err
	}
	if !hasColon {
		if isSeq {
			return true, "", s, false, nil
		}
		return false, "", "", false, fmt.Errorf("expected key: value")
	}
	if !isSeq {
		if err := validKey(key); err != nil {
			return false, "", "", false, err
		}
	} else if key != "" {
		if err := validKey(key); err != nil && key != "*" {
			return false, "", "", false, err
		}
	}
	return isSeq, key, value, true, nil
}

func parseScalar(raw string) (any, error) {
	s := strings.TrimSpace(raw)
	switch s {
	case "":
		return nil, nil
	case "null", "Null", "NULL", "~":
		return nil, nil
	case "true", "false":
		return s == "true", nil
	case "[]":
		return []any{}, nil
	case "{}":
		return map[string]any{}, nil
	}
	if strings.ContainsAny(s, "&*!") || strings.HasPrefix(s, "!") || strings.HasPrefix(s, "&") || strings.HasPrefix(s, "*") {
		return nil, fmt.Errorf("anchors and tags are not accepted")
	}
	if strings.HasPrefix(s, "|") || strings.HasPrefix(s, ">") {
		return nil, fmt.Errorf("multiline scalars are not accepted")
	}
	if s[0] == '"' || s[0] == '\'' {
		return unquote(s)
	}
	if n, ok, err := parseInt(s); err != nil {
		return nil, err
	} else if ok {
		return n, nil
	}
	if strings.ContainsAny(s, "{}[],") {
		return nil, fmt.Errorf("flow collections are not accepted")
	}
	if strings.Contains(s, ": ") {
		return nil, fmt.Errorf("nested ':' in a plain scalar is not accepted")
	}
	return s, nil
}

func parseInt(s string) (int, bool, error) {
	if s == "" || s[0] != '-' && (s[0] < '0' || s[0] > '9') {
		return 0, false, nil
	}
	for _, c := range s {
		if c == '-' || (c >= '0' && c <= '9') {
			continue
		}
		return 0, false, nil
	}
	if s != "0" && s != "-0" && (strings.HasPrefix(s, "0") || strings.HasPrefix(s, "-0")) {
		return 0, false, fmt.Errorf("leading zeros are not accepted")
	}
	if s == "-0" {
		return 0, false, fmt.Errorf("leading zeros are not accepted")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("integer overflow")
	}
	if int64(int(n)) != n {
		return 0, false, fmt.Errorf("integer overflow")
	}
	return int(n), true, nil
}

func unquote(s string) (string, error) {
	if len(s) < 2 {
		return "", fmt.Errorf("unterminated string")
	}
	q := s[0]
	if s[len(s)-1] != q {
		return "", fmt.Errorf("unterminated string")
	}
	body := s[1 : len(s)-1]
	if q == '\'' {
		if strings.Contains(body, "\\") {
			// YAML single quotes have no backslash escapes. A lone quote is ''.
		}
		if strings.Count(body, "'")%2 != 0 && strings.Contains(body, "'''") {
			// handled below by replacing ''
		}
		if strings.Contains(strings.ReplaceAll(body, "''", ""), "'") {
			return "", fmt.Errorf("unterminated string")
		}
		return strings.ReplaceAll(body, "''", "'"), nil
	}
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			b.WriteByte(body[i])
			continue
		}
		if i+1 >= len(body) {
			return "", fmt.Errorf("dangling escape")
		}
		i++
		switch body[i] {
		case '\\', '"':
			b.WriteByte(body[i])
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		default:
			return "", fmt.Errorf("unsupported escape \\%c", body[i])
		}
	}
	if !utf8.ValidString(b.String()) {
		return "", fmt.Errorf("invalid utf-8")
	}
	return b.String(), nil
}
