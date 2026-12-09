package dbx

import (
	"fmt"
	"strconv"
	"strings"
)

func rebind(dialect Dialect, query string) (string, error) {
	switch dialect {
	case SQLite:
		return query, nil
	case Postgres:
		return rebindPostgres(query)
	default:
		return "", fmt.Errorf("unsupported SQL dialect %d", dialect)
	}
}

// rebindPostgres accepts shared SQL with bare ? placeholders. PostgreSQL
// queries with native placeholders or question-mark operators use Native.
func rebindPostgres(query string) (string, error) {
	var result strings.Builder
	written, parameter := 0, 0
	previousIdentifierEnd := -1

	for i := 0; i < len(query); {
		rest := query[i:]
		length := 1
		switch {
		case rest[0] == '?':
			if len(rest) > 1 && isDigit(rest[1]) {
				return "", fmt.Errorf("numbered SQLite parameter at byte %d in shared PostgreSQL SQL", i)
			}
			if parameter == 0 {
				result.Grow(len(query))
			}
			parameter++
			result.WriteString(query[written:i])
			// A dollar sign can extend a preceding unquoted identifier.
			if previousIdentifierEnd == i {
				result.WriteByte(' ')
			}
			result.WriteByte('$')
			result.WriteString(strconv.Itoa(parameter))
			written = i + 1
			// An identifier immediately after a parameter is invalid in PostgreSQL.
			if written < len(query) && isIdentifierStart(query[written]) {
				result.WriteByte(' ')
			}
		case rest[0] == '\'' || rest[0] == '"':
			length = quotedLength(rest, false)
		case len(rest) > 1 && (rest[0] == 'e' || rest[0] == 'E') && rest[1] == '\'':
			length = 1 + quotedLength(rest[1:], true)
		case strings.HasPrefix(rest, "--"):
			length = lineCommentLength(rest)
		case strings.HasPrefix(rest, "/*"):
			length = blockCommentLength(rest)
		case rest[0] == '$':
			length = dollarQuotedLength(rest)
		case isIdentifierStart(rest[0]):
			for length < len(rest) && (isIdentifierStart(rest[length]) || isDigit(rest[length]) || rest[length] == '$') {
				length++
			}
			previousIdentifierEnd = i + length
		}
		if length <= 0 {
			return "", fmt.Errorf("unterminated SQL quote or comment at byte %d", i)
		}
		i += length
	}

	if parameter == 0 {
		return query, nil
	}
	result.WriteString(query[written:])
	return result.String(), nil
}

func quotedLength(query string, escape bool) int {
	quote := query[0]
	for i := 1; i < len(query); i++ {
		switch {
		case escape && query[i] == '\\':
			i++
		case query[i] == quote:
			next := i + 1
			if next < len(query) && query[next] == quote {
				i = next
				continue
			}
			if escape {
				// PostgreSQL's E string escape rules also apply to a
				// continuation separated by whitespace with a newline.
				if continuation := escapeStringContinuation(query[next:]); continuation >= 0 {
					i = next + continuation
					continue
				}
			}
			return next
		}
	}
	return -1
}

func escapeStringContinuation(query string) int {
	newline := false
	for i := 0; i < len(query); {
		switch query[i] {
		case '\r', '\n':
			newline = true
			i++
		case ' ', '\t', '\f':
			i++
		case '-':
			if !strings.HasPrefix(query[i:], "--") {
				return -1
			}
			i += lineCommentLength(query[i:])
		case '\'':
			if newline {
				return i
			}
			return -1
		default:
			return -1
		}
	}
	return -1
}

func lineCommentLength(query string) int {
	if end := strings.IndexAny(query, "\r\n"); end >= 0 {
		return end
	}
	return len(query)
}

func blockCommentLength(query string) int {
	depth := 1
	for i := 2; i+1 < len(query); {
		switch query[i : i+2] {
		case "/*":
			depth++
			i += 2
		case "*/":
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return -1
}

func dollarQuotedLength(query string) int {
	end := 1
	if end < len(query) && isIdentifierStart(query[end]) {
		end++
		for end < len(query) && (isIdentifierStart(query[end]) || isDigit(query[end])) {
			end++
		}
	}
	if end == len(query) || query[end] != '$' {
		return 1
	}
	delimiter := query[:end+1]
	closing := strings.Index(query[len(delimiter):], delimiter)
	if closing < 0 {
		return -1
	}
	return 2*len(delimiter) + closing
}

func isIdentifierStart(ch byte) bool {
	return ch == '_' || ch >= 0x80 || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z'
}

func isDigit(ch byte) bool { return ch >= '0' && ch <= '9' }
