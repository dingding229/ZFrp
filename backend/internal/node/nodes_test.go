package node_test

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"crypto/sha256"
	"encoding/hex"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/settings"
)

type nodeList struct {
	Total int
	Items []struct {
		ID, Name, Remark string
		Online           bool
		Capabilities     []string
	}
}

func TestNodeAPI(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	a, b := newNode(t, p, "Alpha"), newNode(t, p, "beta_1")
	conn := connect(t, p, a)

	for query, want := range map[string]string{
		"":                    "Alpha,beta_1",
		"?online=true":        "Alpha",
		"?online=false":       "beta_1",
		"?role=frps":          "",
		"?role=hybrid":        "Alpha,beta_1",
		"?q=ALPHA":            "Alpha",
		"?q=_":                "beta_1", // 通配符按普通字符处理
		"?q=%25":              "",
		"?page_size=1":        "Alpha",
		"?page_size=1&page=2": "beta_1",
	} {
		var l nodeList
		if s := p.Do("GET", "/nodes"+query, nil, &l); s != 200 {
			t.Fatalf("%s: %d", query, s)
		}
		var names []string
		for _, n := range l.Items {
			names = append(names, n.Name)
			if n.Capabilities == nil {
				t.Error("capabilities 应为数组")
			}
		}
		if got := strings.Join(names, ","); got != want {
			t.Errorf("%s: %q，期望 %q", query, got, want)
		}
	}
	for _, q := range []string{"?online=x", "?role=x", "?page=0"} {
		if s := p.Do("GET", "/nodes"+q, nil, nil); s != 422 {
			t.Errorf("%s: %d", q, s)
		}
	}

	path := "/nodes/" + b.nodeID
	var v struct{ Name, Remark string }
	if s := p.Do("PATCH", path, map[string]any{"remark": "备注"}, &v); s != 200 || v.Name != "beta_1" || v.Remark != "备注" {
		t.Fatalf("%d %+v", s, v)
	}
	for want, in := range map[int]map[string]any{
		409: {"name": "ALPHA"},
		422: {"name": "  "},
		400: {},
	} {
		if s := p.Do("PATCH", path, in, nil); s != want {
			t.Errorf("%v: %d", in, s)
		}
	}
	if s := p.Do("PATCH", path, map[string]any{"name": "BETA_1"}, nil); s != 200 {
		t.Errorf("只改大小写: %d", s)
	}

	if _, err := p.DB.Exec(`INSERT INTO instances (id, node_id, kind, name, desired_version, created_at, updated_at) VALUES ('i', ?, 'frpc', 'x', '1', 0, 0)`, a.nodeID); err != nil {
		t.Fatal(err)
	}
	if s := p.Do("DELETE", "/nodes/"+a.nodeID, nil, nil); s != 409 || !p.Node.Online(a.nodeID) {
		t.Fatalf("仍有实例时应拒绝删除并保持连接: %d", s)
	}
	if _, err := p.DB.Exec(`DELETE FROM instances`); err != nil {
		t.Fatal(err)
	}
	if s := p.Do("DELETE", "/nodes/"+a.nodeID, nil, nil); s != 204 {
		t.Fatal(s)
	}
	conn.closed(protocol.CloseCredentialRevoked)
	if _, s := dial(t, p, "Bearer "+a.String()); s != 401 {
		t.Fatalf("删除后仍可连接: %d", s)
	}
	for _, m := range []string{"GET", "DELETE"} {
		if s := p.Do(m, "/nodes/"+a.nodeID, nil, nil); s != 404 {
			t.Errorf("%s: %d", m, s)
		}
	}
	if list, err := p.Node.List(t.Context()); err != nil || len(list) != 1 || list[0].ID != b.nodeID {
		t.Fatalf("%+v %v", list, err)
	}
}

func TestClip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{{"abc", 3, "abc"}, {"abcd", 3, "abc"}, {"名称", 4, "名"}, {"a\xff", 5, "a"}} {
		if got := node.Clip(tc.in, tc.n); got != tc.want || !utf8.ValidString(got) {
			t.Errorf("%q: %q", tc.in, got)
		}
	}
}

func TestDownload(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	get := func(path string) (*http.Response, []byte) {
		resp, err := http.Get(p.URL + "/api/v1/agent/download/" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	for range 2 { // 第二次使用缓存的校验值
		resp, body := get(runtime.GOOS + "/" + runtime.GOARCH)
		sum := sha256.Sum256(body)
		if resp.StatusCode != 200 || resp.Header.Get("X-Checksum-Sha256") != hex.EncodeToString(sum[:]) {
			t.Fatalf("%d，%d 字节", resp.StatusCode, len(body))
		}
	}
	for _, path := range []string{"plan9/amd64", "windows/arm", "linux/..%2f..%2fetc%2fpasswd"} {
		if resp, _ := get(path); resp.StatusCode != 404 {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
}

func TestInstallCommand(t *testing.T) {
	t.Parallel()
	p := newPanel(t, nil)
	var out struct {
		Code, Compose  string
		InstallCommand string `json:"install_command"`
	}
	create := func(name string) {
		t.Helper()
		if s := p.Do("POST", "/enrollments", map[string]any{"node_name": name, "role": "frpc"}, &out); s != 201 {
			t.Fatal(s)
		}
	}
	create("a")
	if !strings.Contains(out.InstallCommand, "--panel '"+p.URL+"'") || !strings.HasSuffix(out.InstallCommand, "--allow-insecure") || !strings.Contains(out.Compose, "ZFRP_ALLOW_INSECURE") {
		t.Fatal(out.InstallCommand)
	}
	p.Settings.Set(settings.Settings{PublicURL: "https://x.example/a'$b/"})
	create("b")
	if !strings.Contains(out.InstallCommand, `--panel 'https://x.example/a'\''$b' --code '`+out.Code+`'`) || strings.Contains(out.InstallCommand, "insecure") {
		t.Fatal(out.InstallCommand)
	}
	if !strings.Contains(out.Compose, `ZFRP_PANEL_URL: "https://x.example/a'$$b"`) {
		t.Fatal(out.Compose)
	}
}

// 在临时目录中实际运行安装脚本。下载到的是本测试程序，见 TestMain。
func TestInstallScript(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("安装脚本只支持 Linux")
	}
	p := newPanel(t, nil)
	resp, err := http.Get(p.URL + "/api/v1/agent/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	root := t.TempDir()
	run := func(args ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{"-s", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "DESTDIR="+root, "ZFRP_TEST_AS_VERSION=1")
		cmd.Stdin = strings.NewReader(string(script))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for why, args := range map[string][]string{
		"缺少地址":      {"--code", "abc"},
		"明文地址":      {"--panel", p.URL, "--code", "abc"},
		"注册码注入":     {"--panel", p.URL, "--allow-insecure", "--code", "a\nZFRP_X=1"},
		"地址注入":      {"--panel", p.URL + "/$(id)", "--allow-insecure", "--code", "abc"},
		"首次安装没有注册码": {"--panel", p.URL, "--allow-insecure"},
		"未知参数":      {"--nope"},
		"面板上没有该地址":  {"--panel", p.URL + "/none", "--allow-insecure", "--code", "abc"},
	} {
		if out, err := run(args...); err == nil {
			t.Errorf("%s: 应失败\n%s", why, out)
		}
		if _, err := os.Stat(filepath.Join(root, "usr/local/bin/zfrp")); err == nil {
			t.Fatalf("%s: 不应安装程序", why)
		}
	}
	out, err := run("--panel", p.URL+"/", "--code", "abc", "--allow-insecure")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	env, _ := os.ReadFile(filepath.Join(root, "etc/zfrp-agent/agent.env"))
	if string(env) != "ZFRP_PANEL_URL="+p.URL+"\nZFRP_ENROLL_CODE=abc\nZFRP_ALLOW_INSECURE=true\n" {
		t.Fatalf("%s", env)
	}
	if st, _ := os.Stat(filepath.Join(root, "etc/zfrp-agent/agent.env")); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	if out, err := run("--uninstall"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(root, "usr/local/bin/zfrp")); err == nil {
		t.Fatal("卸载后仍有程序")
	}
}

// 安装脚本会执行下载到的程序的 version 子命令；下载到的正是本测试程序。
func TestMain(m *testing.M) {
	if os.Getenv("ZFRP_TEST_AS_VERSION") != "" && len(os.Args) == 2 && os.Args[1] == "version" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}
