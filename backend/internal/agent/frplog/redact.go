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
	userInfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/@]+@`)
	beginPEM = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	endPEM   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	// PEM armor consists of clean base64 lines. Mask these even if the opening
	// marker was pruned or is outside the bounded contextual lookback.
	armor        = regexp.MustCompile(`^(?:[A-Za-z0-9+/]{16,}={0,2}|[A-Za-z0-9+/]{2,15}={1,2})$`)
	newlineGuard = regexp.MustCompile(`(?i)\b(?:token in login doesn't match token from configuration)\b`)
	escapedKey   = regexp.MustCompile(`(?i)\\"` + fieldKey + `\\"\s*[:=]`)
	quoteLayer   = regexp.MustCompile(`\\[\\"]`)
	escapes      = regexp.MustCompile(`\\u[0-9a-fA-F]{4}|%[0-9a-fA-F]{2}`)
)

type scrubber struct{ exact *strings.Replacer }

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
	var pairs []string
	for _, v := range slices.Compact(variants) {
		pairs = append(pairs, v, redacted)
	}
	return scrubber{strings.NewReplacer(pairs...)}
}

func normalize(text string) string {
	// Logs sometimes embed a serialized error. Unwrap escaped field delimiters
	// only for that format; preserve escaped quotes inside ordinary JSON values.
	if strings.Contains(text, `{\"`) || strings.Contains(text, `,\"`) || escapedKey.MatchString(text) {
		text = quoteLayer.ReplaceAllStringFunc(text, func(x string) string { return x[1:] })
	}
	for i := 0; i < 2; i++ {
		text = escapes.ReplaceAllStringFunc(text, func(x string) string {
			if x[0] == '%' {
				if v, e := url.PathUnescape(x); e == nil && v[0] >= 32 && v[0] != 127 {
					return v
				}
			} else if v, e := strconv.Unquote(`"` + x + `"`); e == nil {
				if len(v) > 0 && v[0] >= 32 && v[0] != 127 {
					return v
				}
			}
			return x
		})
	}
	return strings.ToValidUTF8(text, "\uFFFD")
}

func textBody(text string) int {
	if m := header.FindStringIndex(text); m != nil {
		return m[1]
	}
	return 0
}

func valueEnd(text string, start int, headerValue bool) int {
	if strings.HasPrefix(text[start:], redacted) {
		return start + len(redacted)
	}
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
	if j := strings.IndexAny(text[start:], " \t,;}]\"'"); j >= 0 {
		return start + j
	}
	return len(text)
}

func replaceFields(text string) (string, bool) {
	pending := false
	var b strings.Builder
	last := 0
	for _, m := range keyValue.FindAllStringSubmatchIndex(text, -1) {
		if m[2] < last {
			continue
		}
		start := m[3]
		key := strings.ToLower(text[m[2]:start])
		pending = start == len(text)
		if pending {
			break
		}
		isHeader := strings.Contains(key, "authorization") || strings.Contains(key, "cookie")
		end := valueEnd(text, start, isHeader)
		if end == start {
			continue
		}
		b.WriteString(text[last:start])
		b.WriteString(redacted)
		last = end
	}
	if last == 0 {
		return text, pending
	}
	b.WriteString(text[last:])
	return b.String(), pending
}

func (s scrubber) redact(text string, forced maskMode) string {
	if forced == maskArmor {
		if i := textBody(text); i > 0 {
			return text[:i] + " " + redacted
		}
		return redacted
	}
	if forced == maskContinuation {
		base := textBody(text)
		start := base + len(text[base:]) - len(strings.TrimLeft(text[base:], " \t"))
		end := len(text)
		if start < end && (text[start] == '"' || text[start] == '\'') {
			end = valueEnd(text, start, false)
		}
		return s.exact.Replace(text[:start]) + redacted + s.redact(text[end:], maskNone)
	}
	// First handle ordinary quoted values without unescaping any characters inside
	// them, then match the normalized representation for encoded field names.
	if !escapedKey.MatchString(text) {
		text, _ = replaceFields(text)
		text = userInfo.ReplaceAllString(text, `${1}`+redacted+"@")
	}
	text = s.exact.Replace(text)
	norm := normalize(text)
	result, _ := replaceFields(norm)

	// Explicit assignments are always redacted; for whitespace-only fields
	// preserve the known frp diagnostic, but redact a following bare value.
	protected := newlineGuard.FindStringIndex(result)
	var b strings.Builder
	last := 0
	for _, m := range bareKey.FindAllStringSubmatchIndex(result, -1) {
		start := m[1]
		if m[0] < last || protected != nil && m[2] >= protected[0] && m[2] < protected[1] || strings.HasPrefix(result[start:], redacted) {
			continue
		}
		if start >= len(result) || strings.ContainsRune(`:=.,;)]}`, rune(result[start])) {
			continue
		}
		lower := strings.ToLower(result[m[2]:m[3]])
		end := valueEnd(result, start, strings.Contains(lower, "authorization") || strings.Contains(lower, "cookie"))
		if end <= start {
			continue
		}
		b.WriteString(result[last:start])
		b.WriteString(redacted)
		last = end
	}
	if last > 0 {
		b.WriteString(result[last:])
		result = b.String()
	}
	result = bearer.ReplaceAllString(result, `${1}${2}`+redacted)
	result = userInfo.ReplaceAllString(result, `${1}`+redacted+"@")
	if result == norm {
		// Keep original escaping in diagnostics unless normalization actually
		// revealed a value that needs to be masked.
		if escaped := s.exact.Replace(norm); escaped != norm {
			return escaped
		}
		return text
	}
	return s.exact.Replace(result)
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
	if !row.long {
		if now := levelTime(raw, &s.level); now != nil {
			stamp = now
			s.sinceLevel = 0
		}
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
		_, next := replaceFields(body)
		if next {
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
