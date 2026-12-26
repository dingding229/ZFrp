package frplog

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const redacted = "[REDACTED]"
const oversized = "[REDACTED: oversized log line]"

var (
	fieldKey = `[a-z0-9_.-]*(?:token|password|passwd|secret|authorization|api[_-]?key|cookie|credential)[a-z0-9_.-]*`
	keyValue = regexp.MustCompile(`(?i)(?:^|[^\w.-])(` + fieldKey + `["']?\s*[:=]\s*)`)
	bareKey  = regexp.MustCompile(`(?i)(?:^|[^\w.-])(` + fieldKey + `)[\t ]+`)
	bearer   = regexp.MustCompile(`(?i)\b(basic|bearer)([\t ]+)\S+`)
	// Greedy up to the authority boundary, so a literal @ inside userinfo does
	// not terminate it early. The final @ and host are not part of the mask.
	userInfo = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://([^\s/?#]+)@`)
	beginPEM = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	endPEM   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	// PEM armor consists of clean base64 lines. Mask these even if the opening
	// marker was pruned or is outside the bounded contextual lookback.
	armor        = regexp.MustCompile(`^(?:[A-Za-z0-9+/]{16,}={0,2}|[A-Za-z0-9+/]{2,15}={1,2})$`)
	newlineGuard = regexp.MustCompile(`(?i)\b(?:token in login doesn't match token from configuration)\b`)
	escapes      = regexp.MustCompile(`\\[\\"]|\\u[0-9a-fA-F]{4}|%[0-9a-fA-F]{2}`)
)

type span struct{ start, end int }

type scrubber struct{ exact []string }

func newScrubber(secrets []string) scrubber {
	var variants []string
	for _, secret := range secrets {
		for _, part := range strings.FieldsFunc(secret, func(r rune) bool { return r == '\n' || r == '\r' }) {
			j, _ := json.Marshal(part)
			q := strconv.Quote(part)
			variants = append(variants, part, string(j[1:len(j)-1]), q[1:len(q)-1], url.QueryEscape(part), url.PathEscape(part))
		}
	}
	slices.SortFunc(variants, func(a, b string) int {
		if n := len(b) - len(a); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	return scrubber{slices.Compact(variants)}
}

// A projection is for matching only. Every byte points back to the span in
// the original line that produced it, including escapes nested inside escapes.
type projection struct {
	text   string
	source []span
}

func (p projection) original(s span) span {
	if p.source == nil {
		return s
	}
	return span{p.source[s.start].start, p.source[s.end-1].end}
}

func (p projection) decode() (projection, bool) {
	if !strings.ContainsAny(p.text, `%\`) {
		return p, false
	}
	var b strings.Builder
	var mapped []span
	last := 0
	copyPlain := func(end int) {
		b.WriteString(p.text[last:end])
		for i := last; i < end; i++ {
			mapped = append(mapped, p.original(span{i, i + 1}))
		}
	}
	for _, m := range escapes.FindAllStringIndex(p.text, -1) {
		x := p.text[m[0]:m[1]]
		var v string
		var err error
		switch {
		case x[0] == '%':
			v, err = url.PathUnescape(x)
		case len(x) == 2:
			v = x[1:]
		default:
			v, err = strconv.Unquote(`"` + x + `"`)
		}
		if err != nil || len(v) == 0 || v[0] < 32 || v[0] == 127 {
			continue
		}
		copyPlain(m[0])
		b.WriteString(v)
		orig := p.original(span{m[0], m[1]})
		for range len(v) {
			mapped = append(mapped, orig)
		}
		last = m[1]
	}
	if last == 0 {
		return p, false
	}
	copyPlain(len(p.text))
	return projection{b.String(), mapped}, true
}

// Twelve passes suffice for repeatedly quoted text of up to maxLine bytes.
// If stacked percent/Unicode coding goes deeper, fail closed for that line.
const escapeLayers = 12

func normalize(text string) string {
	p := projection{text: text}
	for range escapeLayers {
		next, changed := p.decode()
		if !changed {
			break
		}
		p = next
	}
	return p.text
}

func textBody(text string) int {
	if m := header.FindStringIndex(text); m != nil {
		return m[1]
	}
	return 0
}

func valueEnd(text string, start int, headerValue bool) int {
	if start == len(text) {
		return start
	}
	if c := text[start]; c == '"' || c == '\'' {
		for j := start + 1; j < len(text); j++ {
			if text[j] == '\\' {
				j++
				continue
			}
			if text[j] == c {
				return j + 1
			}
		}
		return len(text)
	}
	if headerValue {
		return len(text)
	}
	if j := strings.IndexAny(text[start:], " \t\r\n\v\f"); j >= 0 {
		return start + j
	}
	return len(text)
}

// assignments also identifies an explicit key at EOL for continuation state.
func assignments(text string, add func(span)) bool {
	last := 0
	for _, m := range keyValue.FindAllStringSubmatchIndex(text, -1) {
		if m[2] < last {
			continue
		}
		start := m[3]
		if start == len(text) {
			return true
		}
		key := strings.ToLower(text[m[2]:start])
		end := valueEnd(text, start, strings.Contains(key, "authorization") || strings.Contains(key, "cookie"))
		if end > start {
			if add != nil {
				add(span{start, end})
			}
			last = end
		}
	}
	return false
}

func fieldMasks(text string, add func(span)) {
	var explicit []span
	assignments(text, func(s span) {
		add(s)
		explicit = append(explicit, s)
	})
	protected := newlineGuard.FindStringIndex(text)
	for _, m := range bareKey.FindAllStringSubmatchIndex(text, -1) {
		for len(explicit) > 0 && explicit[0].end <= m[2] {
			explicit = explicit[1:]
		}
		// A field-like word inside an explicit value does not label the
		// following diagnostic text. The explicit interval already covers it.
		if len(explicit) > 0 && explicit[0].start <= m[2] {
			continue
		}
		start := m[1]
		if start >= len(text) || strings.ContainsRune(`:=.,;)]}`, rune(text[start])) || protected != nil && m[2] >= protected[0] && m[2] < protected[1] {
			continue
		}
		key := strings.ToLower(text[m[2]:m[3]])
		if end := valueEnd(text, start, strings.Contains(key, "authorization") || strings.Contains(key, "cookie")); end > start {
			add(span{start, end})
		}
	}
	for _, m := range bearer.FindAllStringSubmatchIndex(text, -1) {
		add(span{m[5], m[1]})
	}
	for _, m := range userInfo.FindAllStringSubmatchIndex(text, -1) {
		add(span{m[2], m[3]})
	}
}

func (s scrubber) redact(text string, forced maskMode) string {
	var spans []span
	p := projection{text: text}
	for layer := 0; ; layer++ {
		add := func(m span) {
			if m.start < m.end {
				spans = append(spans, p.original(m))
			}
		}
		fieldMasks(p.text, add)
		for _, secret := range s.exact {
			for start := 0; start < len(p.text); {
				i := strings.Index(p.text[start:], secret)
				if i < 0 {
					break
				}
				i += start
				add(span{i, i + len(secret)})
				start = i + 1 // include overlapping occurrences
			}
		}
		if forced != maskNone {
			base := textBody(p.text)
			start := base
			if forced == maskContinuation {
				start = base + len(p.text[base:]) - len(strings.TrimLeft(p.text[base:], " \t"))
			}
			end := len(p.text)
			if forced == maskContinuation && start < end && (p.text[start] == '"' || p.text[start] == '\'') {
				end = valueEnd(p.text, start, false)
			}
			add(span{start, end})
		}
		next, changed := p.decode()
		if !changed {
			break
		}
		if layer == escapeLayers {
			return text[:textBody(text)] + redacted
		}
		p = next
	}
	if len(spans) == 0 {
		return text
	}
	slices.SortFunc(spans, func(a, b span) int { return a.start - b.start })
	var result strings.Builder
	last := 0
	for i := 0; i < len(spans); {
		m := spans[i]
		i++
		for i < len(spans) && spans[i].start <= m.end {
			m.end = max(m.end, spans[i].end)
			i++
		}
		result.WriteString(text[last:m.start])
		result.WriteString(redacted)
		last = m.end
	}
	result.WriteString(text[last:])
	return result.String()
}

type maskMode int

const (
	maskNone maskMode = iota
	maskContinuation
	maskArmor
)

type lineState struct {
	level                              string
	sinceLevel, sincePEM, sincePending int64
	pending, pem                       bool
}

func (s *lineState) advance(row rawLine) (text string, stamp *time.Time, level string, forced maskMode) {
	raw := terminalText(trimCR(row.raw))
	text = strings.ToValidUTF8(string(raw), "\uFFFD")
	if s.sinceLevel >= contextBytes {
		s.level = ""
	}
	if s.sincePEM >= contextBytes {
		s.pem = false
	}
	if now := levelTime(raw, &s.level); now != nil {
		stamp = now
		s.sinceLevel = 0
	}
	level = s.level
	body := strings.TrimSpace(normalize(text[textBody(text):]))
	begin, end := beginPEM.MatchString(body), endPEM.MatchString(body)
	if s.sincePending >= contextBytes {
		s.pending = false
	}
	if s.pending {
		forced = maskContinuation
	}
	if s.pem || begin || end || armor.MatchString(body) {
		forced = maskArmor
	}
	s.pending = s.pending && (body == "" || row.long)
	if !row.long {
		if assignments(body, nil) {
			s.pending = true
			s.sincePending = 0
		}
	}
	if begin {
		s.pem = true
		s.sincePEM = 0
	}
	if end {
		s.pem = false
	}
	s.sinceLevel += row.size
	s.sincePEM += row.size
	s.sincePending += row.size
	return
}
func (s *lineState) observe(row rawLine) { s.advance(row) }
func (s *lineState) render(row rawLine, scrub scrubber, id string) protocol.LogLine {
	text, t, lv, forced := s.advance(row)
	if row.long {
		text = oversized
	} else {
		text = scrub.redact(text, forced)
	}
	if len(text) > maxLine {
		text = oversized
	}
	return protocol.LogLine{ID: id, Time: t, Level: lv, Text: text}
}
