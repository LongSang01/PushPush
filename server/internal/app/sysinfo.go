package app

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

type runtimeMemStats struct {
	RSSMB  float64
	HeapMB float64
}

func readMemStats(out *runtimeMemStats) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	out.HeapMB = float64(ms.HeapAlloc) / 1024.0 / 1024.0
	// 优先读取真实 RSS（含 C 分配与栈），Linux /proc/self/statm 页数 * 页大小
	out.RSSMB = out.HeapMB
	if b, err := readProcStatm(); err == nil {
		out.RSSMB = b
	}
}

func readProcStatm() (float64, error) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(b))
	if len(fields) < 2 {
		return 0, errNotFound
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, err
	}
	return float64(pages*uint64(os.Getpagesize())) / 1024.0 / 1024.0, nil
}
