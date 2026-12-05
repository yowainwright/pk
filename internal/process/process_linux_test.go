package process

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shirou/gopsutil/v4/common"
)

func TestCreateTimeUsesKernelBootTime(t *testing.T) {
	if os.Getenv("PK_TEST_PROCESS_IDENTITY") == "1" {
		assertKernelCreationTime(t)
		return
	}
	command := exec.Command(os.Args[0], "-test.run=^TestCreateTimeUsesKernelBootTime$")
	command.Env = append(os.Environ(), "PK_TEST_PROCESS_IDENTITY=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated process identity check: %v\n%s", err, output)
	}
}

func TestCreateTimeRejectsProcSymlinkEscape(t *testing.T) {
	ctx := processStatFixture(t)
	env := ctx.Value(common.EnvKey).(common.EnvMap)
	pid := fmt.Sprint(os.Getpid())
	inside := filepath.Join(env[common.HostProcEnvKey], pid)
	outside := filepath.Join(t.TempDir(), pid)
	if err := os.Rename(inside, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, inside); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateTime(ctx, int32(os.Getpid())); err == nil {
		t.Fatal("expected a process stat outside the proc root to be rejected")
	}
}

func TestCreateTimeRejectsInvalidProcData(t *testing.T) {
	cases := []struct{ name, file, contents string }{
		{"missing process fields", "process", "42 (node) S 1\n"},
		{"missing process name", "process", "42 node S 1\n"},
		{"missing boot time", "stat", "cpu 0 0 0 0\n"},
		{"invalid boot time", "stat", "btime invalid\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertInvalidProcData(t, tc.file, tc.contents)
		})
	}
}

func assertKernelCreationTime(t *testing.T) {
	t.Helper()
	ctx := processStatFixture(t)
	created, err := CreateTime(ctx, int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	if created != 1_001_230 {
		t.Fatalf("expected kernel-based creation time 1001230, got %d", created)
	}
}

func assertInvalidProcData(t *testing.T, name, contents string) {
	t.Helper()
	ctx := processStatFixture(t)
	root := ctx.Value(common.EnvKey).(common.EnvMap)[common.HostProcEnvKey]
	if name == "process" {
		name = filepath.Join(fmt.Sprint(os.Getpid()), "stat")
	}
	writeProcessFixture(t, root, name, contents)
	if _, err := CreateTime(ctx, int32(os.Getpid())); err == nil {
		t.Fatal("expected invalid process identity data to fail")
	}
}

func processStatFixture(t *testing.T) context.Context {
	t.Helper()
	root := t.TempDir()
	pid := fmt.Sprint(os.Getpid())
	writeProcessFixture(t, root, filepath.Join(pid, "stat"),
		pid+" (node (dev)) S "+strings.Repeat("0 ", 18)+"123 0\n")
	writeProcessFixture(t, root, "stat", "cpu 0 0 0 0\nbtime 1000\n")
	writeProcessFixture(t, root, "uptime", "1.25 0\n")
	writeProcessFixture(t, root, ".dockerenv", "")
	env := common.EnvMap{common.HostProcEnvKey: root, common.HostRootEnvKey: root}
	return context.WithValue(t.Context(), common.EnvKey, env)
}

func writeProcessFixture(t *testing.T, root, name, contents string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}
