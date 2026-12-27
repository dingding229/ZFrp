package node_test

import (
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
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
	create := func(name string, insecure bool) {
		t.Helper()
		if s := p.Do("POST", "/enrollments", map[string]any{"node_name": name, "role": "frpc", "allow_insecure": insecure}, &out); s != 201 {
			t.Fatal(s)
		}
		if out.Code == "" || strings.Contains(out.InstallCommand, out.Code) || !strings.Contains(out.Compose, `ZFRP_ENROLL_CODE: "`+out.Code+`"`) {
			t.Fatal("注册码只应出现在 Compose 示例，不应出现在 shell 命令")
		}
	}
	create("a", false)
	if !strings.HasPrefix(out.InstallCommand, "#") || strings.Contains(out.InstallCommand, "\n") || strings.Contains(out.Compose, "\n      ZFRP_ALLOW_INSECURE:") {
		t.Fatalf("未允许时不应生成明文命令: %s", out.InstallCommand)
	}
	create("b", true)
	if !strings.Contains(out.InstallCommand, "--panel '"+p.URL+"'") || !strings.HasSuffix(out.InstallCommand, "--allow-insecure") || !strings.Contains(out.Compose, "\n      ZFRP_ALLOW_INSECURE:") {
		t.Fatal(out.InstallCommand)
	}
	p.Settings.Set(settings.Settings{PublicURL: "https://x.example/a'$b/"})
	create("c", true) // HTTPS 地址不受影响
	if !strings.HasSuffix(out.InstallCommand, `--enroll --panel 'https://x.example/a'\''$b'`) || strings.Contains(out.InstallCommand+out.Compose, "nsecure") || strings.Contains(out.Compose, "\n      ZFRP_ALLOW_INSECURE:") {
		t.Fatal(out.InstallCommand)
	}
	if !strings.Contains(out.Compose, `ZFRP_PANEL_URL: "https://x.example/a'$$b"`) || strings.Contains(out.Compose, "${") {
		t.Fatal(out.Compose)
	}
}

// 实际执行安装命令中的下载部分：HTTPS 面板跳转到明文地址时必须失败，且不输出任何内容。
func TestInstallCommandRefusesDowngrade(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Fatal("缺少 curl：测试环境必须安装此依赖")
	}
	p := newPanel(t, nil)
	var mode atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			http.Redirect(w, r, p.URL+r.URL.Path, http.StatusFound)
			return
		case 2:
			w.Header().Set("Content-Length", "1000")
		}
		io.WriteString(w, "script")
	}))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	p.Settings.Set(settings.Settings{PublicURL: srv.URL})
	var out struct {
		InstallCommand string `json:"install_command"`
	}
	p.Do("POST", "/enrollments", map[string]any{"node_name": "a", "role": "frpc"}, &out)
	assignment, _, _ := strings.Cut(out.InstallCommand, " && ")
	download := strings.TrimSuffix(strings.TrimPrefix(assignment, "script=$("), ")")
	run := func() (string, error) {
		cmd := exec.Command("sh", "-c", download)
		cmd.Env = append(os.Environ(), "CURL_CA_BUNDLE="+ca)
		out, err := cmd.Output()
		return string(out), err
	}
	if got, err := run(); err != nil || got != "script" {
		t.Fatalf("对照：直接下载应成功: %q %v", got, err)
	}
	mode.Store(1)
	if got, err := run(); err == nil || got != "" {
		t.Fatalf("跟随了降级跳转: %q", got)
	}
	tools := t.TempDir()
	if err := os.WriteFile(filepath.Join(tools, "sudo"), []byte("#!/bin/sh\necho executed\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	full := func() ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", out.InstallCommand)
		cmd.Env = append(os.Environ(), "CURL_CA_BUNDLE="+ca, "PATH="+tools+":"+os.Getenv("PATH"))
		return cmd.Output()
	}
	mode.Store(0)
	if got, err := full(); err != nil || string(got) != "executed\n" {
		t.Fatalf("对照：应调用安装命令: %q %v", got, err)
	}
	mode.Store(2)
	if got, err := full(); err == nil || len(got) != 0 {
		t.Fatalf("执行了中断的安装脚本: %q %v", got, err)
	}
}

// noRedirectWget 判断 wget 能否禁止跳转；BusyBox 的不能，安装脚本不会使用它。
func noRedirectWget(path string) bool {
	help, _ := exec.Command(path, "--help").CombinedOutput()
	return strings.Contains(string(help), "--max-redirect")
}

// 下载被跳转、缺少或不符校验值时，各自报告原因，不执行下载的内容，也不改动已安装的程序。
func TestInstallScriptRejectsDownload(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("安装脚本只支持 Linux")
	}
	marker := filepath.Join(t.TempDir(), "executed")
	program := "#!/bin/sh\ntouch " + marker + "\necho zfrp 1.0.0\n"
	old := "#!/bin/sh\necho zfrp 1.0.0\n"
	sum := sha256.Sum256([]byte(program))
	good := hex.EncodeToString(sum[:])
	var mode atomic.Value
	var requests, followed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := mode.Load().(string)
		requests.Add(1)
		if strings.HasPrefix(r.URL.Path, "/other") {
			followed.Add(1)
		}
		switch {
		case m == "redirect" && !strings.HasPrefix(r.URL.Path, "/other"):
			w.Header().Set("X-Checksum-Sha256", good) // 只靠校验值拦不住
			w.Header().Set("Location", "/other"+r.URL.Path)
			w.WriteHeader(http.StatusFound)
		case m == "interrupted":
			w.Header().Set("Content-Length", "10000")
			w.Header().Set("X-Checksum-Sha256", good)
			io.WriteString(w, program[:5])
			return
		case m == "missing":
		case m == "wrong":
			w.Header().Set("X-Checksum-Sha256", strings.Repeat("0", 64))
		default:
			w.Header().Set("X-Checksum-Sha256", good)
		}
		if m == "error" {
			w.WriteHeader(http.StatusNotFound)
		}
		io.WriteString(w, program)
	}))
	defer srv.Close()

	tools := t.TempDir()
	for _, name := range []string{"sh", "id", "uname", "mkdir", "dirname", "mktemp", "rm", "cat", "tr", "awk", "tail", "sha256sum", "chmod", "mv", "touch", "grep"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(tools, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, client := range []string{"curl", "wget"} {
		path, err := exec.LookPath(client)
		if err != nil {
			t.Fatalf("测试环境缺少 %s", client)
		}
		link := filepath.Join(tools, client)
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if client == "wget" {
			if !noRedirectWget(path) {
				// BusyBox 的 wget 总会跟随跳转，因此不能用它下载。
				before := requests.Load()
				cmd := exec.Command(filepath.Join(tools, "sh"), "install.sh", "--panel", srv.URL, "--allow-insecure")
				cmd.Env = []string{"ZFRP_ENROLL_CODE=abc", "DESTDIR=" + t.TempDir(), "PATH=" + tools}
				if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "GNU wget") || requests.Load() != before {
					t.Errorf("应拒绝使用不能禁止跳转的 wget: %v\n%s", err, out)
				}
				t.Log("没有 GNU wget，只检查了拒绝使用")
				continue
			}
		}
		for _, tc := range []struct{ mode, want string }{{"redirect", "跳转"}, {"missing", "没有返回校验值"}, {"wrong", "校验值不符"}, {"error", "下载失败"}, {"interrupted", "下载失败"}, {"good", ""}} {
			root := t.TempDir()
			bin := filepath.Join(root, "usr/local/bin/zfrp")
			if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(bin, []byte(old), 0o755); err != nil {
				t.Fatal(err)
			}
			os.Remove(marker)
			mode.Store(tc.mode)
			cmd := exec.Command(filepath.Join(tools, "sh"), "install.sh", "--panel", srv.URL, "--allow-insecure")
			cmd.Env = []string{"ZFRP_ENROLL_CODE=abc", "DESTDIR=" + root, "PATH=" + tools}
			out, err := cmd.CombinedOutput()
			got, _ := os.ReadFile(bin)
			_, executed := os.Stat(marker)
			if tc.want == "" { // 对照：正常下载会执行并替换
				if err != nil || string(got) != program || executed != nil {
					t.Fatalf("%s 正常安装失败: %v\n%s", client, err, out)
				}
				continue
			}
			if err == nil || !strings.Contains(string(out), tc.want) || string(got) != old || executed == nil {
				t.Errorf("%s/%s: err=%v 旧程序=%q 已执行=%v\n%s", client, tc.mode, err, got, executed == nil, out)
			}
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	if n := followed.Load(); n != 0 {
		t.Errorf("访问了 %d 次跳转后的地址", n)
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
	code := "ZFRP_ENROLL_CODE=abc"
	downloaded := "dev"
	toolPath := os.Getenv("PATH")
	run := func(args ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{"-s", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "DESTDIR="+root, "ZFRP_TEST_AS_VERSION="+downloaded, "PATH="+toolPath, code)
		cmd.Stdin = strings.NewReader(string(script))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for why, args := range map[string][]string{
		"缺少地址":      {},
		"明文地址":      {"--panel", p.URL},
		"注册码注入":     {"--panel", p.URL, "--allow-insecure"},
		"地址注入":      {"--panel", p.URL + "/$(id)", "--allow-insecure"},
		"首次安装没有注册码": {"--panel", p.URL, "--allow-insecure"},
		"未知参数":      {"--nope"},
		"注册码作为参数":   {"--panel", p.URL, "--allow-insecure", "--code", "abc"},
		"面板上没有该地址":  {"--panel", p.URL + "/none", "--allow-insecure"},
	} {
		code = map[string]string{"注册码注入": "ZFRP_ENROLL_CODE=a\nZFRP_X=1", "首次安装没有注册码": "ZFRP_ENROLL_CODE="}[why]
		if code == "" {
			code = "ZFRP_ENROLL_CODE=abc"
		}
		if out, err := run(args...); err == nil {
			t.Errorf("%s: 应失败\n%s", why, out)
		}
		if _, err := os.Stat(filepath.Join(root, "usr/local/bin/zfrp")); err == nil {
			t.Fatalf("%s: 不应安装程序", why)
		}
	}
	if _, err := exec.LookPath("curl"); err != nil && !noRedirectWget("wget") {
		t.Fatal("测试环境缺少 curl 或 GNU wget")
	}
	tools := t.TempDir()
	if err := os.WriteFile(filepath.Join(tools, "uname"), []byte("#!/bin/sh\ncase $1 in -s) echo Linux;; -m) echo riscv64;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	toolPath = tools + ":" + os.Getenv("PATH")
	if out, err := run("--panel", p.URL, "--allow-insecure"); err == nil || !strings.Contains(out, "不支持的处理器架构 riscv64") {
		t.Fatalf("不支持的架构: %v\n%s", err, out)
	}
	toolPath = os.Getenv("PATH")
	code = "ZFRP_ENROLL_CODE="
	file := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(file, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := run("--panel", p.URL+"/", "--code-file", file, "--allow-insecure")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "非 systemd 安装不会自动清理") || !strings.Contains(out, "agent.env 删除 ZFRP_ENROLL_CODE") {
		t.Fatalf("缺少手动清理注册码的说明：%s", out)
	}
	env, _ := os.ReadFile(filepath.Join(root, "etc/zfrp-agent/agent.env"))
	if string(env) != "ZFRP_PANEL_URL="+p.URL+"\nZFRP_ENROLL_CODE=abc\nZFRP_ALLOW_INSECURE=true\n" {
		t.Fatalf("%s", env)
	}
	if st, _ := os.Stat(filepath.Join(root, "etc/zfrp-agent/agent.env")); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	state := filepath.Join(root, "var/lib/zfrp-agent")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(state, "identity.json")
	credential := []byte(`{"node_id":"saved-test-node"}`)
	if err := os.WriteFile(identity, credential, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--panel", p.URL, "--allow-insecure"}
	bin := filepath.Join(root, "usr/local/bin/zfrp")
	for _, tc := range []struct{ old, downloaded, reason string }{
		{"dev", "v1.9.0", ""}, {"v1.9.0", "1.10.0-rc.2", ""}, {"1.10.0-rc.2", "1.10.0-rc.10", ""},
		{"1.10.0-rc.10", "v1.10.0", ""}, {"1.10.0", "1.10.0+other", ""},
		{"1.10.0", "1.9.0", "拒绝降级"}, {"1.10.0", "1.10.0-rc.99", "拒绝降级"},
		{"1.10.0", "dev", "拒绝降级"}, {"1.10.0", "latest", "无法比较"},
	} {
		old := "#!/bin/sh\necho zfrp " + tc.old + "\n"
		if err := os.WriteFile(bin, []byte(old), 0o755); err != nil {
			t.Fatal(err)
		}
		downloaded = tc.downloaded
		out, err := run(args...)
		if tc.reason != "" {
			if got, _ := os.ReadFile(bin); err == nil || !strings.Contains(out, tc.reason) || string(got) != old {
				t.Fatalf("%+v: %v\n%s", tc, err, out)
			}
		} else if err != nil || !strings.Contains(out, "ZFrp 版本："+tc.downloaded) {
			t.Fatalf("%+v: %v\n%s", tc, err, out)
		}
		if got, _ := os.ReadFile(identity); string(got) != string(credential) {
			t.Fatal("重复安装或升级改动了节点凭证")
		}
	}
	if env, _ := os.ReadFile(filepath.Join(root, "etc/zfrp-agent/agent.env")); strings.Contains(string(env), "ZFRP_ENROLL_CODE") {
		t.Fatal("升级留下了旧注册码")
	}
	if out, err := run("--uninstall"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(bin); !os.IsNotExist(err) {
		t.Fatal("卸载后仍有程序", err)
	}
	if got, _ := os.ReadFile(identity); string(got) != string(credential) {
		t.Fatal("卸载未保留凭证")
	}
	if out, err := run("--uninstall", "--purge"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("--purge 未删除数据", err)
	}

	// 只强制测试副本进入 systemd 分支；真实脚本的 DESTDIR 不允许调用 systemctl。
	original := "systemd=false\nif [ -z \"$root\" ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then systemd=true; fi"
	if !strings.Contains(string(script), original) {
		t.Fatal("找不到需替换的 systemd 探测代码")
	}
	script = []byte(strings.Replace(string(script), original, "systemd=true", 1))
	// 测试根目录的所有者就是运行测试的人，不要求在其他 Linux 测试环境使用 root。
	script = []byte(strings.Replace(string(script), "= 0:0:700 ]", fmt.Sprintf("= %d:%d:700 ]", os.Geteuid(), os.Getegid()), 1))
	const mock = `#!/bin/sh
if [ "$1" = --version ]; then
  if [ -s "$DESTDIR/systemd.version" ]; then version=$(cat "$DESTDIR/systemd.version"); else version=252; fi
  printf 'systemd %s\n' "$version"
  exit 0
fi
printf '%s\n' "$*" >> "$DESTDIR/systemctl.log"
persistent=$DESTDIR/boot-enabled
runtime=$DESTDIR/runtime-enabled
case "$*" in
  'is-active --quiet zfrp-agent.service')
    if [ -f "$DESTDIR/old-inactive" ]; then exit 3; fi ;;
  'is-enabled zfrp-agent.service')
    if [ -f "$persistent" ]; then echo enabled
    elif [ -f "$runtime" ]; then echo enabled-runtime
    else echo disabled; exit 1; fi
    exit 0 ;;
  'enable zfrp-agent.service') touch "$persistent" ;;
  'disable --now zfrp-agent.service'|'--no-reload disable zfrp-agent.service') rm -f "$persistent" ;;
esac
if [ "$1" = show ] && [ -f "$DESTDIR/dynamic-unit" ]; then
  printf 'DynamicUser=yes\nStateDirectory=zfrp-agent\n'
fi
if [ "$1" = start ] && [ -f "$DESTDIR/assert-old" ]; then
  set -e
  state=$DESTDIR/var/lib/zfrp-agent
  if [ -f "$DESTDIR/dynamic-unit" ]; then
    test "$(readlink "$state")" = private/zfrp-agent
  else
    test ! -L "$state"
  fi
  test "$(cat "$state/identity.json")" = old-credential
  test "$(cat "$DESTDIR/etc/systemd/system/zfrp-agent.service")" = old-unit
  test "$(cat "$DESTDIR/etc/zfrp-agent/agent.env")" = ZFRP_PANEL_URL=https://old.example
  test "$("$DESTDIR/usr/local/bin/zfrp" version)" = 'zfrp dev old'
  touch "$DESTDIR/old-started"
fi
if [ "$1" = restart ]; then
  if [ -f "$DESTDIR/install-fault" ]; then
    case "$(cat "$DESTDIR/install-fault")" in
      restart-failure) test -f "$persistent" || exit 90; exit 1 ;;
      restart-interrupt) test -f "$persistent" || exit 90; kill -TERM "$PPID"; exit 0 ;;
    esac
  fi
  state=$DESTDIR/var/lib/zfrp-agent
  mkdir -p "$state"
  code=$(sed -n 's/^ZFRP_ENROLL_CODE=//p' "$DESTDIR/etc/zfrp-agent/agent.env")
  if [ -n "$code" ]; then
    hash=$(printf %s "$code" | sha256sum | awk '{ print $1 }')
    printf '{"code_sha256":"%s"}\n' "$hash" > "$state/identity.json"
  fi
fi
`
	if err := os.WriteFile(filepath.Join(tools, "systemctl"), []byte(mock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(tools, "uname")); err != nil {
		t.Fatal(err)
	}
	toolPath = tools + ":" + os.Getenv("PATH")
	downloaded = "dev"
	if out, err := run("--panel", p.URL, "--code-file", file, "--allow-insecure"); err != nil || !strings.Contains(out, "已接入面板") {
		t.Fatalf("模拟 systemd 注册: %v\n%s", err, out)
	}
	if env, _ := os.ReadFile(filepath.Join(root, "etc/zfrp-agent/agent.env")); strings.Contains(string(env), "ZFRP_ENROLL_CODE") {
		t.Fatal("模拟注册后未清空配置内的注册码")
	}
	if out, err := run("--uninstall", "--purge"); err != nil {
		t.Fatalf("模拟 systemd 卸载: %v\n%s", err, out)
	}
	wantCalls := "daemon-reload\nenable zfrp-agent.service\nrestart zfrp-agent.service\ndisable --now zfrp-agent.service\ndaemon-reload\n"
	if got, _ := os.ReadFile(filepath.Join(root, "systemctl.log")); string(got) != wantCalls {
		t.Fatalf("systemctl 调用不符: %q", got)
	}

	put := func(path, value string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), mode); err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	assertFile := func(path, want string) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", path, got, err)
		}
	}
	unit := filepath.Join(root, "etc/systemd/system/zfrp-agent.service")
	privateState := filepath.Join(root, "var/lib/private/zfrp-agent")
	logFile := filepath.Join(root, "systemctl.log")
	versionFile := filepath.Join(root, "systemd.version")
	mkdir(state)
	mkdir(privateState)
	put(identity, "old-credential", 0o600)
	put(filepath.Join(privateState, "identity.json"), "keep-private", 0o600)
	put(unit, "old-unit", 0o644)
	put(logFile, "", 0o600)
	put(versionFile, "235", 0o600)
	if out, err := run(args...); err == nil || !strings.Contains(out, "状态目录同时存在") {
		t.Fatalf("应在停服前拒绝冲突: %v\n%s", err, out)
	}
	assertFile(logFile, "")
	assertFile(unit, "old-unit")
	assertFile(identity, "old-credential")
	assertFile(filepath.Join(privateState, "identity.json"), "keep-private")
	if err := os.RemoveAll(privateState); err != nil {
		t.Fatal(err)
	}
	put(filepath.Join(tools, "ln"), "#!/bin/sh\nexit 1\n", 0o700)
	if out, err := run(args...); err == nil || !strings.Contains(out, "无法建立状态目录链接") {
		t.Fatalf("应报告链接失败: %v\n%s", err, out)
	}
	const inspectEnabled = "is-enabled zfrp-agent.service\n"
	const inspectActive = "is-active --quiet zfrp-agent.service\n"
	const stop = "stop zfrp-agent.service\n"
	const stopped = inspectEnabled + inspectActive + "show -p DynamicUser -p StateDirectory zfrp-agent.service\n" + stop
	assertFile(logFile, stopped+"start zfrp-agent.service\n")
	assertFile(unit, "old-unit")
	assertFile(identity, "old-credential")
	if _, err := os.Stat(privateState); !os.IsNotExist(err) {
		t.Fatal("迁移失败后应移回目录", err)
	}
	if err := os.Remove(filepath.Join(tools, "ln")); err != nil {
		t.Fatal(err)
	}
	put(logFile, "", 0o600)
	put(versionFile, "234", 0o600)
	if out, err := run(args...); err == nil || !strings.Contains(out, "要求 systemd 235") {
		t.Fatalf("应拒绝不支持的 systemd: %v\n%s", err, out)
	}
	assertFile(logFile, "")
	put(versionFile, "235", 0o600)
	const oldBinary = "#!/bin/sh\necho zfrp dev old\n"
	const oldEnv = "ZFRP_PANEL_URL=https://old.example\n"
	envPath := filepath.Join(root, "etc/zfrp-agent/agent.env")
	assertOld := filepath.Join(root, "assert-old")
	dynamicUnit := filepath.Join(root, "dynamic-unit")
	startedOld := filepath.Join(root, "old-started")
	fault := filepath.Join(root, "install-fault")
	realMV, err := exec.LookPath("mv")
	if err != nil {
		t.Fatal(err)
	}
	mvMock := filepath.Join(tools, "mv")
	put(mvMock, fmt.Sprintf(`#!/bin/sh
set -eu
fault=$(cat "$DESTDIR/install-fault")
case "$fault:$2" in
  binary:*/.zfrp-install.*/zfrp|unit:*/zfrp-agent.service.*) exit 1 ;;
  interrupt:*/zfrp-agent.service.*)
    %q "$@"
    kill -TERM "$PPID"
    exit 0 ;;
esac
exec %q "$@"
`, realMV, realMV), 0o700)
	remove := func(path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	put(assertOld, "", 0o600)
	for _, tc := range []struct {
		fault   string
		dynamic bool
	}{{"binary", false}, {"env", false}, {"unit", true}, {"interrupt", false}} {
		t.Run("v235_"+tc.fault, func(t *testing.T) {
			put(bin, oldBinary, 0o755)
			put(envPath, oldEnv, 0o600)
			put(unit, "old-unit", 0o644)
			put(logFile, "", 0o600)
			put(fault, tc.fault, 0o600)
			if tc.dynamic {
				put(dynamicUnit, "", 0o600)
			}
			if tc.fault == "env" {
				mkdir(envPath + ".new") // actual redirection failure after binary replacement
			}
			if out, err := run(args...); err == nil || strings.Contains(out, "无法自动恢复旧服务") {
				t.Fatalf("应安装失败且回退成功：%v\n%s", err, out)
			}
			assertFile(startedOld, "") // mock verifies old artifacts and access path at start time
			want := stopped
			if tc.fault == "interrupt" {
				want += "daemon-reload\n"
			}
			assertFile(logFile, want+"start zfrp-agent.service\n")
			remove(startedOld)
			if tc.fault == "env" {
				remove(envPath + ".new")
			}
			if tc.dynamic {
				remove(dynamicUnit)
				remove(state)
				if err := os.Rename(privateState, state); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	const restarted = "daemon-reload\nenable zfrp-agent.service\nrestart zfrp-agent.service\n"
	persistent := filepath.Join(root, "boot-enabled")
	volatile := filepath.Join(root, "runtime-enabled")
	inactive := filepath.Join(root, "old-inactive")
	assertMissing := func(t *testing.T, path string) {
		t.Helper()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s should not exist: %v", path, err)
		}
	}
	for _, tc := range []struct {
		name, initialState, fault string
		active                    bool
	}{
		{"disabled_restart_failure", "disabled", "restart-failure", true},
		{"disabled_restart_interrupted", "disabled", "restart-interrupt", false},
		{"enabled_restart_failure", "enabled", "restart-failure", true},
		{"runtime_enabled_restart_failure", "enabled-runtime", "restart-failure", true},
	} {
		t.Run("v235_"+tc.name, func(t *testing.T) {
			put(fault, tc.fault, 0o600)
			put(logFile, "", 0o600)
			if tc.initialState == "enabled" {
				put(persistent, "", 0o600)
			}
			if tc.initialState == "enabled-runtime" {
				put(volatile, "", 0o600)
			}
			if !tc.active {
				put(inactive, "", 0o600)
			}
			if out, err := run(args...); err == nil || strings.Contains(out, "无法自动恢复旧服务") {
				t.Fatalf("应安装失败且回退成功：%v\n%s", err, out)
			}
			prefix := stopped
			if !tc.active {
				prefix = inspectEnabled + inspectActive + stop
			}
			want := prefix + restarted + stop
			if tc.initialState == "enabled" {
				assertFile(persistent, "")
				remove(persistent)
			} else {
				want += "--no-reload disable zfrp-agent.service\n"
				assertMissing(t, persistent)
			}
			if tc.initialState == "enabled-runtime" {
				assertFile(volatile, "")
				remove(volatile)
			}
			want += "daemon-reload\n"
			if tc.active {
				want += "start zfrp-agent.service\n"
				assertFile(startedOld, "")
				remove(startedOld)
			} else {
				assertMissing(t, startedOld)
				remove(inactive)
			}
			assertFile(logFile, want)
			assertFile(unit, "old-unit")
			assertFile(identity, "old-credential")
		})
	}
	remove(fault)
	remove(assertOld)
	remove(mvMock)
	put(logFile, "", 0o600)
	if out, err := run(args...); err != nil {
		t.Fatalf("v235 兼容迁移失败: %v\n%s", err, out)
	}
	assertFile(logFile, stopped+restarted)
	if target, err := os.Readlink(state); err != nil || target != "private/zfrp-agent" {
		t.Fatalf("迁移后链接不正确: %q %v", target, err)
	}
	assertFile(filepath.Join(privateState, "identity.json"), "old-credential")
	assertFile(identity, "old-credential")
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(privateState, state); err != nil {
		t.Fatal(err)
	}
	put(logFile, "", 0o600)
	put(versionFile, "236", 0o600)
	if out, err := run(args...); err != nil {
		t.Fatalf("v236 应交由 systemd 自己迁移: %v\n%s", err, out)
	}
	assertFile(logFile, restarted)
	assertFile(identity, "old-credential")
}

// 安装脚本会执行下载到的程序的 version 子命令；下载到的正是本测试程序。
func TestMain(m *testing.M) {
	if version := os.Getenv("ZFRP_TEST_AS_VERSION"); version != "" && len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println("zfrp", version)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
