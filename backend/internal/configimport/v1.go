package configimport

import (
	"maps"
	"slices"
	"strings"
	"unicode"
)

// Keep the upstream spelling in diagnostics. v1 decodes into tagged Go
// structs and compares field names using Unicode simple folding.
var v1Keys = func() map[string]string {
	m := map[string]string{}
	for _, key := range strings.Fields(`
allowPorts allowUsers bandwidthLimit bandwidthLimitMode bindAddr bindPort customDomains detailedErrorsToClient dialServerTimeout dnsServer enablePrometheus groupKey healthCheck heartbeatInterval heartbeatTimeout hostHeaderRewrite httpPassword httpPlugins httpUser intervalSeconds kcpBindPort keepTunnelOpen loadBalancer localIP localPort maxDays maxFailed maxPoolCount maxPortsPerClient maxRetriesAnHour metricsServer minRetryInterval natHoleStunServer poolCount proxyBindAddr proxyProtocolVersion quicBindPort remotePort requestHeaders responseHeaders routeByHTTPUser secretKey serverAddr serverName serverPort serverUser subDomainHost tcpMux tcpmuxHTTPConnectPort tcpmuxPassthrough timeoutSeconds tokenSource udpPacketSize useCompression useEncryption userConnTimeout vhostHTTPPort vhostHTTPSPort vhostHTTPTimeout webServer
 `) {
		m[foldV1(key)] = key
	}
	return m
}()

func foldV1(key string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, key)
}

// Normalize struct objects only. User-defined map keys (for example inside
// requestHeaders.set and metadatas) are not v1 struct fields.
func normalizeV1(o object, sourcePath, canonicalPath string, lines map[string]int) error {
	seen := make(map[string]struct{}, len(o))
	for _, original := range slices.Sorted(maps.Keys(o)) {
		folded := foldV1(original)
		from := joinPath(sourcePath, safeKey(original))
		if _, exists := seen[folded]; exists {
			return problem{"duplicate_field", lines[from]}
		}
		seen[folded] = struct{}{}
		v := o[original]
		key, known := v1Keys[folded]
		if !known {
			key = original
			// A supported single-word tag is lower case (or listed in v1Keys).
			lower := strings.ToLower(folded)
			if v1LowerKeys[lower] {
				key = lower
			}
		}
		to := joinPath(canonicalPath, safeKey(key))
		if line := lines[from]; line != 0 {
			lines[to] = line
		}
		if key != original || v == nil {
			delete(o, original)
		}
		if v == nil {
			continue
		}
		o[key] = v
		switch key {
		case "auth", "log", "transport", "tls", "healthCheck", "loadBalancer", "requestHeaders", "responseHeaders":
			if child, ok := v.(object); ok {
				if err := normalizeV1(child, from, to, lines); err != nil {
					return err
				}
			}
		case "proxies", "visitors", "allowPorts":
			if entries, ok := v.([]any); ok {
				for i, element := range entries {
					p, q := entryPath(from, i), entryPath(to, i)
					if line := lines[p]; line != 0 {
						lines[q] = line
					}
					if child, ok := element.(object); ok {
						if err := normalizeV1(child, p, q, lines); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

var v1LowerKeys = func() map[string]bool {
	m := map[string]bool{}
	for _, key := range strings.Fields("auth log transport tls proxies visitors type name enabled user start token method level protocol force group path locations subdomain multiplexer plugin single end set") {
		m[key] = true
	}
	return m
}()
