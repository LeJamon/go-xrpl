package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const maxRPCJSONDepth = 25

type rpcJSONDocument struct {
	raw   []byte
	value any
}

type rpcJSONParseError struct {
	data    []byte
	offset  int
	extra   int
	message string
}

func (e *rpcJSONParseError) Error() string { return e.message }

func (e *rpcJSONParseError) diagnostic() string {
	line, column := rpcJSONLineColumn(e.data, e.offset)
	diagnostic := fmt.Sprintf("* Line %d, Column %d\n  %s\n", line, column, e.message)
	if e.extra >= 0 {
		extraLine, extraColumn := rpcJSONLineColumn(e.data, e.extra)
		diagnostic += fmt.Sprintf("See Line %d, Column %d for detail.\n", extraLine, extraColumn)
	}
	return diagnostic
}

func rpcJSONLineColumn(data []byte, offset int) (line, column int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(data) {
		offset = len(data)
	}
	line, column = 1, 1
	for i := 0; i < offset; i++ {
		switch data[i] {
		case '\r':
			if i+1 < offset && data[i+1] == '\n' {
				i++
			}
			line++
			column = 1
		case '\n':
			line++
			column = 1
		default:
			column++
		}
	}
	return line, column
}

func rpcJSONDiagnostic(err error) string {
	var parseErr *rpcJSONParseError
	if errors.As(err, &parseErr) {
		return unableToParseRequest + parseErr.diagnostic()
	}
	return unableToParseRequest
}

func parseRPCDocument(data []byte) (rpcJSONDocument, error) {
	canonical, err := canonicalRPCJSON(data)
	if err != nil {
		return rpcJSONDocument{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return rpcJSONDocument{}, err
	}
	normalized, err := normalizeJSONValue(value)
	if err != nil {
		return rpcJSONDocument{}, err
	}
	return rpcJSONDocument{raw: canonical, value: normalized}, nil
}

func decodeJSONUseNumber(data []byte, target any) error {
	document, err := parseRPCDocument(data)
	if err != nil {
		return err
	}
	switch out := target.(type) {
	case *map[string]any:
		if document.value == nil {
			*out = nil
			return nil
		}
		object, ok := document.value.(map[string]any)
		if ok {
			*out = object
			return nil
		}
	case *any:
		*out = document.value
		return nil
	}

	decoder := json.NewDecoder(bytes.NewReader(document.raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

// parseRPCDocument follows rippled's JSON reader at the transport boundary. It
// parses one root value, rejects duplicate object members at every nesting
// level, accepts the reader's // and /* */ comments, and deliberately leaves
// bytes after the first root value unread. The returned raw value keeps number
// tokens intact for handlers while stripping comments and normalizing literal
// control bytes inside strings so standard-library decoders consume the same
// canonical request everywhere downstream.
func canonicalRPCJSON(data []byte) ([]byte, error) {
	parser := rpcJSONParser{data: data}
	return parser.parseDocument()
}

type rpcJSONParser struct {
	data []byte
	pos  int
}

func (p *rpcJSONParser) parseDocument() ([]byte, error) {
	value, err := p.parseValue(0)
	if err != nil {
		return nil, err
	}
	return value, nil
}

func (p *rpcJSONParser) parseValue(depth int) ([]byte, error) {
	if depth > maxRPCJSONDepth {
		return nil, p.error("Syntax error: maximum nesting depth exceeded", p.pos)
	}
	if err := p.skipSpaceComments(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.data) {
		return nil, p.error("Syntax error: value, object or array expected.", p.pos)
	}

	switch p.data[p.pos] {
	case '{':
		return p.parseObject(depth)
	case '[':
		return p.parseArray(depth)
	case '"':
		raw, _, _, err := p.parseString()
		return raw, err
	case 't':
		return p.parseLiteral("true")
	case 'f':
		return p.parseLiteral("false")
	case 'n':
		return p.parseLiteral("null")
	case '-':
		return p.parseNumber()
	default:
		if p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			return p.parseNumber()
		}
		return nil, p.error("Syntax error: value, object or array expected.", p.pos)
	}
}

func (p *rpcJSONParser) parseObject(depth int) ([]byte, error) {
	p.pos++ // '{'
	if err := p.skipSpaceComments(); err != nil {
		return nil, err
	}
	if p.consume('}') {
		return []byte("{}"), nil
	}

	var out bytes.Buffer
	out.WriteByte('{')
	seen := make(map[string]struct{})
	first := true
	for {
		if err := p.skipSpaceComments(); err != nil {
			return nil, err
		}
		key, decodedName, keyStart, err := p.parseString()
		if err != nil {
			var parseErr *rpcJSONParseError
			if errors.As(err, &parseErr) && parseErr.message != "Syntax error: value, object or array expected." && parseErr.message != "JSON member name expected" {
				return nil, err
			}
			return nil, p.error("Missing '}' or object member name", keyStart)
		}

		p.skipWhitespace()
		if !p.consume(':') {
			return nil, p.error("Missing ':' after object member name", p.pos)
		}
		// JsonCpp stores member names through a C-string key. A literal NUL
		// therefore terminates the name before lookup and duplicate detection,
		// while diagnostics retain the complete decoded name.
		name, _, _ := strings.Cut(decodedName, "\x00")
		if _, exists := seen[name]; exists {
			return nil, p.error("Key '"+decodedName+"' appears twice.", keyStart)
		}
		seen[name] = struct{}{}
		if name != decodedName || name != stringValueFromRaw(key) {
			key, _ = json.Marshal(name)
		}
		value, err := p.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}

		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(key)
		out.WriteByte(':')
		out.Write(value)

		if err := p.skipSpaceComments(); err != nil {
			return nil, err
		}
		if p.consume('}') {
			out.WriteByte('}')
			return out.Bytes(), nil
		}
		if !p.consume(',') {
			return nil, p.error("Missing ',' or '}' in object declaration", p.pos)
		}
	}
}

func (p *rpcJSONParser) parseArray(depth int) ([]byte, error) {
	p.pos++ // '['
	p.skipWhitespace()
	if p.consume(']') {
		return []byte("[]"), nil
	}

	var out bytes.Buffer
	out.WriteByte('[')
	first := true
	for {
		value, err := p.parseValue(depth + 1)
		if err != nil {
			return nil, err
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(value)

		if err := p.skipSpaceComments(); err != nil {
			return nil, err
		}
		if p.consume(']') {
			out.WriteByte(']')
			return out.Bytes(), nil
		}
		if !p.consume(',') {
			return nil, p.error("Missing ',' or ']' in array declaration", p.pos)
		}
	}
}

func (p *rpcJSONParser) parseString() ([]byte, string, int, error) {
	if !p.consume('"') {
		return nil, "", p.pos, p.error("JSON member name expected", p.pos)
	}
	start := p.pos - 1
	for p.pos < len(p.data) {
		if p.data[p.pos] == '\\' {
			p.pos++
			if p.pos < len(p.data) {
				p.pos++
			}
			continue
		}
		if p.data[p.pos] == '"' {
			p.pos++
			raw := p.data[start:p.pos]
			value, message, extra := decodeRPCJSONString(raw, start)
			if message != "" {
				return nil, "", start, p.errorWithExtra(message, start, extra)
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, "", start, p.error("Bad escape sequence in string", start)
			}
			return encoded, value, start, nil
		}
		p.pos++
	}
	return nil, "", start, p.error("Syntax error: value, object or array expected.", start)
}

func decodeRPCJSONString(raw []byte, base int) (string, string, int) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return "", "Syntax error: value, object or array expected.", -1
	}
	var decoded strings.Builder
	decoded.Grow(len(raw) - 2)
	end := len(raw) - 1
	for i := 1; i < end; i++ {
		c := raw[i]
		if c != '\\' {
			decoded.WriteByte(c)
			continue
		}
		i++
		if i >= end {
			return "", "Empty escape sequence in string", base + i
		}
		escape := raw[i]
		switch escape {
		case '"', '/', '\\':
			decoded.WriteByte(escape)
		case 'b':
			decoded.WriteByte('\b')
		case 'f':
			decoded.WriteByte('\f')
		case 'n':
			decoded.WriteByte('\n')
		case 'r':
			decoded.WriteByte('\r')
		case 't':
			decoded.WriteByte('\t')
		case 'u':
			i++
			unicode, message, extra, ok := decodeRPCUnicode(raw, i, end, base)
			if !ok {
				return "", message, extra
			}
			if unicode >= 0xD800 && unicode <= 0xDBFF {
				if end-i < 6 {
					return "", "additional six characters expected to parse unicode surrogate pair.", base + i
				}
				if raw[i] != '\\' || raw[i+1] != 'u' {
					return "", "expecting another \\u token to begin the second half of a unicode surrogate pair", base + i
				}
				i += 2
				second, message, extra, ok := decodeRPCUnicode(raw, i, end, base)
				if !ok {
					return "", message, extra
				}
				unicode = 0x10000 + ((unicode & 0x3ff) << 10) + (second & 0x3ff)
			}
			decoded.WriteString(rpcCodePointToUTF8(unicode))
		default:
			return "", "Bad escape sequence in string", base + i + 1
		}
	}
	return decoded.String(), "", -1
}

func decodeRPCUnicode(raw []byte, start, end, base int) (uint32, string, int, bool) {
	if end-start < 4 {
		return 0, "Bad unicode escape sequence in string: four digits expected.", base + start, false
	}
	var value uint32
	for i := 0; i < 4; i++ {
		c := raw[start+i]
		value <<= 4
		switch {
		case c >= '0' && c <= '9':
			value += uint32(c - '0')
		case c >= 'a' && c <= 'f':
			value += uint32(c-'a') + 10
		case c >= 'A' && c <= 'F':
			value += uint32(c-'A') + 10
		default:
			return 0, "Bad unicode escape sequence in string: hexadecimal digit expected.", base + start + i + 1, false
		}
	}
	return value, "", -1, true
}

func rpcCodePointToUTF8(cp uint32) string {
	if cp <= 0x7f {
		return string([]byte{byte(cp)})
	}
	if cp <= 0x7ff {
		return string([]byte{byte(0xc0 | (cp >> 6)), byte(0x80 | (cp & 0x3f))})
	}
	if cp <= 0xffff {
		return string([]byte{byte(0xe0 | (cp >> 12)), byte(0x80 | ((cp >> 6) & 0x3f)), byte(0x80 | (cp & 0x3f))})
	}
	if cp <= 0x10ffff {
		return string([]byte{byte(0xf0 | (cp >> 18)), byte(0x80 | ((cp >> 12) & 0x3f)), byte(0x80 | ((cp >> 6) & 0x3f)), byte(0x80 | (cp & 0x3f))})
	}
	return ""
}

func (p *rpcJSONParser) parseLiteral(literal string) ([]byte, error) {
	if len(p.data)-p.pos < len(literal) || string(p.data[p.pos:p.pos+len(literal)]) != literal {
		return nil, p.error("Syntax error: value, object or array expected.", p.pos)
	}
	start := p.pos
	p.pos += len(literal)
	return p.data[start:p.pos], nil
}

func (p *rpcJSONParser) parseNumber() ([]byte, error) {
	start := p.pos
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case '.', 'e', 'E', '+', '-':
			p.pos++
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			p.pos++
		default:
			goto tokenComplete
		}
	}

tokenComplete:
	raw := p.data[start:p.pos]
	if len(raw) == 1 && raw[0] == '-' {
		return nil, p.error("'-' is not a valid number.", start)
	}
	if len(raw) == 0 || raw[0] == '+' {
		return nil, p.error("is not a number.", start)
	}

	if jsonNumberIsReal(raw) {
		number, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || (number == 0 && jsonNumberHasNonZeroMantissa(raw)) {
			return nil, p.error("'"+string(raw)+"' is not a number.", start)
		}
		return normalizeJSONRealToken(raw), nil
	}

	digits := raw
	negative := false
	if digits[0] == '-' {
		negative = true
		digits = digits[1:]
	}
	if len(digits) == 0 {
		return nil, p.error("'-' is not a valid number.", start)
	}
	unsigned, err := strconv.ParseUint(string(digits), 10, 64)
	if err != nil || (!negative && unsigned > 1<<32-1) || (negative && unsigned > 1<<31) {
		return nil, p.error("'"+string(raw)+"' exceeds the allowable range.", start)
	}
	return normalizeJSONNumberToken(raw), nil
}

func jsonNumberIsReal(raw []byte) bool {
	for i, c := range raw {
		if c == '.' || c == 'e' || c == 'E' || c == '+' || (c == '-' && i > 0) {
			return true
		}
	}
	return false
}

func jsonNumberHasNonZeroMantissa(raw []byte) bool {
	for _, c := range raw {
		if c == 'e' || c == 'E' {
			break
		}
		if c >= '1' && c <= '9' {
			return true
		}
	}
	return false
}

// JsonCpp's lexer accepts leading zeroes and keeps the complete run of number
// punctuation in one token. The standard decoder used after the reader does
// not accept leading zeroes, so strip only those zeroes while retaining the
// original numeric spelling for diagnostics and preserving real precision.
func normalizeJSONNumberToken(raw []byte) []byte {
	start := 0
	if raw[0] == '-' {
		start = 1
	}
	end := start
	for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
		end++
	}
	if end-start <= 1 {
		return raw
	}
	firstNonZero := start
	for firstNonZero < end-1 && raw[firstNonZero] == '0' {
		firstNonZero++
	}
	if firstNonZero == start {
		return raw
	}
	out := make([]byte, 0, len(raw)-firstNonZero+start)
	out = append(out, raw[:start]...)
	out = append(out, raw[firstNonZero:]...)
	return out
}

func normalizeJSONRealToken(raw []byte) []byte {
	sign := []byte(nil)
	if raw[0] == '-' {
		sign = raw[:1]
		raw = raw[1:]
	}
	exponent := len(raw)
	if index := bytes.IndexAny(raw, "eE"); index >= 0 {
		exponent = index
	}
	mantissa := raw[:exponent]
	exponentPart := raw[exponent:]
	dot := bytes.IndexByte(mantissa, '.')
	if dot < 0 {
		mantissa = normalizeJSONNumberToken(mantissa)
		out := make([]byte, 0, len(sign)+len(mantissa)+len(exponentPart))
		out = append(out, sign...)
		out = append(out, mantissa...)
		out = append(out, exponentPart...)
		return out
	}
	integer := mantissa[:dot]
	fraction := mantissa[dot+1:]
	if len(integer) == 0 {
		integer = []byte{'0'}
	} else {
		integer = normalizeJSONNumberToken(integer)
	}
	if len(fraction) == 0 {
		fraction = []byte{'0'}
	}
	out := make([]byte, 0, len(sign)+len(integer)+1+len(fraction)+len(exponentPart))
	out = append(out, sign...)
	out = append(out, integer...)
	out = append(out, '.')
	out = append(out, fraction...)
	out = append(out, exponentPart...)
	return out
}

func (p *rpcJSONParser) skipWhitespace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *rpcJSONParser) skipSpaceComments() error {
	for {
		p.skipWhitespace()
		if p.pos+1 >= len(p.data) || p.data[p.pos] != '/' {
			return nil
		}
		switch p.data[p.pos+1] {
		case '/':
			p.pos += 2
			for p.pos < len(p.data) && p.data[p.pos] != '\r' && p.data[p.pos] != '\n' {
				p.pos++
			}
		case '*':
			commentStart := p.pos
			p.pos += 2
			for p.pos+1 < len(p.data) && !(p.data[p.pos] == '*' && p.data[p.pos+1] == '/') {
				p.pos++
			}
			if p.pos+1 >= len(p.data) {
				return p.error("Syntax error: value, object or array expected.", commentStart)
			}
			p.pos += 2
		default:
			return nil
		}
	}
}

func (p *rpcJSONParser) consume(want byte) bool {
	if p.pos >= len(p.data) || p.data[p.pos] != want {
		return false
	}
	p.pos++
	return true
}

func (p *rpcJSONParser) error(message string, offset int) error {
	return &rpcJSONParseError{data: p.data, offset: offset, extra: -1, message: message}
}

func (p *rpcJSONParser) errorWithExtra(message string, offset, extra int) error {
	return &rpcJSONParseError{data: p.data, offset: offset, extra: extra, message: message}
}

func stringValueFromRaw(raw []byte) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

func (value jsonReal) MarshalJSON() ([]byte, error) {
	return []byte(strconv.FormatFloat(float64(value), 'g', 16, 64)), nil
}

func normalizeJSONValue(value any) (any, error) {
	return normalizeJSONValueAtDepth(value, 0)
}

func normalizeJSONValueAtDepth(value any, depth int) (any, error) {
	if depth > maxRPCJSONDepth {
		return nil, errors.New("maximum JSON nesting depth exceeded")
	}
	switch value := value.(type) {
	case json.Number:
		raw := value.String()
		if strings.ContainsAny(raw, ".eE") {
			number, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid JSON number %q: %w", raw, err)
			}
			if number == 0 {
				mantissa := raw
				if exponent := strings.IndexAny(mantissa, "eE"); exponent >= 0 {
					mantissa = mantissa[:exponent]
				}
				if strings.ContainsAny(mantissa, "123456789") {
					return nil, fmt.Errorf("invalid JSON number %q: %w", raw, strconv.ErrRange)
				}
			}
			return jsonReal(number), nil
		}
		if strings.HasPrefix(raw, "-") {
			number, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || number < -1<<31 {
				return nil, fmt.Errorf("JSON integer %q exceeds the allowable range", raw)
			}
			return int32(number), nil
		}
		number, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || number > 1<<32-1 {
			return nil, fmt.Errorf("JSON integer %q exceeds the allowable range", raw)
		}
		if number <= 1<<31-1 {
			return int32(number), nil
		}
		return uint32(number), nil
	case map[string]any:
		for key, item := range value {
			normalized, err := normalizeJSONValueAtDepth(item, depth+1)
			if err != nil {
				return nil, err
			}
			value[key] = normalized
		}
	case []any:
		for i, item := range value {
			normalized, err := normalizeJSONValueAtDepth(item, depth+1)
			if err != nil {
				return nil, err
			}
			value[i] = normalized
		}
	}
	return value, nil
}
