package instance

import (
	"strings"
	"testing"
)

func TestMaskConfigKeepsHeaderNamesOnly(t *testing.T) {
	out, err := maskConfig(`{"proxies":[{"name":"web","httpUser":"u","httpPassword":"hush1","loadBalancer":{"group":"g","groupKey":"hush2"},
		"requestHeaders":{"set":{"X-Auth":"hush3"}},"responseHeaders":{"set":{"X-Out":"hush4"}},
		"plugin":{"type":"http2https","requestHeaders":{"set":{"Authorization":"hush5"}}}}],
		"visitors":[{"name":"v","secretKey":"hush6"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "hush") {
		t.Errorf("泄露敏感值: %s", out)
	}
	for _, name := range []string{"X-Auth", "X-Out", "Authorization", "web", `"group": "g"`, "http2https"} {
		if !strings.Contains(out, name) {
			t.Errorf("不应隐藏 %s: %s", name, out)
		}
	}
}
