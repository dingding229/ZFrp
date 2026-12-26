package app

import (
	"bufio"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/config"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
)

type collector map[string]httpapi.Access

func (c collector) Handle(pattern string, access httpapi.Access, _ httpapi.HandlerFunc, _ ...httpapi.Option) {
	c[pattern] = access
}

var (
	pathLine   = regexp.MustCompile(`^  (/\S*):\s*$`)
	methodLine = regexp.MustCompile(`^    (get|post|put|patch|delete):\s*$`)
	accessLine = regexp.MustCompile(`^      x-access: (public|admin|agent)\s*$`)
)

// 接口约定与实际路由（含鉴权方式）必须一一对应。
func TestRoutesMatchOpenAPI(t *testing.T) {
	f, err := os.Open("../../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	levels := map[string]httpapi.Access{"public": httpapi.Public, "admin": httpapi.Admin, "agent": httpapi.Agent}
	spec := collector{}
	inPaths, path, op := false, "", ""
	for sc := bufio.NewScanner(f); sc.Scan(); {
		line := sc.Text()
		if line != "" && line[0] != ' ' && line[0] != '#' {
			inPaths = line == "paths:"
		}
		if !inPaths {
			continue
		}
		if m := pathLine.FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if m := methodLine.FindStringSubmatch(line); m != nil {
			op = strings.ToUpper(m[1]) + " " + path
			spec[op] = 0
		} else if m := accessLine.FindStringSubmatch(line); m != nil {
			spec[op] = levels[m[1]]
		}
	}

	got := collector{}
	hooks, err := restoreHooks()
	if err != nil {
		t.Fatal(err)
	}
	_, _, modules, err := build(config.Server{}, slog.New(slog.DiscardHandler), nil, nil, time.Time{}, hooks, func() {})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range modules {
		m.Routes(got)
	}
	if len(got) == 0 {
		t.Fatal("没有注册任何路由")
	}
	for _, p := range slices.Sorted(maps.Keys(got)) {
		if want, ok := spec[p]; !ok {
			t.Errorf("openapi.yaml 缺少 %s", p)
		} else if want != got[p] {
			t.Errorf("%s 的 x-access 与路由不一致", p)
		}
	}
	for _, p := range slices.Sorted(maps.Keys(spec)) {
		if _, ok := got[p]; !ok {
			t.Errorf("未注册路由 %s", p)
		}
	}
}
