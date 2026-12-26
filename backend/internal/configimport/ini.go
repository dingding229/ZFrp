package configimport

import (
	"strconv"
	"strings"
)

// Only literal key=value in named sections. No environment or file access.
func parseINI(s string) (object, map[string]int, error) {
	root := object{}
	lines := make(map[string]int)
	var section object
	seen := map[string]bool{}
	proxies, visitors := []any{}, []any{}
	type item struct {
		name   string
		fields object
		line   int
		lines  map[string]int
	}
	var entries []item
	var sectionLines map[string]int
	var n, keys int
	for raw := range strings.SplitSeq(s, "\n") {
		n++
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, ";") {
			continue
		}
		if strings.HasPrefix(l, "[") {
			k, tail, ok := strings.Cut(l[1:], "]")
			tail = strings.TrimSpace(tail)
			if !ok || k == "" || (tail != "" && !strings.HasPrefix(tail, "#") && !strings.HasPrefix(tail, ";")) {
				return nil, nil, problem{"invalid_syntax", n}
			}
			if seen[k] {
				return nil, nil, problem{"duplicate_field", n}
			}
			seen[k] = true
			section = object{}
			sectionLines = map[string]int{}
			if k == "common" {
				root = section
				sectionLines = lines
			} else {
				if len(entries) >= maxEntries {
					return nil, nil, problem{"entry_limit", n}
				}
				entries = append(entries, item{k, section, n, sectionLines})
			}
			continue
		}
		key, v, ok := strings.Cut(l, "=")
		key = strings.TrimSpace(key)
		if section == nil || !ok || key == "" {
			return nil, nil, problem{"invalid_syntax", n}
		}
		if _, ok := section[key]; ok {
			return nil, nil, problem{"duplicate_field", n}
		}
		keys++
		if keys > maxNodes {
			return nil, nil, problem{"complexity_limit", n}
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\x27') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		section[key] = v
		sectionLines[key] = n
	}
	if !seen["common"] {
		return nil, nil, problem{"invalid_syntax", 0}
	}
	for _, e := range entries {
		group, index := "proxies", len(proxies)
		if e.fields["role"] == "visitor" {
			group, index = "visitors", len(visitors)
			visitors = append(visitors, e.fields)
		} else {
			proxies = append(proxies, e.fields)
		}
		e.fields["name"] = e.name
		key := entryPath(group, index)
		lines[key] = e.line
		for k, n := range e.lines {
			lines[joinPath(key, k)] = n
		}
	}
	if len(proxies) > 0 {
		root["proxies"] = proxies
	}
	if len(visitors) > 0 {
		root["visitors"] = visitors
	}
	return root, lines, nil
}

func entryPath(prefix string, i int) string { return prefix + "[" + strconv.Itoa(i) + "]" }
func joinPath(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}
