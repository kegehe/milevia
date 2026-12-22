package app

import (
	"bytes"

	"errors"
)

// Strip only JSONC comments and trailing commas outside quoted strings. Keep
// comment boundaries as whitespace so `1/*...*/2` cannot turn into valid `12`.
func stripJSONC(raw []byte) ([]byte, error) {
	out := make([]byte, 0, len(raw))
	inString, escaped := false, false
	for i := 0; i < len(raw); i++ {
		char := raw[i]
		if inString {
			out = append(out, char)
			if escaped {
				escaped = false
			} else if char == '\\' {
				escaped = true
			} else if char == '"' {
				inString = false
			}
			continue
		}
		if char == '"' {
			inString = true
		} else if char == '/' && i+1 < len(raw) {
			if raw[i+1] == '/' {
				i += 2
				for i < len(raw) && raw[i] != '\n' && raw[i] != '\r' {
					i++
				}
				i--
				out = append(out, ' ')
				continue
			}
			if raw[i+1] == '*' {
				end := bytes.Index(raw[i+2:], []byte("*/"))
				if end < 0 {
					return nil, errors.New("OpenCode JSONC 块注释未结束")
				}
				i += end + 3
				out = append(out, ' ')
				continue
			}
		}
		out = append(out, char)
	}
	if inString {
		return nil, errors.New("OpenCode JSONC 字符串未结束")
	}
	clean := make([]byte, 0, len(out))
	inString, escaped = false, false
	for i, char := range out {
		if !inString && char == ',' {
			rest := bytes.TrimSpace(out[i+1:])
			if len(rest) > 0 && (rest[0] == '}' || rest[0] == ']') {
				continue
			}
		}
		clean = append(clean, char)
		if inString && escaped {
			escaped = false
			continue
		}
		if inString && char == '\\' {
			escaped = true
			continue
		}
		if char == '"' {
			inString = !inString
		}
	}
	return clean, nil
}
