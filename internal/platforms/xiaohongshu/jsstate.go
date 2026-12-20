package xiaohongshu

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
)

var reNextDataScript = regexp.MustCompile(`(?is)<script[^>]*id=["']__NEXT_DATA__["'][^>]*>([\s\S]*?)</script>`)

var stateAssignmentMarkers = []string{
	"window.__INITIAL_STATE__",
	"window.__INITIAL_SSR_STATE__",
	"__INITIAL_STATE__",
	"window.__NEXT_DATA__",
	"window.__NUXT__",
}

// extractStateJSONFromHTML locates SSR state assignments (including `JSON.parse("...")` wrappers
// and `<script id="__NEXT_DATA__">` blocks) and lexically normalizes JS literals into strict RFC 8259 JSON.
func extractStateJSONFromHTML(html string) (string, bool) {
	if rawObj, ok := extractAssignedStateLiteral(html, stateAssignmentMarkers...); ok {
		return sanitizeJSValueToJSON(rawObj), true
	}
	if m := reNextDataScript.FindStringSubmatch(html); len(m) == 2 {
		body := strings.TrimSpace(m[1])
		if strings.HasPrefix(body, "{") {
			return sanitizeJSValueToJSON(body), true
		}
	}
	return "", false
}

func extractAssignedStateLiteral(html string, markers ...string) (string, bool) {
	for _, marker := range markers {
		searchFrom := 0
		for searchFrom < len(html) {
			idx := strings.Index(html[searchFrom:], marker)
			if idx < 0 {
				break
			}
			absIdx := searchFrom + idx
			// Ensure `__INITIAL_STATE__` is not preceded by an identifier character.
			if absIdx > 0 && isIdentChar(html[absIdx-1]) {
				searchFrom = absIdx + len(marker)
				continue
			}
			pos := absIdx + len(marker)
			searchFrom = pos

			pos = skipJSWhitespaceAndComments(html, pos)
			if pos >= len(html) || html[pos] != '=' || (pos+1 < len(html) && html[pos+1] == '=') {
				continue
			}
			pos++
			pos = skipJSWhitespaceAndComments(html, pos)
			if pos >= len(html) {
				continue
			}

			// Direct object literal `{ ... }`
			if html[pos] == '{' {
				if obj, ok := scanBalancedDelimiter(html[pos:], '{', '}'); ok {
					return obj, true
				}
				continue
			}

			// `JSON.parse("...")` or `JSON.parse('...')`
			if strings.HasPrefix(html[pos:], "JSON.parse") {
				p := skipJSWhitespaceAndComments(html, pos+len("JSON.parse"))
				if p < len(html) && html[p] == '(' {
					p = skipJSWhitespaceAndComments(html, p+1)
					if p < len(html) && (html[p] == '"' || html[p] == '\'') {
						if unquoted, _, ok := decodeJSStringLiteral(html, p); ok {
							trimmed := strings.TrimSpace(unquoted)
							if strings.HasPrefix(trimmed, "{") {
								return trimmed, true
							}
						}
					}
				}
			}
		}
	}
	return "", false
}

func skipJSWhitespaceAndComments(s string, pos int) int {
	n := len(s)
	for pos < n {
		ch := s[pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			pos++
			continue
		}
		if ch == '/' && pos+1 < n {
			if s[pos+1] == '/' {
				pos += 2
				for pos < n && s[pos] != '\n' {
					pos++
				}
				continue
			}
			if s[pos+1] == '*' {
				end := strings.Index(s[pos+2:], "*/")
				if end < 0 {
					return n
				}
				pos += 2 + end + 2
				continue
			}
		}
		break
	}
	return pos
}

func scanBalancedDelimiter(s string, openCh, closeCh byte) (string, bool) {
	if len(s) == 0 || s[0] != openCh {
		return "", false
	}
	depth := 0
	var quote byte
	escaped := false
	n := len(s)

	for i := 0; i < n; i++ {
		ch := s[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}

		// Skip JS comments outside string literals so `{` or `"` inside comments never corrupt brace matching.
		if ch == '/' && i+1 < n {
			if s[i+1] == '/' {
				i += 2
				for i < n && s[i] != '\n' {
					i++
				}
				continue
			}
			if s[i+1] == '*' {
				end := strings.Index(s[i+2:], "*/")
				if end < 0 {
					return "", false
				}
				i += 2 + end + 1
				continue
			}
		}

		switch ch {
		case '"', '\'':
			quote = ch
		case openCh:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				return s[:i+1], true
			}
		}
	}
	return "", false
}

func scanBalancedBraces(s string) (string, bool) {
	return scanBalancedDelimiter(s, '{', '}')
}

func decodeJSStringLiteral(s string, start int) (string, int, bool) {
	if start >= len(s) || (s[start] != '"' && s[start] != '\'') {
		return "", start, false
	}
	quote := s[start]
	var out strings.Builder
	n := len(s)
	for i := start + 1; i < n; i++ {
		ch := s[i]
		if ch == quote {
			return out.String(), i + 1, true
		}
		if ch == '\\' && i+1 < n {
			i++
			esc := s[i]
			switch esc {
			case 'n':
				out.WriteByte('\n')
			case 'r':
				out.WriteByte('\r')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			case 'f':
				out.WriteByte('\f')
			case '\\', '"', '\'', '/':
				out.WriteByte(esc)
			case 'x':
				if i+2 < n && isHexByte(s[i+1]) && isHexByte(s[i+2]) {
					val := (hexVal(s[i+1]) << 4) | hexVal(s[i+2])
					out.WriteRune(rune(val))
					i += 2
				} else {
					out.WriteByte('x')
				}
			case 'u':
				if i+4 < n && isHexByte(s[i+1]) && isHexByte(s[i+2]) && isHexByte(s[i+3]) && isHexByte(s[i+4]) {
					var r rune
					for k := 1; k <= 4; k++ {
						r = (r << 4) | rune(hexVal(s[i+k]))
					}
					i += 4
					if utf16.IsSurrogate(r) && i+6 < n && s[i+1] == '\\' && s[i+2] == 'u' &&
						isHexByte(s[i+3]) && isHexByte(s[i+4]) && isHexByte(s[i+5]) && isHexByte(s[i+6]) {
						var r2 rune
						for k := 3; k <= 6; k++ {
							r2 = (r2 << 4) | rune(hexVal(s[i+k]))
						}
						if decoded := utf16.DecodeRune(r, r2); decoded != unicode.ReplacementChar {
							out.WriteRune(decoded)
							i += 6
							continue
						}
					}
					out.WriteRune(r)
				} else {
					out.WriteByte('u')
				}
			default:
				out.WriteByte(esc)
			}
			continue
		}
		out.WriteByte(ch)
	}
	return "", n, false
}

// sanitizeJSValueToJSON lexically normalizes JavaScript object literals into valid RFC 8259 JSON:
//   - Tracks BOTH double-quoted ("...") and single-quoted ('...') strings symmetrically;
//   - Rewrites single-quoted strings into valid double-quoted JSON strings (escaping inner `"`, unescaping `\'`);
//   - Escapes raw ASCII control bytes (< 0x20) and `\xHH` / `\'` escapes inside strings;
//   - Preserves words like `undefined` or `new Map()` inside strings verbatim without corruption;
//   - Outside strings: strips comments and trailing commas, converts `undefined` / `NaN` / `[-]Infinity` /
//     `void 0` / `function(...){...}` / `new Date(...)` to `null`, and unwraps `new Map([...])` / `new Set([...])` to `[...]`.
func sanitizeJSValueToJSON(src string) string {
	var out strings.Builder
	out.Grow(len(src) + 32)

	n := len(src)
	i := 0
	for i < n {
		ch := src[i]

		// 1. String literal (both `"` and `'`)
		if ch == '"' || ch == '\'' {
			nextIdx := writeSanitizedJSONString(&out, src, i)
			i = nextIdx
			continue
		}

		// 2. JS single-line and block comments outside strings
		if ch == '/' && i+1 < n {
			if src[i+1] == '/' {
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if src[i+1] == '*' {
				end := strings.Index(src[i+2:], "*/")
				if end < 0 {
					break
				}
				i += 2 + end + 2
				continue
			}
		}

		// 3. `-Infinity` or `+Infinity` outside strings
		if (ch == '-' || ch == '+') && i+9 <= n && src[i+1:i+9] == "Infinity" && !isIdentChar(byteAt(src, i+9)) {
			out.WriteString("null")
			i += 9
			continue
		}

		// 4. `undefined`, `NaN`, `Infinity`, `void <expr>`, `function(...){...}`, `new Map/Set/Date(...)`
		if !isIdentChar(byteAt(src, i-1)) {
			if ch == 'u' && matchKeyword(src, i, "undefined") {
				out.WriteString("null")
				i += len("undefined")
				continue
			}
			if ch == 'N' && matchKeyword(src, i, "NaN") {
				out.WriteString("null")
				i += len("NaN")
				continue
			}
			if ch == 'I' && matchKeyword(src, i, "Infinity") {
				out.WriteString("null")
				i += len("Infinity")
				continue
			}
			if ch == 'v' && matchKeyword(src, i, "void") {
				if endVoid, ok := skipVoidExpr(src, i+len("void")); ok {
					out.WriteString("null")
					i = endVoid
					continue
				}
			}
			if ch == 'f' && matchKeyword(src, i, "function") {
				if endFn, ok := skipJSFunction(src, i); ok {
					out.WriteString("null")
					i = endFn
					continue
				}
			}
			if ch == 'n' && matchKeyword(src, i, "new") {
				if replacement, nextPos, ok := rewriteJSNewExpr(src, i); ok {
					out.WriteString(replacement)
					i = nextPos
					continue
				}
			}
		}

		// 5. Trailing comma before `}` or `]` (ignoring intervening whitespace and comments)
		if ch == ',' {
			j := skipJSWhitespaceAndComments(src, i+1)
			if j < n && (src[j] == '}' || src[j] == ']') {
				i++
				continue
			}
		}

		out.WriteByte(ch)
		i++
	}

	return out.String()
}

// sanitizeJSUndefinedOutsideStrings is retained as an internal alias calling the full lexical sanitizer.
func sanitizeJSUndefinedOutsideStrings(src string) string {
	return sanitizeJSValueToJSON(src)
}

func writeSanitizedJSONString(out *strings.Builder, src string, start int) int {
	quote := src[start]
	n := len(src)
	out.WriteByte('"')

	i := start + 1
	for i < n {
		ch := src[i]
		if ch == quote {
			out.WriteByte('"')
			return i + 1
		}
		if ch == '\\' {
			if i+1 >= n {
				out.WriteString(`\\`)
				i++
				continue
			}
			esc := src[i+1]
			switch esc {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				out.WriteByte('\\')
				out.WriteByte(esc)
				i += 2
			case '\'':
				// `\'` is valid in JS but illegal in RFC 8259 JSON; emit plain `'`.
				out.WriteByte('\'')
				i += 2
			case 'v':
				out.WriteString(`\u000b`)
				i += 2
			case '0':
				if i+2 >= n || src[i+2] < '0' || src[i+2] > '9' {
					out.WriteString(`\u0000`)
					i += 2
				} else {
					out.WriteByte('0')
					i += 2
				}
			case 'x':
				if i+3 < n && isHexByte(src[i+2]) && isHexByte(src[i+3]) {
					out.WriteString(`\u00`)
					out.WriteByte(src[i+2])
					out.WriteByte(src[i+3])
					i += 4
				} else {
					out.WriteByte('x')
					i += 2
				}
			case 'u':
				if i+5 < n && isHexByte(src[i+2]) && isHexByte(src[i+3]) && isHexByte(src[i+4]) && isHexByte(src[i+5]) {
					out.WriteString(src[i : i+6])
					i += 6
				} else {
					out.WriteByte('u')
					i += 2
				}
			case '\n':
				// JS multi-line string continuation `\<LF>`
				i += 2
			case '\r':
				if i+2 < n && src[i+2] == '\n' {
					i += 3
				} else {
					i += 2
				}
			default:
				// Unknown JS escape `\<char>` -> emit literal `<char>` (escaping `"` if needed).
				if esc == '"' {
					out.WriteString(`\"`)
				} else if esc < 0x20 {
					writeUnicodeControlEscape(out, esc)
				} else {
					out.WriteByte(esc)
				}
				i += 2
			}
			continue
		}

		// Inside a single-quoted JS string, an unescaped `"` must be escaped for JSON.
		if ch == '"' {
			out.WriteString(`\"`)
			i++
			continue
		}

		// Raw unescaped ASCII control character (< 0x20) inside string literal must be escaped for RFC 8259 JSON.
		if ch < 0x20 {
			writeUnicodeControlEscape(out, ch)
			i++
			continue
		}

		out.WriteByte(ch)
		i++
	}

	out.WriteByte('"')
	return n
}

func writeUnicodeControlEscape(out *strings.Builder, b byte) {
	switch b {
	case '\b':
		out.WriteString(`\b`)
	case '\f':
		out.WriteString(`\f`)
	case '\n':
		out.WriteString(`\n`)
	case '\r':
		out.WriteString(`\r`)
	case '\t':
		out.WriteString(`\t`)
	default:
		out.WriteString(fmt.Sprintf(`\u%04x`, b))
	}
}

func rewriteJSNewExpr(src string, start int) (string, int, bool) {
	pos := skipJSWhitespaceAndComments(src, start+len("new"))
	n := len(src)
	identStart := pos
	for pos < n && (isIdentChar(src[pos]) || src[pos] == '.') {
		pos++
	}
	if pos == identStart {
		return "", 0, false
	}
	ctor := src[identStart:pos]
	p := skipJSWhitespaceAndComments(src, pos)
	if p >= n || src[p] != '(' {
		return "", 0, false
	}
	callParens, ok := scanBalancedDelimiter(src[p:], '(', ')')
	if !ok {
		return "", 0, false
	}
	nextPos := p + len(callParens)
	inner := strings.TrimSpace(callParens[1 : len(callParens)-1])

	switch ctor {
	case "Map", "Set", "Array":
		if inner == "" {
			return "[]", nextPos, true
		}
		sanitizedInner := strings.TrimSpace(sanitizeJSValueToJSON(inner))
		if strings.HasPrefix(sanitizedInner, "[") {
			return sanitizedInner, nextPos, true
		}
		return "[" + sanitizedInner + "]", nextPos, true
	default:
		// e.g. `new Date(...)`, `new RegExp(...)`, `new Error(...)` -> `null`
		return "null", nextPos, true
	}
}

func skipVoidExpr(src string, pos int) (int, bool) {
	n := len(src)
	p := skipJSWhitespaceAndComments(src, pos)
	if p >= n {
		return 0, false
	}
	if src[p] == '(' {
		grp, ok := scanBalancedDelimiter(src[p:], '(', ')')
		if !ok {
			return 0, false
		}
		return p + len(grp), true
	}
	end := p
	for end < n && (isIdentChar(src[end]) || src[end] == '.') {
		end++
	}
	if end == p {
		return 0, false
	}
	return end, true
}

func skipJSFunction(src string, start int) (int, bool) {
	n := len(src)
	i := start + len("function")
	for i < n && src[i] != '(' {
		if src[i] == '{' || src[i] == ';' {
			return 0, false
		}
		i++
	}
	if i >= n {
		return 0, false
	}
	params, ok := scanBalancedDelimiter(src[i:], '(', ')')
	if !ok {
		return 0, false
	}
	p := skipJSWhitespaceAndComments(src, i+len(params))
	if p >= n || src[p] != '{' {
		return 0, false
	}
	body, ok := scanBalancedBraces(src[p:])
	if !ok {
		return 0, false
	}
	return p + len(body), true
}

func matchKeyword(src string, pos int, kw string) bool {
	end := pos + len(kw)
	if end > len(src) || src[pos:end] != kw {
		return false
	}
	return !isIdentChar(byteAt(src, end))
}

func byteAt(s string, idx int) byte {
	if idx < 0 || idx >= len(s) {
		return 0
	}
	return s[idx]
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func hexVal(b byte) byte {
	switch {
	case b >= '0' && b <= '9':
		return b - '0'
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10
	default:
		return 0
	}
}
