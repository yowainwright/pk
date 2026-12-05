//go:build e2e

package e2e_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

const e2eVersion = "v9.8.7-e2e"

const fakeNotificationTool = `#!/bin/sh
printf '%s\n' "$@" > "$PK_E2E_NOTIFICATION_LOG"
`

var (
	repositoryRoot string
	suiteDir       string
	pkBinary       string
)

type commandResult struct {
	stdout string
	stderr string
	err    error
}

type dockerFixture struct {
	auditPath string
	stopLog   string
}

func TestMain(m *testing.M) {
	os.Exit(runSuite(m))
}

func runSuite(m *testing.M) int {
	if err := setupSuite(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	code := m.Run()
	if suiteDir == "" {
		return code
	}
	err := os.RemoveAll(suiteDir)
	cleanupFailed := err != nil
	testsPassed := code == 0
	shouldReportCleanup := cleanupFailed && testsPassed
	if shouldReportCleanup {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return code
}

func setupSuite() error {
	if binary := os.Getenv("PK_E2E_BINARY"); binary != "" {
		pkBinary = binary
		return nil
	}
	repositoryRoot = findRepositoryRoot()
	var err error
	buildDir := filepath.Join(repositoryRoot, "tmp")
	if err := os.MkdirAll(buildDir, 0o700); err != nil {
		return err
	}
	suiteDir, err = os.MkdirTemp(buildDir, "pk-e2e-")
	if err != nil {
		return fmt.Errorf("creating suite directory: %w", err)
	}
	pkBinary = filepath.Join(suiteDir, "pk")
	return buildBinary("./cmd/pk", pkBinary, "-ldflags=-s -w -X main.version="+e2eVersion)
}

func findRepositoryRoot() string {
	_, currentFile, _, _ := runtime.Caller(0)
	testDir := filepath.Dir(currentFile)
	return filepath.Clean(filepath.Join(testDir, "..", ".."))
}

func buildBinary(pkg string, output string, extraArgs ...string) error {
	args := []string{"build", "-o", output}
	args = append(args, extraArgs...)
	args = append(args, pkg)
	command := exec.Command("go", args...)
	command.Dir = repositoryRoot
	combined, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("building %s: %w\n%s", pkg, err, combined)
	}
	return nil
}

func runCLI(t *testing.T, args ...string) commandResult {
	t.Helper()
	command := exec.Command(pkBinary, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	return commandResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

func TestRootHelpIsSafe(t *testing.T) {
	result := runCLI(t, "help")

	if result.err != nil {
		t.Fatalf("root help failed: %v\n%s", result.err, result.stderr)
	}
	if !strings.Contains(result.stdout, "pk tracks local terminal sessions") {
		t.Fatalf("unexpected root help:\n%s", result.stdout)
	}
}

func TestConcurrentCLIIgnoresPreserveEverySuccessfulUpdate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var group sync.WaitGroup
	for index := range 12 {
		group.Go(func() {
			name := fmt.Sprintf("worker-%02d", index)
			result := runCLI(t, "ignore", name)
			if result.err != nil {
				t.Errorf("ignore %s: %v\n%s", name, result.err, result.stderr)
			}
		})
	}
	group.Wait()
	assertSavedWorkers(t)
}

func assertSavedWorkers(t *testing.T) {
	t.Helper()
	var expected []string
	for index := range 12 {
		expected = append(expected, fmt.Sprintf("worker-%02d", index))
	}
	assertCommandOutput(t, []string{"ignore", "--list"}, strings.Join(expected, "\n")+"\n")
}

func TestVersionUsesReleaseMetadata(t *testing.T) {
	result := runCLI(t, "--version")

	if result.err != nil {
		t.Fatalf("version failed: %v\n%s", result.err, result.stderr)
	}
	expected := "pk " + e2eVersion + "\n"
	if result.stdout != expected {
		t.Fatalf("expected %q, got %q", expected, result.stdout)
	}
}

func TestDoctorWritesShareableDiagnostics(t *testing.T) {
	result := runCLI(t, "doctor")

	if result.err != nil {
		t.Fatalf("doctor failed: %v\n%s", result.err, result.stderr)
	}
	assertContains(t, result.stdout, "version: "+e2eVersion)
	assertContains(t, result.stdout, "platform: "+runtime.GOOS+"/"+runtime.GOARCH)
	assertContains(t, result.stdout, "privacy: excludes paths")
}

func TestGlobalColorOptionsPreserveVersionOutput(t *testing.T) {
	cases := [][]string{
		{"--color=always", "version"},
		{"version", "--color", "never"},
	}
	for _, args := range cases {
		assertCommandOutput(t, args, "pk "+e2eVersion+"\n")
	}
}

func TestInvalidGlobalColorModeFails(t *testing.T) {
	result := runCLI(t, "--color=sometimes", "version")

	assertExitCode(t, result, 1)
	assertContains(t, result.stderr, "invalid color mode")
}

func TestForcedColorStylesHumanErrors(t *testing.T) {
	result := runCLI(t, "install", "--color=always")

	assertExitCode(t, result, 1)
	assertContains(t, result.stderr, "\x1b[31mERR\x1b[0m")
	assertContains(t, result.stderr, "install requires --apply")
}

func TestCommandHelpRoutes(t *testing.T) {
	cases := []struct {
		args     []string
		expected string
	}{
		{args: []string{"--help"}, expected: "pk tracks local terminal sessions"},
		{args: []string{"start", "--help"}, expected: "Usage: pk start"},
		{args: []string{"help", "start"}, expected: "Usage: pk start"},
		{args: []string{"scan", "--help"}, expected: "Usage: pk scan"},
		{args: []string{"help", "cleanup"}, expected: "Usage: pk cleanup"},
		{args: []string{"cleanup", "--apply", "--help"}, expected: "Usage: pk cleanup"},
		{
			args:     []string{"cleanup", "--apply", "--color=never", "--help"},
			expected: "Usage: pk cleanup",
		},
		{args: []string{"monitor", "-h"}, expected: "Usage: pk monitor"},
		{args: []string{"monitor", "--apply", "--help"}, expected: "Usage: pk monitor"},
		{args: []string{"obs", "--help"}, expected: "Usage: pk obs"},
		{args: []string{"doctor", "--help"}, expected: "Usage: pk doctor"},
	}
	for _, current := range cases {
		assertHelpRoute(t, current.args, current.expected)
	}
}

func assertHelpRoute(t *testing.T, args []string, expected string) {
	t.Helper()
	result := runCLI(t, args...)
	if result.err != nil {
		t.Fatalf("help %v failed: %v\n%s", args, result.err, result.stderr)
	}
	if !strings.Contains(result.stdout, expected) {
		t.Fatalf("help %v missing %q:\n%s", args, expected, result.stdout)
	}
}

func TestInstallRequiresExplicitApply(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	result := runCLI(t, "install")

	assertExitCode(t, result, 1)
	if !strings.Contains(result.stderr, "install requires --apply") {
		t.Fatalf("unexpected install error:\n%s", result.stderr)
	}
	assertServiceFilesAbsent(t, home)
}

func assertExitCode(t *testing.T, result commandResult, expected int) {
	t.Helper()
	var exitError *exec.ExitError
	if !errors.As(result.err, &exitError) {
		t.Fatalf("expected exit code %d, got %v", expected, result.err)
	}
	if exitError.ExitCode() != expected {
		t.Fatalf("expected exit code %d, got %d", expected, exitError.ExitCode())
	}
}

func assertServiceFilesAbsent(t *testing.T, home string) {
	t.Helper()
	paths := []string{
		filepath.Join(home, "Library", "LaunchAgents", "com.yowainwright.pk.plist"),
		filepath.Join(home, ".config", "systemd", "user", "pk.service"),
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected service file %s", path)
		}
	}
}

func TestBackgroundServiceLifecycle(t *testing.T) {
	tool, servicePath := serviceFixture(t)
	home := t.TempDir()
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, tool), fakeServiceTool)
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)

	assertCommandOutput(t, []string{"install", "--apply"}, "installed\n")
	path := servicePath(home)
	assertFileContains(t, path, "__daemon")
	assertFileContains(t, filepath.Join(home, ".config", "pk", "shell", "pk.zsh"), "__session")
	assertFileContains(t, filepath.Join(home, ".zshrc"), "# pk")
	status := "active\n"
	if runtime.GOOS == "darwin" {
		status = "state = running\n"
	}
	assertCommandOutput(t, []string{"status"}, status)
	assertCommandOutput(t, []string{"uninstall"}, "uninstalled\n")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("service file still exists: %s", path)
	}
}

func serviceFixture(t *testing.T) (string, func(string) string) {
	t.Helper()
	if runtime.GOOS == "darwin" {
		path := func(home string) string {
			return filepath.Join(home, "Library", "LaunchAgents", "com.yowainwright.pk.plist")
		}
		return "launchctl", path
	}
	if runtime.GOOS == "linux" {
		path := func(home string) string {
			return filepath.Join(home, ".config", "systemd", "user", "pk.service")
		}
		return "systemctl", path
	}
	t.Skip("background services are supported only on macOS and Linux")
	return "", nil
}

func assertCommandOutput(t *testing.T, args []string, expected string) {
	t.Helper()
	result := runCLI(t, args...)
	if result.err != nil {
		t.Fatalf("pk %v failed: %v\n%s", args, result.err, result.stderr)
	}
	if result.stdout != expected {
		t.Fatalf("pk %v: expected %q, got %q", args, expected, result.stdout)
	}
}

func assertFileContains(t *testing.T, path string, expected ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	for _, value := range expected {
		if !bytes.Contains(data, []byte(value)) {
			t.Fatalf("%s missing %q:\n%s", path, value, data)
		}
	}
}

func writeExecutable(t *testing.T, path string, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatalf("writing executable %s: %v", path, err)
	}
}

const fakeServiceTool = `#!/bin/sh
case "$*" in
  *print*) printf '%s\n' 'state = running' ;;
  *is-active*) printf '%s\n' active ;;
  *show*) printf '%s\n' 'LoadState=not-found' 'ActiveState=inactive' ;;
esac
`

func TestStartupAliasesInstallService(t *testing.T) {
	t.Setenv("ZDOTDIR", t.TempDir())
	for _, args := range [][]string{nil, {"start"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			tool, servicePath := serviceFixture(t)
			home := t.TempDir()
			binDir := t.TempDir()
			writeExecutable(t, filepath.Join(binDir, tool), fakeServiceTool)
			t.Setenv("HOME", home)
			t.Setenv("ZDOTDIR", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			t.Setenv("PATH", binDir)
			result := runCLI(t, args...)
			if result.err != nil {
				t.Fatalf("startup failed: %v\n%s", result.err, result.stderr)
			}
			assertFileContains(t, servicePath(home), "__daemon")
			assertFileContains(t, filepath.Join(home, ".zshrc"), "pk.zsh")
		})
	}
}

func TestEnableDisablePreservesSavedIgnoresAndHistory(t *testing.T) {
	tool, servicePath := serviceFixture(t)
	home := t.TempDir()
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, tool), fakeServiceTool)
	t.Setenv("HOME", home)
	t.Setenv("ZDOTDIR", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PATH", binDir)
	for _, args := range [][]string{{"ignore", "postgres"}, {"enable"}, {"enable"}, {"disable"}, {"disable"}} {
		result := runCLI(t, args...)
		if result.err != nil {
			t.Fatalf("pk %v: %v\n%s", args, result.err, result.stderr)
		}
	}
	assertCommandOutput(t, []string{"ignore", "--list"}, "postgres\n")
	if _, err := os.Stat(servicePath(home)); !os.IsNotExist(err) {
		t.Fatalf("service remains: %v", err)
	}
	assertHelpRoute(t, []string{"help", "enable"}, "Usage: pk enable")
}

func TestCleanupDeliversOnlyCurrentResultToMacOSNotifications(t *testing.T) {
	supported := runtime.GOOS == "darwin"
	if !supported {
		t.Skip("macOS notification transport")
	}
	path := notificationFixture(t)
	result := runCLI(t, "cleanup", "--apply", "--scope", "containers")
	if result.err != nil {
		t.Fatalf("cleanup failed: %v\n%s", result.err, result.stderr)
	}
	want := `display notification "Stopped 1 container." with title "pk"`
	assertFileContains(t, path, want)
}

func notificationFixture(t *testing.T) string {
	t.Helper()
	setupDockerFixture(t)
	path := filepath.Join(t.TempDir(), "notification.txt")
	tool := filepath.Join(os.Getenv("PATH"), "osascript")
	writeExecutable(t, tool, fakeNotificationTool)
	t.Setenv("PK_E2E_NOTIFICATION_LOG", path)
	return path
}

func TestDockerCleanupApplyIsAudited(t *testing.T) {
	fixture := setupDockerFixture(t)

	args := []string{"cleanup", "--apply", "--scope", "containers"}
	result := runCLI(t, args...)
	if result.err != nil {
		t.Fatalf("docker cleanup failed: %v\n%s", result.err, result.stderr)
	}
	assertContains(t, result.stdout, "abc123\ttrue")
	assertFileContains(t, fixture.stopLog, "abc123")
	history := runCLI(t, "history")
	if history.err != nil {
		t.Fatalf("history failed: %v\n%s", history.err, history.stderr)
	}
	assertContains(t, history.stdout, `"target_type":"container"`)
	assertContains(t, history.stdout, `"applied":true`)
}

func TestDockerCleanupPreviewDoesNotStop(t *testing.T) {
	fixture := setupDockerFixture(t)

	result := runCLI(t, "cleanup", "--scope", "containers")
	if result.err != nil {
		t.Fatalf("docker preview failed: %v\n%s", result.err, result.stderr)
	}
	assertContains(t, result.stdout, "abc123\tfalse")
	if _, err := os.Stat(fixture.stopLog); !os.IsNotExist(err) {
		t.Fatalf("preview unexpectedly stopped a container: %s", fixture.stopLog)
	}
	assertFileContains(t, fixture.auditPath, `"applied":false`)
}

func TestDockerCleanupRejectsRemoteEndpoint(t *testing.T) {
	fixture := setupDockerFixture(t)
	t.Setenv("PK_E2E_DOCKER_ENDPOINT", "ssh://production.example")

	result := runCLI(t, "cleanup", "--scope", "containers", "--apply")
	assertExitCode(t, result, 1)
	assertContains(t, result.stderr, "requires a local Unix socket endpoint")
	if _, err := os.Stat(fixture.stopLog); !os.IsNotExist(err) {
		t.Fatal("remote endpoint unexpectedly stopped a container")
	}
}

func TestCleanupRejectsTypoBeforeActing(t *testing.T) {
	fixture := setupDockerFixture(t)
	result := runCLI(
		t,
		"cleanup",
		"--scope",
		"containers",
		"--apply",
		"typo",
		"--protected",
		"node",
	)
	assertExitCode(t, result, 1)
	assertContains(t, result.stderr, "does not accept positional arguments")
	if _, err := os.Stat(fixture.stopLog); !os.IsNotExist(err) {
		t.Fatal("invalid arguments unexpectedly stopped a container")
	}
}

func setupDockerFixture(t *testing.T) dockerFixture {
	t.Helper()
	binDir := t.TempDir()
	fixture := dockerFixture{
		auditPath: filepath.Join(t.TempDir(), "events.jsonl"),
		stopLog:   filepath.Join(t.TempDir(), "stopped"),
	}
	writeExecutable(t, filepath.Join(binDir, "docker"), fakeDockerTool)
	t.Setenv("PATH", binDir)
	t.Setenv("PK_AUDIT_PATH", fixture.auditPath)
	t.Setenv("PK_E2E_DOCKER_LOG", fixture.stopLog)
	return fixture
}

func assertContains(t *testing.T, value string, expected string) {
	t.Helper()
	if !strings.Contains(value, expected) {
		t.Fatalf("expected %q in:\n%s", expected, value)
	}
}

const fakeDockerTool = `#!/bin/sh
if [ "$1" = context ] && [ "$2" = inspect ]; then
  printf '"%s"\n' "${PK_E2E_DOCKER_ENDPOINT:-unix:///var/run/docker.sock}"
  exit 0
fi
[ "$1" = --host ] && [ "$2" = unix:///var/run/docker.sock ] || exit 3
shift 2
if [ "$1" = container ] && [ "$2" = ls ]; then
  printf '%s\n' '{"ID":"abc123","Image":"e2e:latest","Names":"pk-e2e","Command":"sleep","Labels":"com.docker.compose.project=e2e"}'
  exit 0
fi
if [ "$1" = container ] && [ "$2" = stop ]; then
  printf '%s\n' "$3" > "$PK_E2E_DOCKER_LOG"
  exit 0
fi
exit 2
`
