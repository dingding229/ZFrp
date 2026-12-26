// This file is overlaid into cmd/zfrp ONLY in the load harness build.
package main

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"
)

func init() {
	if len(os.Args) != 2 || os.Args[1] != "server" {
		return
	}
	path := os.Getenv("ZFRP_LOAD_SOCKET")
	if path == "" {
		return
	}
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		log.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		log.Fatal(err)
	}
	s := http.Server{ReadHeaderTimeout: time.Second, WriteTimeout: 40 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cpu-profile" {
			w.Header().Set("Content-Type", "application/octet-stream")
			if err := pprof.StartCPUProfile(w); err != nil {
				http.Error(w, "CPU profile busy", http.StatusConflict)
				return
			}
			defer pprof.StopCPUProfile()
			timer := time.NewTimer(30 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
			}
			return
		}
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		fields := func(path, key string) uint64 {
			data, err := os.ReadFile(path)
			if err != nil {
				return 0
			}
			for _, line := range strings.Split(string(data), "\n") {
				if key == "" || strings.HasPrefix(line, key) {
					parts := strings.Fields(strings.TrimPrefix(line, key))
					if len(parts) > 0 {
						n, _ := strconv.ParseUint(parts[0], 10, 64)
						return n
					}
				}
			}
			return 0
		}
		size := func(name string) int64 {
			st, err := os.Stat(filepath.Join(os.Getenv("ZFRP_DATA_DIR"), name))
			if err != nil {
				return 0
			}
			return st.Size()
		}
		var cpu uint64
		if data, err := os.ReadFile("/proc/self/stat"); err == nil {
			if end := strings.LastIndexByte(string(data), ')'); end >= 0 {
				parts := strings.Fields(string(data[end+1:]))
				if len(parts) > 12 {
					u, _ := strconv.ParseUint(parts[11], 10, 64)
					v, _ := strconv.ParseUint(parts[12], 10, 64)
					cpu = (u + v) * 10_000_000
				} // Linux USER_HZ=100 on supported architectures.
			}
		}
		fd, _ := os.ReadDir("/proc/self/fd")
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		_ = json.NewEncoder(w).Encode(map[string]uint64{"cpu_ns": cpu, "rss_bytes": fields("/proc/self/status", "VmRSS:") * 1024, "heap_alloc_bytes": mem.HeapAlloc, "heap_inuse_bytes": mem.HeapInuse, "live_heap_bytes": uint64(liveHeap()), "gc_cycles": uint64(mem.NumGC), "goroutines": uint64(runtime.NumGoroutine()), "fds": uint64(len(fd)), "db_bytes": uint64(size("zfrp.db")), "wal_bytes": uint64(size("zfrp.db-wal"))})
	})}
	go func() {
		if err := s.Serve(l); err != nil {
			log.Print(err)
		}
	}()
}

func liveHeap() uint64 {
	samples := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(samples)
	return samples[0].Value.Uint64()
}
