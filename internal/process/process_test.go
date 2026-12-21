package process

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
	gopsutilProcess "github.com/shirou/gopsutil/v4/process"
)

func TestGetProcessInfoMapsMetadata(t *testing.T) {
	proc, err := NewLister().getProcessInfo(t.Context(), 9, testSystemProcess())
	if err != nil {
		t.Fatal(err)
	}
	assertProcessIdentity(t, proc)
	assertProcessMetadata(t, proc)
}

func TestTrackingKeepsProcessesWithoutMemoryAccess(t *testing.T) {
	system := testSystemProcess()
	system.memoryErr = os.ErrPermission
	proc, err := NewTrackingLister().getProcessInfo(t.Context(), 9, system)
	if err != nil {
		t.Fatal(err)
	}
	assertProcessIdentity(t, proc)
	missingMetadata := proc.Cwd != system.cwd || proc.CommandLine != system.cmdline
	if missingMetadata {
		t.Fatalf("missing audit metadata: %+v", proc)
	}
}

func TestTrackingListsOnceWithoutResourceSamples(t *testing.T) {
	proc := currentGopsutilProcess(t)
	previous := listProcesses
	t.Cleanup(func() { listProcesses = previous })
	calls := 0
	listProcesses = func(context.Context) ([]*gopsutilProcess.Process, error) {
		calls++
		return []*gopsutilProcess.Process{proc}, nil
	}
	lister := NewTrackingLister()
	procs, err := lister.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	oneScan := calls == 1 && len(procs) == 1
	if !oneScan {
		t.Fatalf("expected one scan of one process, got %d calls and %+v", calls, procs)
	}
	sampled := procs[0].MemoryMB != 0 || lister.samples != nil
	if sampled {
		t.Fatal("tracking collected resource samples")
	}
}

func TestNewListerReturnsGopsutilLister(t *testing.T) {
	lister := NewLister()

	if lister == nil {
		t.Fatal("expected lister")
	}
}

func TestGetProcessInfoReadsCurrentProcess(t *testing.T) {
	proc := currentGopsutilProcess(t)

	info, err := NewLister().getProcessInfo(context.Background(), proc.Pid, proc)
	if err != nil {
		t.Fatalf("get process info: %v", err)
	}
	if info.PID != int32(os.Getpid()) {
		t.Fatalf("expected current pid, got %d", info.PID)
	}
	if info.CreateTime == 0 {
		t.Fatal("expected current process create time")
	}
}

func TestCreateTimeReadsCurrentProcess(t *testing.T) {
	createTime, err := CreateTime(context.Background(), int32(os.Getpid()))
	if err != nil {
		t.Fatalf("create time: %v", err)
	}
	if createTime == 0 {
		t.Fatal("expected create time")
	}
}

func TestGetProcessInfoReturnsNameErrors(t *testing.T) {
	proc := testSystemProcess()
	proc.nameErr = errors.New("name denied")

	_, err := NewLister().getProcessInfo(context.Background(), 42, proc)

	if err == nil {
		t.Fatal("expected name error")
	}
}

func TestGetProcessInfoReturnsMemoryErrors(t *testing.T) {
	proc := testSystemProcess()
	proc.memoryErr = errors.New("memory denied")

	_, err := NewLister().getProcessInfo(context.Background(), 42, proc)

	if err == nil {
		t.Fatal("expected memory error")
	}
}

func TestGetProcessInfoReturnsCreateTimeErrors(t *testing.T) {
	proc := testSystemProcess()
	proc.createTimeErr = errors.New("create time denied")

	_, err := NewLister().getProcessInfo(context.Background(), 42, proc)

	if err == nil {
		t.Fatal("expected create time error")
	}
}

func TestGetProcessInfoDefaultsOptionalMetadataErrors(t *testing.T) {
	proc := testSystemProcess()
	proc.cpuErr = errors.New("cpu denied")
	proc.ppidErr = errors.New("ppid denied")
	proc.cmdlineErr = errors.New("command denied")
	proc.cwdErr = errors.New("cwd denied")

	info, err := NewLister().getProcessInfo(context.Background(), 42, proc)
	if err != nil {
		t.Fatalf("get process info: %v", err)
	}
	assertOptionalMetadataDefaults(t, info)
}

func TestGopsutilListerListsProcesses(t *testing.T) {
	proc := currentGopsutilProcess(t)
	restore := replaceListProcesses(t, []*gopsutilProcess.Process{proc}, nil)
	defer restore()
	lister := NewLister()

	procs, err := lister.List(context.Background())
	if err != nil {
		t.Fatalf("list processes: %v", err)
	}
	if len(procs) == 0 {
		t.Fatal("expected processes")
	}
}

func TestGopsutilListerReturnsListErrors(t *testing.T) {
	restore := replaceListProcesses(t, nil, errors.New("denied"))
	defer restore()
	lister := NewLister()

	_, err := lister.List(context.Background())

	if err == nil {
		t.Fatal("expected list error")
	}
}

type fakeSystemProcess struct {
	name          string
	createTime    int64
	rss           uint64
	ppid          int32
	cmdline       string
	cwd           string
	cpu           float64
	nameErr       error
	createTimeErr error
	memoryErr     error
	ppidErr       error
	cmdlineErr    error
	cwdErr        error
	cpuErr        error
}

func (p *fakeSystemProcess) NameWithContext(ctx context.Context) (string, error) {
	return p.name, p.nameErr
}

func (p *fakeSystemProcess) CreateTimeWithContext(ctx context.Context) (int64, error) {
	return p.createTime, p.createTimeErr
}

func (p *fakeSystemProcess) MemoryInfoWithContext(
	ctx context.Context,
) (*gopsutilProcess.MemoryInfoStat, error) {
	if p.memoryErr != nil {
		return nil, p.memoryErr
	}
	return &gopsutilProcess.MemoryInfoStat{RSS: p.rss}, nil
}

func (p *fakeSystemProcess) PpidWithContext(ctx context.Context) (int32, error) {
	return p.ppid, p.ppidErr
}

func (p *fakeSystemProcess) CmdlineWithContext(ctx context.Context) (string, error) {
	return p.cmdline, p.cmdlineErr
}

func (p *fakeSystemProcess) CwdWithContext(ctx context.Context) (string, error) {
	return p.cwd, p.cwdErr
}

func (p *fakeSystemProcess) TimesWithContext(ctx context.Context) (*cpu.TimesStat, error) {
	return &cpu.TimesStat{User: p.cpu}, p.cpuErr
}

func testSystemProcess() *fakeSystemProcess {
	return &fakeSystemProcess{
		name:       "node",
		createTime: 123,
		rss:        128 * bytesPerMegabyte,
		ppid:       7,
		cmdline:    "node server.js",
		cwd:        "/Users/jeff/code/app",
		cpu:        42,
	}
}

func assertOptionalMetadataDefaults(t *testing.T, proc Process) {
	t.Helper()
	if proc.ParentPID != 0 {
		t.Fatalf("expected default parent pid, got %d", proc.ParentPID)
	}
	if proc.CommandLine != "" {
		t.Fatalf("expected empty command line, got %q", proc.CommandLine)
	}
	if proc.Cwd != "" {
		t.Fatalf("expected empty cwd, got %q", proc.Cwd)
	}
	if proc.CPUPercent != 0 {
		t.Fatalf("expected default cpu, got %f", proc.CPUPercent)
	}
}

func assertProcessMetadata(t *testing.T, proc Process) {
	t.Helper()
	if proc.CommandLine != "node server.js" {
		t.Fatalf("expected command line, got %q", proc.CommandLine)
	}
	if proc.Cwd != "/Users/jeff/code/app" {
		t.Fatalf("expected cwd, got %q", proc.Cwd)
	}
	if proc.MemoryMB != 128 {
		t.Fatalf("expected memory mb, got %d", proc.MemoryMB)
	}
}

func assertProcessIdentity(t *testing.T, proc Process) {
	t.Helper()
	if proc.PID != 9 {
		t.Fatalf("expected pid 9, got %d", proc.PID)
	}
	if proc.ParentPID != 7 {
		t.Fatalf("expected parent pid 7, got %d", proc.ParentPID)
	}
	if proc.CreateTime != 123 {
		t.Fatalf("expected create time 123, got %d", proc.CreateTime)
	}
}

func currentGopsutilProcess(t *testing.T) *gopsutilProcess.Process {
	t.Helper()
	proc, err := gopsutilProcess.NewProcess(int32(os.Getpid()))
	if err != nil {
		t.Fatalf("new process: %v", err)
	}
	return proc
}

func replaceListProcesses(
	t *testing.T,
	procs []*gopsutilProcess.Process,
	err error,
) func() {
	t.Helper()
	oldListProcesses := listProcesses
	listProcesses = func(ctx context.Context) ([]*gopsutilProcess.Process, error) {
		return procs, err
	}
	return func() {
		listProcesses = oldListProcesses
	}
}

type cpuTestSample struct {
	created int64
	total   float64
	percent float64
}

func TestCPUTracksRecentUsageAndResetsForReusedPID(t *testing.T) {
	samples := []cpuTestSample{
		{123, 1, 0}, // First sample establishes a baseline.
		{123, 2, 100},
		{123, 2, 0},     // An idle interval must not report lifetime usage.
		{456, 900, 0},   // A reused PID establishes a new baseline.
		{456, 902, 200}, // Multiple cores can exceed 100%.
	}
	assertCPUSamples(t, samples)
}

func assertCPUSamples(t *testing.T, samples []cpuTestSample) {
	t.Helper()
	lister := NewLister()
	now := time.Unix(1000, 0)
	lister.now = func() time.Time { return now }
	for index, sample := range samples {
		proc := Process{PID: 42, CreateTime: sample.created}
		system := testSystemProcess()
		system.cpu = sample.total
		if got := sampleTestCPU(lister, proc, system); got != sample.percent {
			t.Fatalf("sample %d: got %v, want %v", index, got, sample.percent)
		}
		now = now.Add(time.Second)
	}
}

func TestFailedCPUSampleRequiresFreshBaseline(t *testing.T) {
	lister := NewLister()
	proc := Process{PID: 42, CreateTime: 123}
	system := testSystemProcess()
	sampleTestCPU(lister, proc, system)
	system.cpuErr = errors.New("denied")
	if got := sampleTestCPU(lister, proc, system); got != 0 {
		t.Fatalf("failed read: %v", got)
	}
	system.cpuErr = nil
	system.cpu += 100
	if got := sampleTestCPU(lister, proc, system); got != 0 {
		t.Fatalf("stale baseline: %v", got)
	}
}

func sampleTestCPU(lister *GopsutilLister, proc Process, system systemProcess) float64 {
	next := make(map[int32]cpuSample)
	percent := lister.sampleCPU(context.Background(), proc, system, next)
	lister.samples = next
	return percent
}

func TestSnapshotPrunesExitedProcesses(t *testing.T) {
	lister := NewLister()
	lister.samples = map[int32]cpuSample{42: {createTime: 123, at: time.Now()}}
	lister.snapshot(t.Context(), nil)
	if len(lister.samples) != 0 {
		t.Fatal("retained exited process sample")
	}
}
