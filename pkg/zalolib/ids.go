package zalolib

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// validateOpaqueID rejects empty ids, surrounding space, control characters,
// and numeric literals that are not a canonical int64 decimal. Non-numeric
// ids are kept as-is: the call engine carries string ids that are not integers,
// and this package must not assume every id is numeric.
func validateOpaqueID(s string, required bool) error {
	if s == "" {
		if required {
			return invalidf("id is empty")
		}
		return nil
	}
	if !utf8.ValidString(s) {
		return invalidf("id is not utf-8")
	}
	if strings.TrimSpace(s) != s {
		return invalidf("id has surrounding space")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.Is(unicode.Cc, r) {
			return invalidf("id contains a control character")
		}
	}
	if looksNumeric(s) && !canonicalIntString(s) {
		return invalidf("id %q is not an exact integer; refusing a floating-point id", s)
	}
	return nil
}

func looksNumeric(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[0] == '-' {
		if len(s) == 1 {
			return false
		}
		i++
	}
	sawDigit := false
	for ; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			sawDigit = true
		case c == '.' || c == 'e' || c == 'E' || c == '+':
			return sawDigit
		default:
			return false
		}
	}
	return sawDigit
}

func canonicalIntString(s string) bool {
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return false
	}
	return strconv.FormatInt(i, 10) == s
}
