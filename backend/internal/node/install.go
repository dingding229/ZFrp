package node

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

//go:embed install.sh
var installScript []byte

func (m *Module) handleInstallScript(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(installScript))
	return nil
}

// panelURL 返回 agent 应使用的面板地址：优先用设置中的地址，否则用管理员当前访问的地址。
func (m *Module) panelURL(r *http.Request) (string, error) {
	s, err := m.Settings.Get(r.Context())
	if e := apierr.From(err); err != nil && e.Status != http.StatusNotImplemented {
		return "", err
	}
	if s.PublicURL != "" {
		return strings.TrimRight(s.PublicURL, "/"), nil
	}
	// 浏览器的 POST 带有 Origin，其中的协议比猜测反向代理的转发头可靠。跨站请求已被中间件拒绝。
	if u, err := url.Parse(r.Header.Get("Origin")); err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") {
		return u.Scheme + "://" + u.Host, nil
	}
	if r.TLS != nil {
		return "https://" + r.Host, nil
	}
	return "http://" + r.Host, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// installCommand 不含注册码：命令行参数会出现在进程列表与命令历史中，由脚本在终端里提示输入。
func installCommand(panel string, allowInsecure bool) string {
	url := shellQuote(panel + "/api/v1/agent/install.sh")
	switch {
	case !isPlain(panel):
		// 限制跳转后的协议，避免以 root 执行的脚本改走明文传输。
		return "script=$(curl --connect-timeout 10 --max-time 120 --proto '=https' --proto-redir '=https' -fsSL " + url + ") && printf '%s\\n' \"$script\" | sudo sh -s -- --enroll --panel " + shellQuote(panel)
	case allowInsecure:
		return "script=$(curl --connect-timeout 10 --max-time 120 --proto '=http' -fsS " + url + ") && printf '%s\\n' \"$script\" | sudo sh -s -- --enroll --panel " + shellQuote(panel) + " --allow-insecure"
	default:
		return "# 面板地址使用 http://，安装程序与凭证会明文传输。请为面板配置 HTTPS，或确认网络可信后选择允许明文连接"
	}
}

func isPlain(panel string) bool { return !strings.HasPrefix(panel, "https://") }

// yamlQuote 用 JSON 字符串表示 YAML 值，并避免 Compose 把 $ 当作变量。
func yamlQuote(s string) string {
	b, _ := json.Marshal(s) // 字符串总能序列化
	return strings.ReplaceAll(string(b), "$", "$$")
}

var stableComposeVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func composeImage(v string) string {
	if stableComposeVersion.MatchString(v) {
		return "dingding229/zfrp:latest"
	}
	return "zfrp:local"
}

func composeExample(panel, code string, allowInsecure bool) string {
	insecure := ""
	if isPlain(panel) && allowInsecure {
		insecure = "\n      ZFRP_ALLOW_INSECURE: \"true\""
	}
	return `# 保存为 docker-compose.agent.yml，并设为 600，不要提交包含注册码的文件。
# 接入成功后删除 ZFRP_ENROLL_CODE 并重建容器，保留 ./agent-data。
name: zfrp-agent
services:
  agent:
    image: &zfrp-image ` + yamlQuote(composeImage(version.Version)) + `
    depends_on:
      agent-init:
        condition: service_completed_successfully
    command: [agent]
    restart: unless-stopped
    stop_grace_period: 45s
    network_mode: host
    user: "10001:10001"
    read_only: true
    tmpfs: ["/tmp:rw,noexec,nosuid,nodev,mode=1777"]
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    # 只检查已持久化的接入凭证；实时在线状态以面板为准。
    healthcheck:
      test: [CMD, test, -s, /var/lib/zfrp-agent/identity.json]
      interval: 30s
      timeout: 5s
      start_period: 30s
      retries: 3
    environment:
      ZFRP_PANEL_URL: ` + yamlQuote(panel) + `
      ZFRP_ENROLL_CODE: ` + yamlQuote(code) + insecure + `
    volumes: ["./agent-data:/var/lib/zfrp-agent"]

  agent-init:
    image: *zfrp-image
    user: "0:0"
    network_mode: none
    read_only: true
    cap_drop: [ALL]
    cap_add: [CHOWN]
    security_opt: ["no-new-privileges:true"]
    entrypoint: ["/bin/sh", "-ec"]
    command:
      - |
        fail() { echo "数据目录初始化失败：$$*" >&2; exit 1; }
        metadata=$$(stat -c '%u:%g:%a' /data)
        case "$$metadata" in
          10001:10001:700) exit 0 ;;
          10001:10001:*) fail "请将目录权限设为 0700；未修改数据。" ;;
        esac
        entries=$$(find /data -mindepth 1 -maxdepth 1 -print -quit) || fail "无法读取目录；未修改数据。"
        [ -z "$$entries" ] || fail "目录非空且属主不是 10001:10001；未修改数据。"
        chown 0:0 /data && chmod 0700 /data && chown 10001:10001 /data
    volumes: ["./agent-data:/data"]
`
}

// binaries 提供各平台的 agent 程序。面板与 agent 是同一个程序，因此总能提供与面板相同平台的版本。
type binaries struct {
	dir string

	mu   sync.Mutex
	sums map[string]checksum
}

type checksum struct {
	size    int64
	modTime time.Time
	sha256  string
}

var (
	agentOS   = []string{"linux", "darwin", "windows", "freebsd"}
	agentArch = []string{"amd64", "arm64", "arm"}
)

// open 只接受固定的平台名，路径不受请求内容影响。
func (b *binaries) open(goos, arch string) (*os.File, error) {
	if !slices.Contains(agentOS, goos) || !slices.Contains(agentArch, arch) {
		return nil, fs.ErrNotExist
	}
	if b.dir != "" {
		f, err := os.Open(filepath.Join(b.dir, "zfrp-"+goos+"-"+arch))
		if !errors.Is(err, fs.ErrNotExist) {
			return f, err
		}
	}
	if goos != runtime.GOOS || arch != runtime.GOARCH {
		return nil, fs.ErrNotExist
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return os.Open(path)
}

func (b *binaries) sum(f *os.File, st fs.FileInfo) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c, ok := b.sums[f.Name()]; ok && c.size == st.Size() && c.modTime.Equal(st.ModTime()) {
		return c.sha256, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if b.sums == nil {
		b.sums = map[string]checksum{}
	}
	c := checksum{st.Size(), st.ModTime(), hex.EncodeToString(h.Sum(nil))}
	b.sums[f.Name()] = c
	return c.sha256, nil
}

func (m *Module) handleDownload(w http.ResponseWriter, r *http.Request) error {
	f, err := m.binaries.open(r.PathValue("os"), r.PathValue("arch"))
	if errors.Is(err, fs.ErrNotExist) {
		return apierr.NotFound("该平台的 agent 程序")
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	sum, err := m.binaries.sum(f, st)
	if err != nil {
		return err
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="zfrp"`)
	h.Set("X-Checksum-Sha256", sum)
	h.Set("X-Agent-Version", version.Version)
	http.ServeContent(w, r, "", st.ModTime(), f)
	return nil
}
