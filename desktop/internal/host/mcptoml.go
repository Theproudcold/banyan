package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Parse statements before splicing the Banyan settings. Offsets refer to the
// original bytes so other tools' values, comments and line endings stay intact.
type tomlDocument struct {
	raw        []byte
	statements []tomlStatement
}

type tomlStatement struct {
	key                              []string
	comments                         []int
	start, valueStart, valueEnd, end int
	header, array                    bool
	value                            any
}

type tomlParser struct {
	raw      []byte
	pos      int
	comments []int
}

func parseTOML(raw []byte) (tomlDocument, error) {
	doc := tomlDocument{raw: raw}
	p := tomlParser{raw: raw}
	if !utf8.Valid(raw) {
		return doc, errors.New("Codex 配置的 UTF-8 编码有误")
	}
	for i, ch := range raw {
		if ch == 0x7f || ch < 0x20 && ch != '\t' && ch != '\n' && (ch != '\r' || i+1 == len(raw) || raw[i+1] != '\n') {
			p.pos = i
			return doc, p.invalid()
		}
	}
	// Scope assignments within each array-table instance.
	tables, values := map[string]byte{}, map[string]bool{}
	arrayInstance := map[string]int{}
	scopes := func(key []string) string {
		var path, result string
		for _, part := range key {
			path += "/" + strconv.Quote(part)
			result += "/" + strconv.Quote(part)
			if n := arrayInstance[path]; n != 0 {
				result += "[" + strconv.Itoa(n) + "]"
			}
		}
		return result
	}
	var base []string
	for p.pos < len(raw) {
		start := p.pos
		p.comments = nil
		p.space(false)
		if p.peek() == '#' || p.peek() == '\r' || p.peek() == '\n' || p.pos == len(raw) {
			if !p.endLine() {
				return doc, p.invalid()
			}
			continue
		}
		st := tomlStatement{start: start}
		if p.take('[') {
			st.header, st.array = true, p.take('[')
			key, ok := p.key()
			if !ok || !p.take(']') || st.array && !p.take(']') {
				return doc, p.invalid()
			}
			base, st.key = key, key
			k := scopes(key)
			if st.array {
				path := tomlKey(key)
				if arrayInstance[path] == 0 && (tables[k] != 0 || values[k]) {
					return doc, p.invalid()
				}
				for old := range arrayInstance {
					if strings.HasPrefix(old, path+"/") {
						delete(arrayInstance, old)
					}
				}
				arrayInstance[path]++
				k = scopes(key)
			}
			if tables[k] != 0 && tables[k] != 'i' || values[k] {
				return doc, p.invalid()
			}
			tables[k] = 't'
			st.valueEnd = p.pos
		} else {
			key, ok := p.key()
			if !ok || !p.take('=') {
				return doc, p.invalid()
			}
			st.key = append(append([]string(nil), base...), key...)
			p.space(false)
			st.valueStart = p.pos
			st.value, ok = p.value(0)
			st.valueEnd = p.pos
			k := scopes(st.key)
			if !ok || values[k] || tables[k] != 0 {
				return doc, p.invalid()
			}
			values[k] = true
			for n := len(base) + 1; n < len(st.key); n++ {
				parent := scopes(st.key[:n])
				if tables[parent] == 't' {
					return doc, p.invalid()
				}
				tables[parent] = 'd'
			}
		}
		for n := 1; n < len(st.key); n++ {
			parent := scopes(st.key[:n])
			if values[parent] {
				return doc, p.invalid()
			}
			if st.header && tables[parent] == 0 {
				tables[parent] = 'i'
			}
		}
		p.space(false)
		if !p.endLine() {
			return doc, p.invalid()
		}
		st.end = p.pos
		st.comments = p.comments
		doc.statements = append(doc.statements, st)
	}
	return doc, nil
}

func tomlKey(key []string) string {
	var b strings.Builder
	for _, part := range key {
		b.WriteByte('/')
		b.WriteString(strconv.Quote(part))
	}
	return b.String()
}

func (p *tomlParser) invalid() error {
	return fmt.Errorf("Codex 的 TOML 格式有误（第 %d 行附近）", 1+bytes.Count(p.raw[:p.pos], []byte{'\n'}))
}

func (p *tomlParser) peek() byte {
	if p.pos < len(p.raw) {
		return p.raw[p.pos]
	}
	return 0
}

func (p *tomlParser) take(ch byte) bool {
	if p.pos == len(p.raw) || p.peek() != ch {
		return false
	}
	p.pos++
	return true
}

func (p *tomlParser) comment() {
	p.comments = append(p.comments, p.pos)
	for p.pos < len(p.raw) && p.peek() != '\n' && p.peek() != '\r' {
		p.pos++
	}
}

func (p *tomlParser) endLine() bool {
	if p.peek() == '#' {
		p.comment()
	}
	if p.pos == len(p.raw) {
		return true
	}
	p.take('\r')
	return p.take('\n')
}

func (p *tomlParser) space(multi bool) {
	for {
		switch p.peek() {
		case ' ', '\t':
			p.pos++
		case '\n', '\r':
			if !multi {
				return
			}
			p.pos++
		case '#':
			if !multi {
				return
			}
			p.comment()
		default:
			return
		}
	}
}

func (p *tomlParser) key() ([]string, bool) {
	var key []string
	for {
		p.space(false)
		if p.peek() == '"' || p.peek() == '\'' {
			value, ok := p.string(false)
			if !ok {
				return nil, false
			}
			key = append(key, value)
		} else {
			start := p.pos
			for ch := p.peek(); ch == '_' || ch == '-' || ch >= '0' && ch <= '9' ||
				ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'; ch = p.peek() {
				p.pos++
			}
			if start == p.pos {
				return nil, false
			}
			key = append(key, string(p.raw[start:p.pos]))
		}
		p.space(false)
		if !p.take('.') {
			return key, true
		}
	}
}

func (p *tomlParser) string(allowMulti bool) (string, bool) {
	quote := p.peek()
	p.pos++
	multi := allowMulti && len(p.raw)-p.pos >= 2 && p.raw[p.pos] == quote && p.raw[p.pos+1] == quote
	if multi {
		p.pos += 2
		if bytes.HasPrefix(p.raw[p.pos:], []byte("\r\n")) {
			p.pos += 2
		} else {
			p.take('\n')
		}
	}
	var out strings.Builder
	for p.pos < len(p.raw) {
		ch := p.peek()
		p.pos++
		switch {
		case ch == quote:
			if !multi {
				return out.String(), true
			}
			count := 1
			for p.take(quote) {
				count++
			}
			if count >= 3 && count <= 5 {
				out.WriteString(strings.Repeat(string(quote), count-3))
				return out.String(), true
			}
			if count > 5 {
				return "", false
			}
			out.WriteString(strings.Repeat(string(quote), count))
		case ch == '\\' && quote == '"':
			if !p.escape(&out, multi) {
				return "", false
			}
		case multi && ch == '\r' && p.take('\n'):
			out.WriteByte('\n')
		case ch == '\t' || multi && ch == '\n' || ch >= ' ' && ch != 0x7f:
			out.WriteByte(ch)
		default:
			return "", false
		}
	}
	return "", false
}

func (p *tomlParser) escape(out *strings.Builder, multi bool) bool {
	if p.pos >= len(p.raw) {
		return false
	}
	start := p.pos
	p.space(false)
	if multi && (p.take('\n') || p.take('\r') && p.take('\n')) {
		for strings.ContainsRune(" \t\r\n", rune(p.peek())) {
			p.pos++
		}
		return true
	}
	p.pos = start
	ch := p.peek()
	p.pos++
	switch ch {
	case 'b':
		out.WriteByte('\b')
	case 't':
		out.WriteByte('\t')
	case 'n':
		out.WriteByte('\n')
	case 'f':
		out.WriteByte('\f')
	case 'r':
		out.WriteByte('\r')
	case '"', '\\':
		out.WriteByte(ch)
	case 'u', 'U':
		count := 4
		if ch == 'U' {
			count = 8
		}
		if len(p.raw)-p.pos < count {
			return false
		}
		code, err := strconv.ParseUint(string(p.raw[p.pos:p.pos+count]), 16, 32)
		if err != nil || code > utf8.MaxRune || !utf8.ValidRune(rune(code)) {
			return false
		}
		p.pos += count
		out.WriteRune(rune(code))
	default:
		return false
	}
	return true
}

var tomlNumber = regexp.MustCompile("^(?:0x[0-9a-fA-F](?:_?[0-9a-fA-F])*|0o[0-7](?:_?[0-7])*|0b[01](?:_?[01])*|[+-]?(?:inf|nan|(?:0|[1-9](?:_?[0-9])*)(?:\\.[0-9](?:_?[0-9])*)?(?:[eE][+-]?[0-9](?:_?[0-9])*)?))$")

func (p *tomlParser) value(depth int) (any, bool) {
	if depth > 64 {
		return nil, false
	}
	switch p.peek() {
	case '"', '\'':
		return p.string(true)
	case '[':
		p.pos++
		var list []any
		for {
			p.space(true)
			if p.take(']') {
				return list, true
			}
			item, ok := p.value(depth + 1)
			if !ok {
				return nil, false
			}
			list = append(list, item)
			p.space(true)
			if !p.take(',') {
				return list, p.take(']')
			}
		}
	case '{':
		p.pos++
		p.space(false)
		fields := map[string]any{}
		if p.take('}') {
			return fields, true
		}
		for {
			key, ok := p.key()
			if !ok || !p.take('=') {
				return nil, false
			}
			p.space(false)
			start := p.pos
			value, ok := p.value(depth + 1)
			if !ok || bytes.IndexByte(p.raw[start:p.pos], '\n') >= 0 {
				return nil, false
			}
			path := tomlKey(key)
			for existing := range fields {
				if path == existing || strings.HasPrefix(path, existing+"/") || strings.HasPrefix(existing, path+"/") {
					return nil, false
				}
			}
			fields[path] = value
			p.space(false)
			if !p.take(',') {
				return fields, p.take('}')
			}
		}
	default:
		start := p.pos
		for p.pos < len(p.raw) && !strings.ContainsRune("\t\r\n,#]}", rune(p.peek())) {
			p.pos++
		}
		for p.pos > start && p.raw[p.pos-1] == ' ' {
			p.pos--
		}
		token := string(p.raw[start:p.pos])
		if token == "true" || token == "false" || tomlNumber.MatchString(token) {
			return nil, true
		}
		canonical := strings.NewReplacer("t", "T", "z", "Z", " ", "T").Replace(token)
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02", "15:04:05"} {
			if _, err := time.Parse(layout, canonical); err == nil {
				return nil, true
			}
		}
		return nil, false
	}
}

func tomlQuote(value string) string {
	quoted, _ := json.Marshal(value)
	return string(quoted)
}

func tomlArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = tomlQuote(arg)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func tomlEntry(entry mcpEntry, newline string) string {
	return "command = " + tomlQuote(entry.Command) + newline +
		"args = " + tomlArgs(entry.Args) + newline + "tool_timeout_sec = 900" + newline
}

func (doc tomlDocument) entry() (entry mcpEntry, present bool, err error) {
	for _, st := range doc.statements {
		if !isBanyanTOML(st.key) {
			continue
		}
		present = true
		if len(st.key) != 3 || st.header {
			continue
		}
		switch st.key[2] {
		case "command":
			command, ok := st.value.(string)
			if !ok {
				return entry, present, errors.New("Codex 的 Banyan 命令必须为字符串")
			}
			entry.Command = command
		case "args":
			values, ok := st.value.([]any)
			if !ok {
				return entry, present, errors.New("Codex 的 Banyan 参数必须为字符串列表")
			}
			for _, value := range values {
				if arg, ok := value.(string); ok {
					entry.Args = append(entry.Args, arg)
				} else {
					return entry, present, errors.New("Codex 的 Banyan 参数必须为字符串")
				}
			}
		}
	}
	return
}

func isBanyanTOML(key []string) bool {
	return len(key) >= 2 && key[0] == "mcp_servers" && key[1] == "banyan"
}

func (doc tomlDocument) remove() ([]byte, error) {
	var out bytes.Buffer
	cursor := 0
	for _, st := range doc.statements {
		key := st.key
		if len(key) == 1 && key[0] == "mcp_servers" && st.array {
			return nil, errors.New("Codex 的接入表使用了不兼容的写法")
		}
		if len(key) == 1 && key[0] == "mcp_servers" && !st.header {
			if fields, ok := st.value.(map[string]any); ok {
				banyan := tomlKey([]string{"banyan"})
				for field := range fields {
					if field == banyan || strings.HasPrefix(field, banyan+"/") {
						return nil, errors.New("请先将 Codex 的内联 Banyan 接入条目移到独立表")
					}
				}
			} else {
				return nil, errors.New("Codex 的接入表使用了不兼容的写法")
			}
		}
		if !isBanyanTOML(key) {
			continue
		}
		if len(key) == 2 && (st.array || !st.header) {
			return nil, errors.New("Codex 的 Banyan 接入条目必须使用独立表")
		}
		out.Write(doc.raw[cursor:st.start])
		for _, start := range st.comments {
			lineStart := st.start + bytes.LastIndexByte(doc.raw[st.start:start], '\n') + 1
			if prefix := doc.raw[lineStart:start]; len(bytes.Trim(prefix, " \t")) == 0 {
				out.Write(prefix)
			}
			end := st.end
			if newline := bytes.IndexByte(doc.raw[start:end], '\n'); newline != -1 {
				end = start + newline + 1
			}
			out.Write(doc.raw[start:end])
		}
		cursor = st.end
	}
	if cursor == 0 {
		return doc.raw, nil
	}
	out.Write(doc.raw[cursor:])
	return out.Bytes(), nil
}

func (doc tomlDocument) merge(entry mcpEntry) ([]byte, error) {
	newline := "\n"
	if bytes.Contains(doc.raw, []byte("\r\n")) {
		newline = "\r\n"
	}
	values := map[string]string{"command": tomlQuote(entry.Command), "args": tomlArgs(entry.Args), "tool_timeout_sec": "900"}
	envRequired := false
	managedEnv := func(key []string) bool {
		return len(key) == 4 && key[2] == "env" && (key[3] == "BANYAN_TOKEN" || key[3] == "BANYAN_HUB_URL" || key[3] == "BANYAN_TLS_CA")
	}
	for _, st := range doc.statements {
		if isBanyanTOML(st.key) && len(st.key) > 3 && st.key[2] == "env" && !managedEnv(st.key) {
			envRequired = true
		}
	}
	var out bytes.Buffer
	cursor, insert := 0, -1
	for _, st := range doc.statements {
		key := st.key
		if key[0] == "mcp_servers" && (len(key) == 1 && (!st.header || st.array) ||
			isBanyanTOML(key) && len(key) == 2 && (st.array || !st.header)) {
			return nil, errors.New("Codex 的接入表使用了不兼容的写法")
		}
		if !isBanyanTOML(key) {
			continue
		}
		switch {
		case st.header && len(key) == 2:
			insert = st.end
		case st.header && len(key) == 3 && key[2] == "env" && !envRequired,
			!st.header && managedEnv(key):
			out.Write(doc.raw[cursor:st.start])
			tail := bytes.TrimLeft(doc.raw[st.valueEnd:st.end], " \t")
			if bytes.HasPrefix(tail, []byte("#")) {
				out.Write(tail)
			}
			cursor = st.end
		case !st.header && len(key) == 3:
			if key[2] == "env" {
				if fields, ok := st.value.(map[string]any); ok {
					for _, name := range []string{"BANYAN_TOKEN", "BANYAN_HUB_URL", "BANYAN_TLS_CA"} {
						if _, exists := fields[tomlKey([]string{name})]; exists {
							return nil, errors.New("请先从内联 env 中移除旧的 Banyan 连接凭据")
						}
					}
				}
			}
			if value, ok := values[key[2]]; ok {
				out.Write(doc.raw[cursor:st.valueStart])
				out.WriteString(value)
				cursor = st.valueEnd
				delete(values, key[2])
			}
		}
	}
	if insert == -1 {
		if len(values) != 3 {
			return nil, errors.New("Codex 的 Banyan 接入条目必须使用独立表")
		}
		out.Write(doc.raw[cursor:])
		if out.Len() > 0 && !bytes.HasSuffix(out.Bytes(), []byte("\n")) {
			out.WriteString(newline)
		}
		if out.Len() > 0 {
			out.WriteString(newline)
		}
		out.WriteString("[mcp_servers.banyan]" + newline + tomlEntry(entry, newline))
		return out.Bytes(), nil
	}
	// Every splice is after the table header except legacy env tables, which
	// may appear first. Insert missing assignments at the retained header.
	out.Write(doc.raw[cursor:])
	merged := out.Bytes()
	if len(values) == 0 {
		return merged, nil
	}
	parsed, err := parseTOML(merged)
	if err != nil {
		return nil, err
	}
	for _, st := range parsed.statements {
		if st.header && len(st.key) == 2 && isBanyanTOML(st.key) {
			insert = st.end
			break
		}
	}
	var result bytes.Buffer
	result.Write(merged[:insert])
	if !bytes.HasSuffix(result.Bytes(), []byte("\n")) {
		result.WriteString(newline)
	}
	for _, key := range []string{"command", "args", "tool_timeout_sec"} {
		if value, ok := values[key]; ok {
			result.WriteString(key + " = " + value + newline)
		}
	}
	result.Write(merged[insert:])
	return result.Bytes(), nil
}
