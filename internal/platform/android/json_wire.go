package android

import (
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// Zero-encoding/json wire helpers for the small fixed-shape JSON messages
// exchanged with the Android Java runtime on hot/startup paths, so apps that
// do not use WebView/Native/Video/Sensors/Speak omit encoding/json (~73 KB).

func appendWireJSONString(dst []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"
	dst = append(dst, '"')
	for i := range len(s) {
		c := s[i]
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if c < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			} else {
				dst = append(dst, c)
			}
		}
	}
	return append(dst, '"')
}

type wireJSONParser struct {
	s   string
	pos int
}

func (p *wireJSONParser) skipWS() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *wireJSONParser) peek() byte {
	p.skipWS()
	if p.pos >= len(p.s) {
		return 0
	}
	return p.s[p.pos]
}

func (p *wireJSONParser) expect(b byte) bool {
	p.skipWS()
	if p.pos >= len(p.s) || p.s[p.pos] != b {
		return false
	}
	p.pos++
	return true
}

func (p *wireJSONParser) parseString() (string, bool) {
	p.skipWS()
	if p.pos >= len(p.s) || p.s[p.pos] != '"' {
		return "", false
	}
	p.pos++
	start := p.pos
	hasEscape := false
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == '"' {
			raw := p.s[start:p.pos]
			p.pos++
			if !hasEscape {
				return raw, true
			}
			return unescapeWireJSONString(raw)
		}
		if c == '\\' {
			hasEscape = true
			p.pos += 2
			continue
		}
		if c < 0x20 {
			return "", false
		}
		p.pos++
	}
	return "", false
}

func unescapeWireJSONString(raw string) (string, bool) {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		i++
		if i >= len(raw) {
			return "", false
		}
		switch raw[i] {
		case '"', '\\', '/':
			b.WriteByte(raw[i])
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			if i+4 >= len(raw) {
				return "", false
			}
			u1, err := strconv.ParseUint(raw[i+1:i+5], 16, 16)
			if err != nil {
				return "", false
			}
			i += 4
			r := rune(u1)
			if utf16.IsSurrogate(r) && i+6 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' {
				if u2, err := strconv.ParseUint(raw[i+3:i+7], 16, 16); err == nil {
					r = utf16.DecodeRune(r, rune(u2))
					i += 6
				}
			}
			var tmp [utf8.UTFMax]byte
			n := utf8.EncodeRune(tmp[:], r)
			b.Write(tmp[:n])
		default:
			return "", false
		}
	}
	return b.String(), true
}

func (p *wireJSONParser) parseInt64() (int64, bool) {
	p.skipWS()
	start := p.pos
	if p.pos < len(p.s) && p.s[p.pos] == '-' {
		p.pos++
	}
	digits := p.pos
	for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		p.pos++
	}
	if p.pos == digits {
		return 0, false
	}
	v, err := strconv.ParseInt(p.s[start:p.pos], 10, 64)
	return v, err == nil
}

func (p *wireJSONParser) parseUint64() (uint64, bool) {
	p.skipWS()
	start := p.pos
	for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		p.pos++
	}
	if p.pos == start {
		return 0, false
	}
	v, err := strconv.ParseUint(p.s[start:p.pos], 10, 64)
	return v, err == nil
}

func (p *wireJSONParser) skipValue() bool {
	switch p.peek() {
	case '"':
		_, ok := p.parseString()
		return ok
	case '{':
		p.pos++
		if p.peek() == '}' {
			p.pos++
			return true
		}
		for {
			if _, ok := p.parseString(); !ok || !p.expect(':') || !p.skipValue() {
				return false
			}
			if p.peek() == ',' {
				p.pos++
				continue
			}
			return p.expect('}')
		}
	case '[':
		p.pos++
		if p.peek() == ']' {
			p.pos++
			return true
		}
		for {
			if !p.skipValue() {
				return false
			}
			if p.peek() == ',' {
				p.pos++
				continue
			}
			return p.expect(']')
		}
	case 't':
		if strings.HasPrefix(p.s[p.pos:], "true") {
			p.pos += 4
			return true
		}
		return false
	case 'f':
		if strings.HasPrefix(p.s[p.pos:], "false") {
			p.pos += 5
			return true
		}
		return false
	case 'n':
		if strings.HasPrefix(p.s[p.pos:], "null") {
			p.pos += 4
			return true
		}
		return false
	default:
		start := p.pos
		for p.pos < len(p.s) {
			c := p.s[p.pos]
			if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
				p.pos++
			} else {
				break
			}
		}
		return p.pos > start
	}
}

func (p *wireJSONParser) parseObject(onField func(key string) bool) bool {
	if !p.expect('{') {
		return false
	}
	if p.peek() == '}' {
		p.pos++
		return true
	}
	for {
		key, ok := p.parseString()
		if !ok || !p.expect(':') || !onField(key) {
			return false
		}
		if p.peek() == ',' {
			p.pos++
			continue
		}
		return p.expect('}')
	}
}

func parseNotificationPressJSON(data string) (action, text string, ok bool) {
	p := wireJSONParser{s: data}
	ok = p.parseObject(func(key string) bool {
		switch strings.ToLower(key) {
		case "action":
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				action = v
			}
			return ok
		case "text":
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				text = v
			}
			return ok
		default:
			return p.skipValue()
		}
	})
	return action, text, ok
}

func parseSharedItemsJSON(data string) ([]driver.SharedItem, bool) {
	p := wireJSONParser{s: data}
	if p.peek() == 'n' {
		return nil, p.skipValue()
	}
	if !p.expect('[') {
		return nil, false
	}
	items := []driver.SharedItem{}
	if p.peek() == ']' {
		p.pos++
		return items, true
	}
	for {
		var item driver.SharedItem
		ok := p.parseObject(func(key string) bool {
			var dst *string
			switch strings.ToLower(key) {
			case "text":
				dst = &item.Text
			case "path":
				dst = &item.Path
			case "name":
				dst = &item.Name
			case "mime":
				dst = &item.MIME
			default:
				return p.skipValue()
			}
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				*dst = v
			}
			return ok
		})
		if !ok {
			return nil, false
		}
		items = append(items, item)
		if p.peek() == ',' {
			p.pos++
			continue
		}
		if !p.expect(']') {
			return nil, false
		}
		return items, true
	}
}

func unavailableReplyJSON(kind string, command []byte) []byte {
	var id uint64
	p := wireJSONParser{s: string(command)}
	_ = p.parseObject(func(key string) bool {
		if strings.EqualFold(key, "id") {
			if v, ok := p.parseUint64(); ok {
				id = v
				return true
			}
			return p.skipValue()
		}
		return p.skipValue()
	})
	var out []byte
	out = append(out, `{"type":`...)
	out = appendWireJSONString(out, kind)
	out = append(out, `,"id":`...)
	out = strconv.AppendUint(out, id, 10)
	out = append(out, `,"error":"unavailable"}`...)
	return out
}

func marshalDownloadCommandJSON(c driver.DownloadCommand) []byte {
	var out []byte
	out = append(out, `{"Op":`...)
	out = appendWireJSONString(out, c.Op)
	out = append(out, `,"ID":`...)
	out = appendWireJSONString(out, c.ID)
	out = append(out, `,"URL":`...)
	out = appendWireJSONString(out, c.URL)
	out = append(out, `,"Path":`...)
	out = appendWireJSONString(out, c.Path)
	out = append(out, `,"CertificatePEM":`...)
	out = appendWireJSONString(out, c.CertificatePEM)
	out = append(out, `,"Headers":`...)
	if c.Headers == nil {
		out = append(out, "null"...)
	} else {
		out = append(out, '{')
		first := true
		for k, v := range c.Headers {
			if !first {
				out = append(out, ',')
			}
			first = false
			out = appendWireJSONString(out, k)
			out = append(out, ':')
			out = appendWireJSONString(out, v)
		}
		out = append(out, '}')
	}
	return append(out, '}')
}

func unmarshalDownloadProgressJSON(data []byte) (driver.DownloadProgress, bool) {
	var prog driver.DownloadProgress
	p := wireJSONParser{s: string(data)}
	ok := p.parseObject(func(key string) bool {
		switch strings.ToLower(key) {
		case "id":
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				prog.ID = v
			}
			return ok
		case "path":
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				prog.Path = v
			}
			return ok
		case "state":
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				prog.State = v
			}
			return ok
		case "error":
			if p.peek() == 'n' {
				return p.skipValue()
			}
			v, ok := p.parseString()
			if ok {
				prog.Error = v
			}
			return ok
		case "loaded":
			v, ok := p.parseInt64()
			if ok {
				prog.Loaded = v
			}
			return ok
		case "total":
			v, ok := p.parseInt64()
			if ok {
				prog.Total = v
			}
			return ok
		default:
			return p.skipValue()
		}
	})
	return prog, ok
}
