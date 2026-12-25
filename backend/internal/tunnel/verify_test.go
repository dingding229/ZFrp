package tunnel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/frpc"
)

// The release asset digest comes from fatedier/frp's v0.72.1 GitHub release.
// Keep this verification pinned: do not use a locally installed frpc.
const officialArchive = "frp_0.72.1_linux_amd64.tar.gz"
const officialSHA256 = "2cd1ea94ad059d457d52a74a5346fa7807ed196187405e834f5547df20ee4394"

func officialFrpc(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("run deploy/test/remote.sh backend to execute the official Linux verifier")
	}
	if runtime.GOARCH != "amd64" {
		t.Fatalf("the pinned official verifier needs Linux amd64, got %s", runtime.GOARCH)
	}
	client := &http.Client{Timeout: 45 * time.Second}
	var archive []byte
	var last error
	urls := []string{"https://github.com/fatedier/frp/releases/download/v0.72.1/" + officialArchive, "https://api.github.com/repos/fatedier/frp/releases/assets/866174640"}
	for _, url := range urls {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/octet-stream")
		res, err := client.Do(req)
		if err != nil {
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
		_ = res.Body.Close()
		if err != nil || res.StatusCode != 200 {
			last = fmt.Errorf("%s: %v", res.Status, err)
			continue
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != officialSHA256 {
			last = fmt.Errorf("%s: SHA-256 does not match the pinned archive", url)
			continue
		}
		archive = b
		break
	}
	if len(archive) == 0 {
		t.Fatalf("official frp v0.72.1 download could not be verified: %v", last)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		if h.Name != "frp_0.72.1_linux_amd64/frpc" || h.Typeflag != tar.TypeReg {
			continue
		}
		bin, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "frpc")
		if err := os.WriteFile(p, bin, 0700); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), p, "--version").CombinedOutput()
		if err != nil || string(bytes.TrimSpace(out)) != "0.72.1" {
			t.Fatalf("unexpected official frpc version: %s (%v)", out, err)
		}
		t.Log("executed SHA-256-pinned official frpc v0.72.1")
		return p
	}
}

func TestOfficialFRPCVerify(t *testing.T) {
	bin := officialFrpc(t)
	for i, typ := range []string{"tcp", "udp", "http", "https", "tcpmux", "stcp", "sudp", "xtcp"} {
		t.Run(typ, func(t *testing.T) {
			f := newFixture(t)
			in := request("a", typ, "不作为 frp 代理名", nil)
			if isPort(typ) {
				in.RemotePort = ptr(9500 + i)
			}
			in.Options.UseEncryption = true
			in.Options.UseCompression = true
			in.Options.BandwidthLimit = "1MB"
			if typ == "http" {
				in.Options.Locations = []string{"/example"}
				in.Options.HTTPUser = "example"
				in.Options.RouteByHTTPUser = "tenant"
				in.Secrets.RequestHeaders = fieldPatch[map[string]*string]{true, map[string]*string{"X-Example": ptr("request")}}
				in.Secrets.ResponseHeaders = fieldPatch[map[string]*string]{true, map[string]*string{"X-Test": ptr("response")}}
				in.Options.HealthCheck = &healthCheck{Type: "http", Path: "/health", IntervalSeconds: ptr(5)}
				in.Secrets.HTTPPassword = fieldPatch[string]{true, "example-password"}
			}
			if typ == "https" {
				in.LBGroup = "tls-group"
				in.Secrets.LBGroupKey = fieldPatch[string]{true, "tls-key"}
				in.LocalPort = nil
				in.Options.Plugin = &pluginOptions{Type: "http2http", LocalAddr: "127.0.0.1:9010"}
				in.Secrets.PluginRequestHeaders = fieldPatch[map[string]*string]{true, map[string]*string{"X-Plugin": ptr("example")}}
			}

			if typ == "tcp" {
				in.LocalPort = nil
				in.Options.Plugin = &pluginOptions{Type: "socks5", Username: "example"}
				in.Secrets.PluginPassword = fieldPatch[string]{true, "example-password"}
				in.LBGroup = "example"
				in.Secrets.LBGroupKey = fieldPatch[string]{true, "example-group-key"}
			}
			row := create(t, f, in)
			if isPrivate(typ) {
				v := visitorInput{FrpcID: "b", TunnelID: row.ID, visitorFields: visitorFields{Name: "访问端", Enabled: true, BindPort: 9700 + i}}
				if typ == "xtcp" {
					v.Options = visitorOptions{Protocol: "quic", KeepTunnelOpen: ptr(true), MaxRetriesAnHour: ptr(4), MinRetryInterval: ptr(5)}
				}
				if _, err := f.visitorMutation(f.ctx, "visitor.create", "", &v, nil); err != nil {
					t.Fatal(err)
				}
			}
			for _, client := range []string{"a", "b"} {
				cfg, err := f.ProxiesFor(f.ctx, f.DB, client)
				if err != nil {
					t.Fatal(err)
				}
				if client == "a" && len(cfg.Proxies) != 1 || client == "b" && isPrivate(typ) && len(cfg.Visitors) != 1 {
					t.Fatalf("did not render %s config for client %s", typ, client)
				}
				if len(cfg.Proxies)+len(cfg.Visitors) == 0 {
					continue
				}
				verifyConfig(t, bin, cfg)

			}
		})
	}
	for _, plugin := range []pluginOptions{
		{Type: "http_proxy", Username: "example"},
		{Type: "static_file", LocalPath: "/example", StripPrefix: "/assets"},
		{Type: "unix_domain_socket", UnixPath: "/example.sock"},
		{Type: "http2https", LocalAddr: "127.0.0.1:9443"},
		{Type: "https2http", LocalAddr: "127.0.0.1:9080"},
		{Type: "https2https", LocalAddr: "127.0.0.1:9443"},
		{Type: "tls2raw", LocalAddr: "127.0.0.1:9080"},
	} {
		t.Run("plugin_"+plugin.Type, func(t *testing.T) {
			f := newFixture(t)
			in := request("a", "tcp", "插件", nil)
			in.LocalPort = nil
			in.Options.Plugin = &plugin
			if plugin.Username != "" {
				in.Secrets.PluginPassword = set("example-password")
			}
			if headerPlugin(plugin.Type) {
				in.Secrets.PluginRequestHeaders = set(map[string]*string{"X-Test": ptr("plugin-value")})
			}
			create(t, f, in)
			cfg, err := f.ProxiesFor(f.ctx, f.DB, "a")
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Proxies) != 1 {
				t.Fatal("missing plugin proxy")
			}
			verifyConfig(t, bin, cfg)
		})
	}
}
func verifyConfig(t *testing.T, bin string, cfg frpc.Proxies) {
	t.Helper()
	b, err := json.Marshal(object{"serverAddr": "frps.example.test", "serverPort": 7000, "proxies": cfg.Proxies, "visitors": cfg.Visitors})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "frpc.json")
	if err := os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), bin, "verify", "-c", file).CombinedOutput()
	if err != nil {
		t.Fatalf("official verify: %v\n%s", err, out)
	}
}
