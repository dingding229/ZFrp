package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/config"
)

func containerHealth(ctx context.Context) error {
	cmd, err := os.ReadFile("/proc/1/cmdline")
	if err != nil {
		return err
	}
	args := strings.Split(string(cmd), "\x00")
	if len(args) < 2 || filepath.Base(args[0]) != "zfrp" {
		return errors.New("容器的 PID 1 不是 zfrp")
	}
	switch args[1] {
	case "server":
		cfg, err := config.LoadServer(os.Getenv)
		if err != nil {
			return err
		}
		return serverHealth(ctx, cfg.Listen)
	case "agent":
		cfg, err := config.LoadAgent(os.Getenv)
		if err != nil {
			return err
		}
		return agentHealth(cfg.StateDir)
	default:
		return errors.New("容器没有运行面板或设备程序")
	}
}

func serverHealth(ctx context.Context, listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	target := url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/readyz"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	client := http.Client{
		Timeout:   3 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true}, // no HTTP proxy
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/readyz 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func agentHealth(dir string) error {
	f, err := os.Open(filepath.Join(dir, "identity.json"))
	if err != nil {
		return err
	}
	defer f.Close()
	var identity struct {
		NodeID string `json:"node_id"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&identity); err != nil || identity.NodeID == "" || identity.Secret == "" {
		return errors.New("设备尚无已持久化的接入凭证")
	}
	return nil
}
