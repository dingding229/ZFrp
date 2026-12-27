package node

import (
	"strings"
	"testing"
)

func TestComposeImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ version, image string }{
		{"1.0.0", "dingding229/zfrp:latest"},
		{"2.10.24", "dingding229/zfrp:latest"},
		{"dev", "zfrp:local"},
		{"0.0.0-pr", "zfrp:local"},
		{"1.0.0-rc.1", "zfrp:local"},
		{"1.0.0+local", "zfrp:local"},
		{"1.00.0", "zfrp:local"},
	} {
		if got := composeImage(tc.version); got != tc.image {
			t.Errorf("composeImage(%q) = %q, want %q", tc.version, got, tc.image)
		}
	}
}

func TestComposeQuote(t *testing.T) {
	t.Parallel()
	if got := composeExample("https://panel.example.com", "a\"b:$c\n", false); !strings.Contains(got, `ZFRP_ENROLL_CODE: "a\"b:$$c\n"`) {
		t.Fatal("注册码未安全转义")
	}
}
