package protocol

import (
	"encoding/json"
	"testing"
)

func TestNegotiate(t *testing.T) {
	for _, tc := range []struct {
		min, max, want int
		ok             bool
	}{
		{1, 1, 1, true},
		{1, 9, MaxVersion, true},
		{MaxVersion + 1, MaxVersion + 2, 0, false},
		{0, 0, 0, false},
		{2, 1, 0, false},
	} {
		got, err := Negotiate(tc.min, tc.max)
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("%+v: %d %v", tc, got, err)
		}
	}
}

func TestEnvelopeRoundTrip(t *testing.T) {
	// 含 HTML 字符与花括号的配置必须逐字节保留，否则摘要会不一致。
	in := InstanceApply{InstanceID: "ins_1", Kind: KindFRPC, Revision: 3, Config: `{"a":"<&>{{ }}"}`, AuthToken: "t"}
	in.Digest = ConfigDigest(in.Kind, "0.72.1", in.Config, in.AuthToken)
	e, err := NewEnvelope("cmd_1", TypeInstanceApply, "", in)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseEnvelope(raw)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decode[InstanceApply](parsed)
	if err != nil || out != in || ConfigDigest(out.Kind, "0.72.1", out.Config, out.AuthToken) != in.Digest {
		t.Fatalf("%+v %v", out, err)
	}
	if !parsed.Type.IsCommand() || TypeHello.IsCommand() {
		t.Fatal("命令判断错误")
	}
	if _, err := ParseEnvelope([]byte(`{"type":"hello"}`)); err == nil {
		t.Fatal("缺少 id 应报错")
	}
}

func TestConfigDigestSeparatesFields(t *testing.T) {
	if ConfigDigest(KindFRPS, "1", "ab", "c") == ConfigDigest(KindFRPS, "1", "a", "bc") {
		t.Fatal("字段边界必须影响摘要")
	}
}
