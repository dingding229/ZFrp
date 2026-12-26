package configimport

import (
	"strconv"
	"strings"
)

// Only literal key=value in named sections. No environment or file access.
func parseINI(s, kind string) (object, map[string]int, error) {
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
				if len(entries) >= maxNodes {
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
	server := kind == "frps" || (kind != "frpc" && hasAny(root, "bind_port", "bind_addr", "kcp_bind_port", "quic_bind_port", "vhost_http_port", "vhost_https_port", "subdomain_host"))
	if !server && kind != "frpc" && !hasAny(root, "server_addr", "server_port", "user") && len(entries) > 0 {
		server = true
		for _, e := range entries {
			if !strings.HasPrefix(e.name, "plugin.") {
				server = false
				break
			}
		}
	}
	plugins := object{}
	for _, e := range entries {
		if server && strings.HasPrefix(e.name, "plugin.") {
			if len(plugins) == 0 {
				lines["httpPlugins"] = e.line
			}
			plugins[e.name] = e.fields
			continue
		}
		if len(proxies)+len(visitors) >= maxEntries {
			return nil, nil, problem{"entry_limit", e.line}
		}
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
	if len(plugins) > 0 {
		root["httpPlugins"] = plugins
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

// frp v0.72.1 uses gopkg.in/ini.v1 v1.67.3. Match Key.Bool's accepted
// spellings without calling Key.String, which would interpolate values.
func legacyBool(str string) (bool, bool) {
	switch str {
	case "1", "t", "T", "true", "TRUE", "True", "YES", "yes", "Yes", "y", "ON", "on", "On":
		return true, true
	case "0", "f", "F", "false", "FALSE", "False", "NO", "no", "No", "n", "OFF", "off", "Off":
		return false, true
	default:
		return false, false
	}
}
