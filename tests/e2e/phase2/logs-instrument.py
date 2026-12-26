#!/usr/bin/env python3
"""Instrument a disposable source copy, never the product or checked-in test."""
from pathlib import Path
import sys
p = Path(sys.argv[1]) / 'backend/internal/app/binary_test.go'
s = p.read_text()
def replace(old, new):
    global s
    if s.count(old) != 1:
        raise RuntimeError('unexpected test source, refusing instrumentation: ' + old[:80])
    s = s.replace(old, new, 1)
replace('"os/exec"', '"os/exec"\n\t"runtime/pprof"')
replace('type child struct {', 'var diagnosticMu sync.Mutex\nvar diagnosticChildren = map[*child]bool{}\nvar diagnosticPath string\n\ntype child struct {')
replace('p := &child{cmd: c, done: make(chan error, 1)}', 'p := &child{cmd: c, done: make(chan error, 1)}\n\tdiagnosticMu.Lock()\n\tdiagnosticChildren[p] = true\n\tdiagnosticMu.Unlock()')
replace('p.once.Do(func() {\n\t\t_ = p.cmd.Process.Signal(syscall.SIGTERM)', 'p.once.Do(func() {\n\t\tdiagnosticMu.Lock()\n\t\tdelete(diagnosticChildren, p)\n\t\tdiagnosticMu.Unlock()\n\t\t_ = p.cmd.Process.Signal(syscall.SIGTERM)')
replace('_, raw, err := ws.Read(ctx)\n\t\tmustW3(s.t, err)', '''_, raw, err := ws.Read(ctx)
        if err != nil {
            fmt.Fprintf(os.Stderr, "DIAGNOSTIC websocket read failed kind=%s marker=%s: %v\\n", kind, contains, err)
            if strings.HasPrefix(topic, "logs:") && contains != "" {
                status, body := s.api("GET", "/instances/"+strings.TrimPrefix(topic, "logs:")+"/logs?limit=100", nil)
                fmt.Fprintf(os.Stderr, "DIAGNOSTIC history status=%d marker_present=%t\\n", status, bytes.Contains(body, []byte(contains)))
            }
            files, _ := filepath.Glob(filepath.Join(filepath.Dir(diagnosticPath), "frp*.log"))
            for _, file := range files {
                raw, err := os.ReadFile(file)
                fmt.Fprintf(os.Stderr, "DIAGNOSTIC disk basename=%s size=%d read_ok=%t marker_present=%t\\n", filepath.Base(file), len(raw), err == nil, bytes.Contains(raw, []byte(contains)))
            }
            _ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 2)
            diagnosticMu.Lock()
            for p := range diagnosticChildren {
                fmt.Fprintf(os.Stderr, "DIAGNOSTIC dumping child role=%s pid=%d\\n", p.cmd.Args[1], p.cmd.Process.Pid)
                _ = p.cmd.Process.Signal(syscall.SIGQUIT)
            }
            diagnosticMu.Unlock()
            time.Sleep(2 * time.Second)
        }
        mustW3(s.t, err)''')
replace('if v.Type == "error" {\n\t\t\ts.t.Fatalf("实时订阅失败：%s", raw)', 'fmt.Fprintf(os.Stderr, "DIAGNOSTIC frame type=%s topic_match=%t marker_match=%t\\n", v.Type, v.Topic == topic, bytes.Contains(raw, []byte(contains)))\n\t\tif v.Type == "error" {\n\t\t\ts.t.Fatalf("实时订阅失败：%s", raw)')
replace('f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)', 'fmt.Fprintf(os.Stderr, "DIAGNOSTIC append marker=%s at=%s\\n", marker, time.Now().UTC().Format(time.RFC3339Nano))\n\t\tdiagnosticPath = path\n\t\tf, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)')
p.write_text(s)
