package configimport

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

const (
	maxContent        = 1 << 20
	maxEntries        = 256
	maxDepth          = 24
	maxNodes          = 32768
	maxTOMLStatements = 8192
	maxTOMLNodes      = 16384
)

type object = map[string]any

type problem struct {
	code string
	line int
}

func (p problem) Error() string { return p.code }

func guessFormat(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		if strings.HasPrefix(l, "{") {
			after := strings.TrimSpace(l[1:])
			if after == "" || strings.HasPrefix(after, "\"") || strings.HasPrefix(after, "}") {
				return "json"
			}
			return "yaml"
		}
		if l == "[common]" || strings.HasPrefix(l, "[common] ") || strings.HasPrefix(l, "[common]\t") {
			return "ini"
		}
		if strings.HasPrefix(l, "[") {
			return "toml"
		}
		colon, equal := strings.IndexByte(l, ':'), strings.IndexByte(l, '=')
		if equal >= 0 && (colon < 0 || equal < colon) {
			return "toml"
		}
		return "yaml"
	}
	return ""
}

func parse(s, format, kind string) (object, map[string]int, error) {
	s = strings.TrimPrefix(s, "\ufeff")
	if len(s) == 0 || !utf8.ValidString(s) {
		return nil, nil, problem{"invalid_syntax", 0}
	}
	// Template actions are rejected before dispatch; no render or interpolation is used.
	if i := strings.Index(s, "{{"); i >= 0 {
		return nil, nil, problem{"template_unsupported", 1 + strings.Count(s[:i], "\n")}
	}
	lines := make(map[string]int)
	var root any
	var err error
	switch format {
	case "json":
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		budget := maxNodes
		root, err = jsonTree(d, 1, &budget)
		if err == nil {
			if _, e := d.Token(); e != io.EOF {
				err = problem{"invalid_syntax", 0}
			}
		}
		if err != nil {
			var p problem
			if errors.As(err, &p) && p.code != "invalid_syntax" {
				return nil, nil, p
			}
			offset := d.InputOffset()
			var se *json.SyntaxError
			if errors.As(err, &se) && se.Offset > 0 {
				offset = se.Offset - 1
			}
			return nil, nil, problem{"invalid_syntax", 1 + strings.Count(s[:min(offset, int64(len(s)))], "\n")}
		}
	case "toml":
		if err = scanTOML(s); err != nil {
			return nil, nil, err
		}
		m := object{}
		if err = toml.Unmarshal([]byte(s), &m); err != nil {
			var de *toml.DecodeError
			line := 0
			if errors.As(err, &de) {
				line, _ = de.Position()
			}
			return nil, nil, problem{"invalid_syntax", line}
		}
		budget := maxTOMLNodes
		if !bounded(m, 1, &budget) {
			return nil, nil, problem{"toml_structure_limit", 0}
		}
		root = m
	case "yaml":
		d := yaml.NewDecoder(strings.NewReader(s))
		var doc, extra yaml.Node
		if err := d.Decode(&doc); err != nil || len(doc.Content) != 1 {
			return nil, nil, problem{"invalid_syntax", yamlErrorLine(err)}
		}
		if err := d.Decode(&extra); err != io.EOF {
			return nil, nil, problem{"invalid_syntax", yamlErrorLine(err)}
		}
		budget := maxNodes
		root, err = yamlTree(doc.Content[0], "", lines, 1, &budget)
	case "ini":
		return parseINI(s, kind)
	default:
		return nil, nil, problem{"invalid_format", 0}
	}
	if err != nil {
		return nil, nil, err
	}
	m, ok := root.(object)
	if !ok || len(m) == 0 {
		return nil, nil, problem{"invalid_syntax", 0}
	}
	if err := normalizeV1(m, "", "", lines); err != nil {
		return nil, nil, err
	}
	return m, lines, nil
}

func yamlErrorLine(err error) int {
	if err == nil {
		return 0
	}
	_, rest, ok := strings.Cut(err.Error(), "yaml: line ")
	if !ok {
		return 0
	}
	n := 0
	for i := 0; i < len(rest) && i < 8 && rest[i] >= '0' && rest[i] <= '9'; i++ {
		n = n*10 + int(rest[i]-'0')
	}
	return n
}

func jsonTree(d *json.Decoder, depth int, budget *int) (any, error) {
	*budget--
	if depth > maxDepth || *budget < 0 {
		return nil, problem{"complexity_limit", 0}
	}
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('{'):
		m := object{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, problem{"invalid_syntax", 0}
			}
			if _, exists := m[key]; exists {
				return nil, problem{"duplicate_field", 0}
			}
			m[key], err = jsonTree(d, depth+1, budget)
			if err != nil {
				return nil, err
			}
		}
		end, err := d.Token()
		if err != nil {
			return nil, err
		}
		if end != json.Delim('}') {
			return nil, problem{"invalid_syntax", 0}
		}
		return m, nil
	case json.Delim('['):
		a := []any{}
		for d.More() {
			x, err := jsonTree(d, depth+1, budget)
			if err != nil {
				return nil, err
			}
			a = append(a, x)
		}
		end, err := d.Token()
		if err != nil {
			return nil, err
		}
		if end != json.Delim(']') {
			return nil, problem{"invalid_syntax", 0}
		}
		return a, nil
	default:
		return t, nil
	}
}

func yamlTree(n *yaml.Node, path string, lines map[string]int, depth int, budget *int) (any, error) {
	*budget--
	if depth > maxDepth || *budget < 0 {
		return nil, problem{"complexity_limit", n.Line}
	}
	if n.Anchor != "" || n.Kind == yaml.AliasNode {
		return nil, problem{"yaml_alias_unsupported", n.Line}
	}
	switch n.Kind {
	case yaml.MappingNode:
		if n.ShortTag() != "!!map" {
			return nil, problem{"invalid_syntax", n.Line}
		}
		m := object{}
		for i := 0; i < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" || k.Anchor != "" || k.Value == "<<" {
				return nil, problem{"invalid_syntax", k.Line}
			}
			if _, ok := m[k.Value]; ok {
				return nil, problem{"duplicate_field", k.Line}
			}
			key := joinPath(path, safeKey(k.Value))
			lines[key] = k.Line
			x, err := yamlTree(v, key, lines, depth+1, budget)
			if err != nil {
				return nil, err
			}
			m[k.Value] = x
		}
		return m, nil
	case yaml.SequenceNode:
		if n.ShortTag() != "!!seq" {
			return nil, problem{"invalid_syntax", n.Line}
		}
		a := make([]any, 0, len(n.Content))
		for i, v := range n.Content {
			key := entryPath(path, i)
			lines[key] = v.Line
			x, err := yamlTree(v, key, lines, depth+1, budget)
			if err != nil {
				return nil, err
			}
			a = append(a, x)
		}
		return a, nil
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!str":
			return n.Value, nil
		case "!!bool", "!!int", "!!float", "!!null":
			var x any
			if n.Decode(&x) != nil {
				return nil, problem{"invalid_syntax", n.Line}
			}
			return x, nil
		default:
			// Unsupported scalar tags are never decoded or exposed.
			return struct{}{}, nil
		}
	default:
		return nil, problem{"invalid_syntax", n.Line}
	}
}

// scanTOML bounds the work passed to the decoder, whose duplicate-key checks
// can be quadratic. Valid TOML has one unquoted equals sign per key (including
// inline-table keys), and each table or array-table header starts a logical
// line outside values. Quoted keys, strings, and comments are opaque.
func scanTOML(b string) error {
	depth, dots, line, statements, dottedParts := 0, 0, 1, 0, 0
	first := true
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case ' ', '\t', '\r':
			continue
		case '\n':
			first = true
			line++
			dots = 0
			continue
		case '#':
			end := strings.IndexByte(b[i:], '\n')
			if end < 0 {
				return nil
			}
			i += end - 1
		case '"', '\x27':
			quote := b[i]
			triple := i+2 < len(b) && b[i+1] == quote && b[i+2] == quote
			if triple {
				i += 2
			}
			for i++; i < len(b); i++ {
				if b[i] == '\n' {
					line++
				}
				if quote == '"' && b[i] == '\\' {
					if i+1 < len(b) && b[i+1] == '\n' {
						line++
					}
					i++
					continue
				}
				if b[i] != quote {
					continue
				}
				if !triple {
					break
				}
				if i+2 < len(b) && b[i+1] == quote && b[i+2] == quote {
					i += 2
					for n := 0; n < 2 && i+1 < len(b) && b[i+1] == quote; n++ {
						i++
					}
					break
				}
			}
		case '[', '{':
			if b[i] == '[' && depth == 0 && first {
				statements++
			}
			depth++
			if depth > maxDepth {
				return problem{"complexity_limit", line}
			}
		case ']', '}':
			depth = max(0, depth-1)
		case '.':
			dots++
			dottedParts++
			if dots >= maxDepth {
				return problem{"complexity_limit", line}
			}
		case ',', '=':
			if b[i] == '=' {
				statements++
			}
			dots = 0
		}
		if statements > maxTOMLStatements || dottedParts > maxTOMLNodes {
			return problem{"toml_structure_limit", line}
		}
		first = false
	}
	return nil
}

func bounded(v any, depth int, budget *int) bool {
	*budget--
	if depth > maxDepth || *budget < 0 {
		return false
	}
	switch x := v.(type) {
	case object:
		for _, y := range x {
			if !bounded(y, depth+1, budget) {
				return false
			}
		}
	case []any:
		for _, y := range x {
			if !bounded(y, depth+1, budget) {
				return false
			}
		}
	}
	return true
}
