package process

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/common"
	"github.com/tklauser/go-sysconf"
)

func (p nativeProcess) CreateTimeWithContext(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	started, err := processStartMillis(ctx, p.Pid)
	if err != nil {
		return 0, err
	}
	booted, err := kernelBootTime(ctx)
	if err != nil {
		return 0, err
	}
	bootedMillis := booted * 1000
	return bootedMillis + started, nil
}

func processStartMillis(ctx context.Context, pid int32) (int64, error) {
	path := filepath.Join(strconv.Itoa(int(pid)), "stat")
	contents, err := readProcFile(ctx, path)
	if err != nil {
		return 0, fmt.Errorf("reading process stat: %w", err)
	}
	ticks, err := processStartTicks(string(contents))
	if err != nil {
		return 0, err
	}
	clockTicks, err := sysconf.Sysconf(sysconf.SC_CLK_TCK)
	if err != nil {
		return 0, fmt.Errorf("reading clock ticks: %w", err)
	}
	millisecondTicks := ticks * 1000
	return millisecondTicks / clockTicks, nil
}

func processStartTicks(contents string) (int64, error) {
	nameEnd := strings.LastIndexByte(contents, ')')
	if nameEnd < 0 {
		return 0, fmt.Errorf("process stat has no command name")
	}
	fields := strings.Fields(contents[nameEnd+1:])
	if len(fields) < 20 {
		return 0, fmt.Errorf("process stat has no start time")
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing process start time: %w", err)
	}
	if ticks < 0 {
		return 0, fmt.Errorf("process start time is negative")
	}
	return ticks, nil
}

func kernelBootTime(ctx context.Context) (int64, error) {
	contents, err := readProcFile(ctx, "stat")
	if err != nil {
		return 0, fmt.Errorf("reading kernel stat: %w", err)
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Fields(line)
		isBootTime := len(fields) == 2 && fields[0] == "btime"
		if !isBootTime {
			continue
		}
		booted, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parsing kernel boot time: %w", err)
		}
		return booted, nil
	}
	return 0, fmt.Errorf("kernel stat has no boot time")
}

func readProcFile(ctx context.Context, name string) ([]byte, error) {
	root, err := os.OpenRoot(procRoot(ctx))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(name)
}

func procRoot(ctx context.Context) string {
	env, _ := ctx.Value(common.EnvKey).(common.EnvMap)
	root := env[common.HostProcEnvKey]
	if root == "" {
		root = os.Getenv("HOST_PROC")
	}
	if root == "" {
		return "/proc"
	}
	return root
}
