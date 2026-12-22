package migrate

import "strings"

// Split cuts a script into statements at the semicolons that end them. It
// knows quotes, dollar quotes, comments and BEGIN ATOMIC function bodies.
// Statements without any SQL are left out.
func Split(sql string) []string {
	var out []string
	start, depth := 0, 0
	content := false // something other than space and comments
	prev := ""       // previous word, lower case
	flush := func(end int) {
		if content {
			out = append(out, strings.TrimSpace(sql[start:end]))
		}
		start, depth, content, prev = end, 0, false, ""
	}
	for i := 0; i < len(sql); {
		switch c := sql[i]; {
		case strings.HasPrefix(sql[i:], "--"):
			i = after(sql, i, "\n")
			continue
		case strings.HasPrefix(sql[i:], "/*"):
			i = skipComment(sql, i)
			continue
		case c == ';' && depth == 0:
			i++
			flush(i)
			continue
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ';':
			i++
			continue
		case c == '\'':
			// E'' strings also escape with a backslash.
			i = skipQuoted(sql, i, c, prev == "e" && i > 0 && (sql[i-1] == 'e' || sql[i-1] == 'E'))
			prev = ""
		case c == '"':
			i = skipQuoted(sql, i, c, false)
			prev = ""
		case c == '$':
			i, prev = skipDollar(sql, i), ""
		case isWord(c):
			j := i + 1
			for j < len(sql) && (isWord(sql[j]) || sql[j] == '$') {
				j++
			}
			w := strings.ToLower(sql[i:j])
			switch {
			case depth == 0 && prev == "begin" && w == "atomic":
				depth = 1
			case depth > 0 && w == "case":
				depth++
			case depth > 0 && w == "end":
				depth--
			}
			i, prev = j, w
		default:
			i, prev = i+1, ""
		}
		content = true
	}
	flush(len(sql))
	return out
}

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func after(s string, i int, end string) int {
	if j := strings.Index(s[i:], end); j >= 0 {
		return i + j + len(end)
	}
	return len(s)
}

func skipComment(s string, i int) int {
	for depth := 0; i < len(s); {
		switch {
		case strings.HasPrefix(s[i:], "/*"):
			depth++
			i += 2
		case strings.HasPrefix(s[i:], "*/"):
			i += 2
			if depth--; depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

func skipQuoted(s string, i int, q byte, backslash bool) int {
	for i++; i < len(s); i++ {
		if backslash && s[i] == '\\' {
			i++
		} else if s[i] == q {
			if i+1 < len(s) && s[i+1] == q {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(s)
}

func skipDollar(s string, i int) int {
	j := i + 1
	for j < len(s) && isWord(s[j]) {
		j++
	}
	if j >= len(s) || s[j] != '$' || j > i+1 && s[i+1] >= '0' && s[i+1] <= '9' {
		return i + 1 // a parameter like $1
	}
	return after(s, j+1, s[i:j+1])
}

// words returns the first words of a statement, lower case, for checks.
func words(stmt string, n int) string {
	var out []string
	for i := 0; i < len(stmt) && len(out) < n; {
		switch {
		case strings.HasPrefix(stmt[i:], "--"):
			i = after(stmt, i, "\n")
		case strings.HasPrefix(stmt[i:], "/*"):
			i = skipComment(stmt, i)
		case isWord(stmt[i]):
			j := i
			for j < len(stmt) && isWord(stmt[j]) {
				j++
			}
			out = append(out, strings.ToLower(stmt[i:j]))
			i = j
		case strings.IndexByte(" \t\r\n;", stmt[i]) >= 0:
			i++
		default:
			return strings.Join(out, " ")
		}
	}
	return strings.Join(out, " ")
}
