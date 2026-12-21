package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yowainwright/pk/internal/audit"
	"github.com/yowainwright/pk/internal/cleanup"
	"github.com/yowainwright/pk/internal/cleanup/docker"
	"github.com/yowainwright/pk/internal/config"
	"github.com/yowainwright/pk/internal/dx"
	"github.com/yowainwright/pk/internal/lifecycle"
	"github.com/yowainwright/pk/internal/process"
	"github.com/yowainwright/pk/internal/service"
)

var version = "dev"

type processScanner interface {
	Scan(context.Context) ([]cleanup.Report, error)
}

type auditStore interface {
	Record(audit.Event) error
	Events() ([]audit.Event, error)
}

type commandRunner interface {
	Run(context.Context) error
}

type lifecycleStore interface {
	lifecycle.StateStore
	Append(lifecycle.Event) error
	Events() ([]lifecycle.Event, error)
}

type backgroundManager interface {
	Install(context.Context) error
	Uninstall(context.Context) error
	Status(context.Context) (string, error)
	Activity(context.Context) (string, error)
}

type cleanupOptions struct {
	apply bool
	watch bool
	scope cleanupScope
}

type cleanupScope string

type monitorOptions struct {
	apply bool
}

type installOptions struct {
	apply bool
}

type globalOptions struct {
	color dx.ColorMode
}

type application struct {
	ctx  context.Context
	ui   *dx.UI
	out  io.Writer
	deps commandDependencies
}

type commandDependencies struct {
	now              func() time.Time
	newLister        func() process.Lister
	newDaemonLister  func() process.Lister
	newScanner       func(*config.Config, process.Lister) processScanner
	newAudit         func() (auditStore, error)
	newLifecycle     func() (lifecycleStore, error)
	newKiller        func() process.Killer
	newDocker        func() docker.Client
	newRunner        func(*config.Config, monitorOptions, *slog.Logger) commandRunner
	newDaemon        func(*config.Config, lifecycle.StateStore, lifecycle.Audit) commandRunner
	newBackground    func() (backgroundManager, error)
	readCreateTime   func(context.Context, int32) (int64, error)
	send             func(context.Context, string, string) error
	notifySignalFunc func(chan<- os.Signal, ...os.Signal)
	stopSignalFunc   func(chan<- os.Signal)
	resetSignalsFunc func(...os.Signal)
	exitFunc         func(int)
}

func defaultDependencies() commandDependencies {
	return commandDependencies{
		now:              time.Now,
		newLister:        func() process.Lister { return process.NewLister() },
		newDaemonLister:  func() process.Lister { return process.NewTrackingLister() },
		newScanner:       func(cfg *config.Config, lister process.Lister) processScanner { return cleanup.NewScanner(cfg, lister) },
		newAudit:         func() (auditStore, error) { return audit.DefaultLog() },
		newLifecycle:     func() (lifecycleStore, error) { return lifecycle.DefaultStore() },
		newKiller:        func() process.Killer { return process.NewKiller() },
		newDocker:        func() docker.Client { return docker.NewClient() },
		newBackground:    func() (backgroundManager, error) { return service.DefaultManager() },
		readCreateTime:   process.CreateTime,
		send:             dx.Notify,
		notifySignalFunc: signal.Notify,
		stopSignalFunc:   signal.Stop,
		resetSignalsFunc: signal.Reset,
		exitFunc:         os.Exit,
	}
}

const (
	defaultApply           = false
	defaultWatch           = false
	cleanupScopeAll        = cleanupScope("all")
	cleanupScopeProcesses  = cleanupScope("processes")
	cleanupScopeContainers = cleanupScope("containers")
)

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app, args, err := newApplication(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	restoreSignals := app.handleSignals(cancel)
	defer restoreSignals()
	if err == nil {
		err = app.run(args)
	}
	app.exitOnError(err)
}

func newApplication(
	ctx context.Context,
	args []string,
	in io.Reader,
	out io.Writer,
	errOut io.Writer,
) (application, []string, error) {
	commandArgs, options, err := parseGlobalOptions(args)
	ui := dx.New(dx.Config{
		In:         in,
		Out:        out,
		Err:        errOut,
		Color:      options.color,
		Timestamps: true,
	})
	return application{ctx: ctx, ui: ui, out: out, deps: defaultDependencies()}, commandArgs, err
}

func (a application) run(args []string) error {
	if len(args) == 0 {
		return a.runEnable()
	}
	handled, err := runInformational(args, a.ui)
	if handled {
		return err
	}
	command, commandArgs := splitCommand(args)
	return a.dispatch(command, commandArgs)
}

func (a application) dispatch(command string, args []string) error {
	if err := validateCommandArguments(command, args); err != nil {
		return err
	}
	handled, err := a.dispatchPrimary(command, args)
	if handled {
		return err
	}
	return a.dispatchSettings(command, args)
}

func validateCommandArguments(command string, args []string) error {
	switch command {
	case "obs", "uninstall", "status", "doctor", "start", "enable", "disable",
		"__session-id", "__check":
		if len(args) != 0 {
			return fmt.Errorf("%s does not accept arguments", command)
		}
	}
	return nil
}

func (a application) dispatchSettings(command string, args []string) error {
	switch command {
	case "start", "enable":
		return a.runEnable()
	case "disable":
		return a.runDisable()
	case "ignore", "unignore":
		return a.runIgnore(command, args)
	default:
		return a.dispatchUtility(command, args)
	}
}

func (a application) dispatchPrimary(command string, args []string) (bool, error) {
	switch command {
	case "monitor":
		return true, a.runMonitor(args)
	case "scan":
		return true, a.runScan(args)
	case "cleanup":
		return true, a.runCleanup(args)
	case "history":
		return true, a.runHistoryOptions(args)
	case "obs":
		return true, a.runObs()
	default:
		return false, nil
	}
}

func (a application) dispatchUtility(command string, args []string) error {
	switch command {
	case "install":
		return a.runInstall(args)
	case "uninstall":
		return a.runUninstall()
	case "status":
		return a.runStatus()
	case "doctor":
		return a.runDoctor()
	case "__daemon":
		return a.runDaemon(args)
	case "__session":
		return a.runSession(args)
	case "__session-id":
		return a.runSessionID()
	case "__check":
		return a.runShellCheck()
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

func (a application) runMonitor(args []string) error {
	cfg, options, err := monitorConfigWithOutput(args, a.ui.ErrorWriter())
	if err != nil {
		return err
	}
	m := a.newMonitor(cfg, options, a.ui.Logger())
	return m.Run(a.ctx)
}

func (a application) runScan(args []string) error {
	cfg, err := config.ParseArgsWithOutput("scan", args, a.ui.ErrorWriter(), nil)
	if err != nil {
		return err
	}
	var reports []cleanup.Report
	err = a.ui.Task(a.ctx, "Scanning processes", func(ctx context.Context) error {
		var scanErr error
		reports, scanErr = a.scanReports(ctx, cfg)
		return operationError("scanning processes", scanErr)
	})
	if err != nil {
		return err
	}
	return operationError("writing scan results", cleanup.WriteReports(a.out, reports))
}

func (a application) runCleanup(args []string) error {
	cfg, options, err := cleanupConfigWithOutput(args, a.ui.ErrorWriter())
	if err != nil {
		return err
	}
	if options.watch {
		return a.runCleanupWatch(a.ctx, cfg, options, a.out)
	}
	return a.runBoundedCleanup(cfg, options)
}

func (a application) runBoundedCleanup(cfg *config.Config, options cleanupOptions) error {
	var results cleanupResults
	label := cleanupTaskLabel(options.apply)
	err := a.ui.Task(a.ctx, label, func(ctx context.Context) error {
		var cleanupErr error
		results, cleanupErr = a.collectCleanupResults(ctx, cfg, options)
		return cleanupErr
	})
	if err != nil {
		return err
	}
	writeErr := writeCleanupResults(a.out, results.processes, results.containers)
	return operationError("writing cleanup results", writeErr)
}

func (a application) runCleanupOnce(
	ctx context.Context,
	cfg *config.Config,
	options cleanupOptions,
	out io.Writer,
) error {
	results, err := a.collectCleanupResults(ctx, cfg, options)
	if err != nil {
		return err
	}
	writeErr := writeCleanupResults(out, results.processes, results.containers)
	return operationError("writing cleanup results", writeErr)
}

type cleanupResults struct {
	processes  []cleanup.Result
	containers []docker.Result
}

func (a application) collectCleanupResults(
	ctx context.Context,
	cfg *config.Config,
	options cleanupOptions,
) (cleanupResults, error) {
	if err := cfg.Reload(); err != nil {
		return cleanupResults{}, err
	}
	log, err := a.deps.newAudit()
	if err != nil {
		return cleanupResults{}, operationError("opening audit store", err)
	}
	return a.collectAuditedCleanup(ctx, cfg, options, log)
}

func (a application) collectAuditedCleanup(
	ctx context.Context,
	cfg *config.Config,
	options cleanupOptions,
	log auditStore,
) (cleanupResults, error) {
	processResults, err := a.runProcessCleanup(ctx, cfg, options, log)
	if err != nil {
		return cleanupResults{}, operationError("cleaning processes", err)
	}
	containerResults, err := a.runDockerCleanup(ctx, log, options)
	results := cleanupResults{processes: processResults, containers: containerResults}
	outcomes := results.outcomes()
	a.notifyCleanupOutcomes(ctx, outcomes)
	if err != nil {
		return cleanupResults{}, operationError("cleaning containers", err)
	}
	return results, nil
}

func (a application) runProcessCleanup(
	ctx context.Context,
	cfg *config.Config,
	options cleanupOptions,
	log auditStore,
) ([]cleanup.Result, error) {
	if !options.includesProcesses() {
		return nil, nil
	}
	reports, err := a.scanReports(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return cleanup.Run(ctx, reports, a.deps.newKiller(), log, options.apply)
}

func (a application) runDockerCleanup(
	ctx context.Context,
	log auditStore,
	options cleanupOptions,
) ([]docker.Result, error) {
	if !options.includesContainers() {
		return nil, nil
	}
	client := a.deps.newDocker()
	return executeDockerCleanup(ctx, client, log, options.apply)
}

func executeDockerCleanup(
	ctx context.Context,
	client docker.Client,
	log auditStore,
	apply bool,
) ([]docker.Result, error) {
	results, err := docker.Run(ctx, client, log, apply)
	if err != nil {
		if docker.IsDaemonUnavailable(err) {
			return nil, nil
		}
		return nil, operationError("running Docker cleanup", err)
	}
	return results, nil
}

func writeCleanupResults(
	out io.Writer,
	results []cleanup.Result,
	containerResults []docker.Result,
) error {
	noResults := len(results) == 0
	noContainerResults := len(containerResults) == 0
	noCleanupResults := noResults && noContainerResults
	if noCleanupResults {
		return cleanup.WriteResults(out, results)
	}
	if err := writeProcessCleanupResults(out, results); err != nil {
		return err
	}
	return docker.WriteResults(out, containerResults)
}

func writeProcessCleanupResults(out io.Writer, results []cleanup.Result) error {
	if len(results) == 0 {
		return nil
	}
	return cleanup.WriteResults(out, results)
}

func (a application) runCleanupWatch(
	ctx context.Context,
	cfg *config.Config,
	options cleanupOptions,
	out io.Writer,
) error {
	if err := a.runCleanupOnce(ctx, cfg, options, out); err != nil {
		return err
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	return a.cleanupLoop(ctx, ticker.C, cfg, options, out)
}

func (a application) cleanupLoop(
	ctx context.Context,
	ticks <-chan time.Time,
	cfg *config.Config,
	options cleanupOptions,
	out io.Writer,
) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
			if err := a.runCleanupOnce(ctx, cfg, options, out); err != nil {
				return err
			}
		}
	}
}

func (a application) runHistory() error {
	var events []audit.Event
	err := a.ui.Task(a.ctx, "Loading cleanup history", func(context.Context) error {
		log, logErr := a.deps.newAudit()
		if logErr != nil {
			return operationError("opening audit store", logErr)
		}
		var eventsErr error
		events, eventsErr = log.Events()
		return operationError("reading cleanup history", eventsErr)
	})
	if err != nil {
		return err
	}
	return operationError("writing cleanup history", audit.WriteEvents(a.out, events))
}

func (a application) runInstall(args []string) error {
	options, err := parseInstallOptionsWithOutput(args, a.ui.ErrorWriter())
	if err != nil {
		return operationError("parsing install options", err)
	}
	if !options.apply {
		return fmt.Errorf("install requires --apply to enable destructive background cleanup")
	}
	err = a.ui.Task(a.ctx, "Installing background cleanup", a.installBackground)
	if err != nil {
		return err
	}
	return a.ui.Value("installed")
}

func (a application) installBackground(ctx context.Context) error {
	if err := validateSavedIgnores(); err != nil {
		return err
	}
	manager, err := a.deps.newBackground()
	if err != nil {
		return operationError("opening background manager", err)
	}
	return operationError("installing background cleanup", manager.Install(ctx))
}

func validateSavedIgnores() error {
	store, err := config.DefaultStore()
	if err != nil {
		return err
	}
	_, err = store.Names()
	return err
}

func (a application) runEnable() error {
	err := a.ui.Task(a.ctx, "Enabling background cleanup", a.installBackground)
	if err != nil {
		return err
	}
	return a.ui.Value(
		"Background cleanup enabled. Starts at login. Open a new zsh tab to begin tracking.",
	)
}

func (a application) runDisable() error {
	err := a.ui.Task(a.ctx, "Disabling background cleanup", a.uninstallBackground)
	if err != nil {
		return err
	}
	return a.ui.Value("Background cleanup disabled. Saved ignores and history preserved.")
}

func (a application) runIgnore(command string, args []string) error {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(a.ui.ErrorWriter())
	var list bool
	if command == "ignore" {
		defaultList := false
		flags.BoolVar(&list, "list", defaultList, "List saved process-name ignores")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	return a.changeIgnores(command, flags.Args(), list)
}

func (a application) changeIgnores(command string, names []string, list bool) error {
	if err := validateIgnoreArguments(names, list); err != nil {
		return err
	}
	store, err := config.DefaultStore()
	if err != nil {
		return err
	}
	if list {
		return a.listIgnores(store)
	}
	if err := updateIgnores(store, command, names); err != nil {
		return err
	}
	return a.ui.Value("Saved ignores updated. Running cleanup loads them before its next pass.")
}

func validateIgnoreArguments(names []string, list bool) error {
	hasNames := len(names) > 0
	if hasNames == list {
		return fmt.Errorf("provide process names, or use ignore --list without names")
	}
	return nil
}

func updateIgnores(store *config.Store, command string, names []string) error {
	if command == "unignore" {
		return store.Remove(names)
	}
	return store.Add(names)
}

func (a application) listIgnores(store *config.Store) error {
	names, err := store.Names()
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return a.ui.Value("No saved ignores. Built-in protections still apply.")
	}
	return a.ui.Value(strings.Join(names, "\n"))
}

func (a application) runUninstall() error {
	err := a.ui.Task(a.ctx, "Uninstalling background cleanup", a.uninstallBackground)
	if err != nil {
		return err
	}
	return a.ui.Value("uninstalled")
}

func (a application) uninstallBackground(ctx context.Context) error {
	manager, err := a.deps.newBackground()
	if err != nil {
		return operationError("opening background manager", err)
	}
	return operationError("uninstalling background cleanup", manager.Uninstall(ctx))
}

func (a application) runStatus() error {
	var status string
	err := a.ui.Task(a.ctx, "Checking background cleanup", func(ctx context.Context) error {
		var statusErr error
		status, statusErr = a.diagnosticServiceStatus(ctx)
		return operationError("reading background status", statusErr)
	})
	if err != nil {
		return err
	}
	return a.ui.Value(status)
}

func (a application) runShellCheck() error {
	ctx, cancel := context.WithTimeout(a.ctx, time.Second)
	defer cancel()
	manager, err := a.deps.newBackground()
	if err != nil {
		return operationError("opening background manager", err)
	}
	state, err := manager.Activity(ctx)
	if err != nil {
		return operationError("checking background cleanup", err)
	}
	if state != "active" {
		return fmt.Errorf("background cleanup is not running")
	}
	return nil
}

func (a application) runObs() error {
	input, err := a.loadObsInput(a.ctx)
	if err != nil {
		return err
	}
	return writeObs(a.out, input)
}

func (a application) loadObsInput(ctx context.Context) (obsInput, error) {
	serviceStatus, err := a.diagnosticServiceStatus(ctx)
	if err != nil {
		return obsInput{}, operationError("reading background status", err)
	}
	store, err := a.deps.newLifecycle()
	if err != nil {
		return obsInput{}, operationError("opening lifecycle store", err)
	}
	return readObsInput(store, serviceStatus)
}

func readObsInput(store lifecycleStore, serviceStatus string) (obsInput, error) {
	state, err := store.LoadState()
	if err != nil {
		return obsInput{}, operationError("reading lifecycle state", err)
	}
	events, err := store.Events()
	if err != nil {
		return obsInput{}, operationError("reading lifecycle events", err)
	}
	return obsInput{state: state, serviceStatus: serviceStatus, eventCount: len(events)}, nil
}

func writeObs(out io.Writer, input obsInput) error {
	counts := sessionCounts(input.state)
	if _, err := fmt.Fprintf(out, "daemon: %s\n", input.serviceStatus); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(
		out,
		"sessions: %d active, %d ended\n",
		counts.active,
		counts.ended,
	); err != nil {
		return err
	}
	return writeObsTail(out, input)
}

func writeObsTail(out io.Writer, input obsInput) error {
	state := input.state
	if _, err := fmt.Fprintf(out, "managed processes: %d\n", len(state.Processes)); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "lifecycle events: %d\n", input.eventCount); err != nil {
		return err
	}
	return writeOptionalObs(out, state)
}

func writePresenceCounts(out io.Writer, state lifecycle.State) error {
	if err := writePresenceCount(out, "tabs", state.Tabs); err != nil {
		return err
	}
	if err := writePresenceCount(out, "windows", state.Windows); err != nil {
		return err
	}
	if err := writePresenceCount(out, "agent sessions", state.AgentSessions); err != nil {
		return err
	}
	return writePresenceCount(out, "user sessions", state.UserSessions)
}

func writePresenceCount(
	out io.Writer,
	label string,
	presences map[string]lifecycle.Presence,
) error {
	counts := presenceCounts(presences)
	_, err := fmt.Fprintf(out, "%s: %d active, %d ended\n", label, counts.active, counts.ended)
	return err
}

func writeOptionalObs(out io.Writer, state lifecycle.State) error {
	if err := writePresenceCounts(out, state); err != nil {
		return err
	}
	if !state.Daemon.LastTickAt.IsZero() {
		if err := writeObsTime(out, "last tick", state.Daemon.LastTickAt); err != nil {
			return err
		}
	}
	return writeObsStrings(out, state)
}

func writeObsTime(out io.Writer, label string, value time.Time) error {
	_, err := fmt.Fprintf(out, "%s: %s\n", label, value.Format(time.RFC3339))
	return err
}

func writeObsStrings(out io.Writer, state lifecycle.State) error {
	if state.LastDecision != "" {
		if _, err := fmt.Fprintf(out, "last decision: %s\n", state.LastDecision); err != nil {
			return err
		}
	}
	if state.LastError == "" {
		return nil
	}
	_, err := fmt.Fprintf(out, "last error: %s\n", state.LastError)
	return err
}

func sessionCounts(state lifecycle.State) sessionCount {
	counts := sessionCount{}
	for _, session := range state.Sessions {
		activeSession := session.Exists && session.Active
		if activeSession {
			counts.active++
		}
		if !session.EndedAt.IsZero() {
			counts.ended++
		}
	}
	return counts
}

func presenceCounts(presences map[string]lifecycle.Presence) sessionCount {
	counts := sessionCount{}
	for _, presence := range presences {
		if presence.Active {
			counts.active++
		}
		if !presence.EndedAt.IsZero() {
			counts.ended++
		}
	}
	return counts
}

type obsInput struct {
	state         lifecycle.State
	serviceStatus string
	eventCount    int
}

type sessionCount struct {
	active int
	ended  int
}

func (a application) runDoctor() error {
	serviceStatus, serviceErr := a.diagnosticServiceStatus(a.ctx)
	auditEvents, auditErr := a.diagnosticAuditEvents()
	input := dx.DoctorInput{
		Version:         displayVersion(),
		ServiceStatus:   serviceStatus,
		ServiceErr:      serviceErr,
		DockerAvailable: a.deps.newDocker().Available(),
		AuditEvents:     auditEvents,
		AuditErr:        auditErr,
		AuditOverride:   os.Getenv("PK_AUDIT_PATH") != "",
	}
	return operationError(
		"writing diagnostics",
		dx.WriteDoctorReport(a.out, dx.NewDoctorReport(input)),
	)
}

func (a application) diagnosticServiceStatus(ctx context.Context) (string, error) {
	manager, err := a.deps.newBackground()
	if err != nil {
		return "", operationError("opening background manager", err)
	}
	return manager.Status(ctx)
}

func (a application) diagnosticAuditEvents() (int, error) {
	log, err := a.deps.newAudit()
	if err != nil {
		return 0, err
	}
	events, err := log.Events()
	return len(events), err
}

func (a application) scanReports(
	ctx context.Context,
	cfg *config.Config,
) ([]cleanup.Report, error) {
	lister := a.deps.newLister()
	scanner := a.deps.newScanner(cfg, lister)
	return scanner.Scan(ctx)
}

func cleanupConfigWithOutput(
	args []string,
	output io.Writer,
) (*config.Config, cleanupOptions, error) {
	var options cleanupOptions
	var scope string
	register := func(flags *flag.FlagSet) { registerCleanupFlags(flags, &options, &scope) }
	cfg, err := config.ParseArgsWithOutput("cleanup", args, output, register)
	if err != nil {
		return nil, cleanupOptions{}, err
	}
	options.scope, err = parseCleanupScope(scope)
	if err != nil {
		return nil, cleanupOptions{}, err
	}
	return cfg, options, nil
}

func registerCleanupFlags(flags *flag.FlagSet, options *cleanupOptions, scope *string) {
	flags.BoolVar(&options.apply, "apply", defaultApply, "Kill cleanup targets")
	flags.BoolVar(&options.watch, "watch", defaultWatch, "Run cleanup on interval")
	flags.StringVar(
		scope,
		"scope",
		string(cleanupScopeAll),
		"Cleanup scope: all, processes, or containers",
	)
}

func parseCleanupScope(value string) (cleanupScope, error) {
	scope := cleanupScope(value)
	switch scope {
	case cleanupScopeAll, cleanupScopeProcesses, cleanupScopeContainers:
		return scope, nil
	default:
		return "", fmt.Errorf("invalid cleanup scope %q", value)
	}
}

func (o cleanupOptions) includesProcesses() bool {
	return o.scope != cleanupScopeContainers
}

func (o cleanupOptions) includesContainers() bool {
	return o.scope != cleanupScopeProcesses
}

func monitorConfigWithOutput(
	args []string,
	output io.Writer,
) (*config.Config, monitorOptions, error) {
	var options monitorOptions
	cfg, err := config.ParseArgsWithOutput("monitor", args, output, func(flags *flag.FlagSet) {
		flags.BoolVar(
			&options.apply,
			"apply",
			defaultApply,
			"Terminate processes after the grace period",
		)
	})
	if err != nil {
		return nil, monitorOptions{}, err
	}
	return cfg, options, nil
}

func parseInstallOptionsWithOutput(
	args []string,
	output io.Writer,
) (installOptions, error) {
	var options installOptions
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.BoolVar(&options.apply, "apply", defaultApply, "Enable destructive background cleanup")
	if err := parseCommandFlags(flags, args); err != nil {
		return installOptions{}, err
	}
	return options, nil
}

func (a application) runDaemon(args []string) error {
	cfg, err := config.ParseArgsWithOutput("__daemon", args, a.ui.ErrorWriter(), nil)
	if err != nil {
		return operationError("parsing daemon options", err)
	}
	store, log, err := a.daemonStores(cfg)
	if err != nil {
		return err
	}
	return a.newDaemon(cfg, store, log).Run(a.ctx)
}

func (a application) daemonStores(cfg *config.Config) (lifecycleStore, auditStore, error) {
	dir := cfg.StateDir()
	if dir == "" {
		return a.defaultDaemonStores()
	}
	path := os.Getenv("PK_AUDIT_PATH")
	if path == "" {
		path = filepath.Join(dir, "events.jsonl")
	}
	return lifecycle.NewStore(dir), audit.New(path), nil
}

func (a application) defaultDaemonStores() (lifecycleStore, auditStore, error) {
	store, err := a.deps.newLifecycle()
	if err != nil {
		return nil, nil, operationError("opening lifecycle store", err)
	}
	log, err := a.deps.newAudit()
	if err != nil {
		return nil, nil, operationError("opening audit store", err)
	}
	return store, log, nil
}

func (a application) newDaemon(
	cfg *config.Config,
	store lifecycle.StateStore,
	log lifecycle.Audit,
) commandRunner {
	if a.deps.newDaemon != nil {
		return a.deps.newDaemon(cfg, store, log)
	}
	lister := a.deps.newDaemonLister()
	processKiller := a.deps.newKiller()
	options := lifecycle.RunnerOptions{
		AfterCleanup: a.notifyCleanupOutcomes,
	}
	return lifecycle.NewRunner(cfg, lister, processKiller, store, log, options)
}

func (a application) runSessionID() error {
	id, err := lifecycle.NewEventID()
	if err != nil {
		return err
	}
	return a.ui.Value(id)
}

func (a application) runSession(args []string) error {
	event, err := parseSessionEvent(args, a.ui.ErrorWriter())
	if err != nil {
		return operationError("parsing lifecycle event", err)
	}
	event, err = a.hydrateSessionEvent(event)
	if err != nil {
		return operationError("reading lifecycle identity", err)
	}
	store, err := a.deps.newLifecycle()
	if err != nil {
		return operationError("opening lifecycle store", err)
	}
	return operationError("recording lifecycle event", store.Append(event))
}

func parseSessionEvent(args []string, output io.Writer) (lifecycle.Event, error) {
	event, err := newSessionEvent()
	if err != nil {
		return lifecycle.Event{}, err
	}
	var pids sessionPIDs
	flags := sessionFlagSet(output)
	registerSessionFlags(flags, &event, &pids)
	if err := parseCommandFlags(flags, args); err != nil {
		return lifecycle.Event{}, err
	}
	if err := applySessionPIDs(&event, pids); err != nil {
		return lifecycle.Event{}, err
	}
	return event, nil
}

func parseCommandFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("%s does not accept positional arguments: %q", flags.Name(), flags.Args())
	}
	return nil
}

func sessionFlagSet(output io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("__session", flag.ContinueOnError)
	flags.SetOutput(output)
	return flags
}

func newSessionEvent() (lifecycle.Event, error) {
	eventID, err := lifecycle.NewEventID()
	if err != nil {
		return lifecycle.Event{}, err
	}
	return lifecycle.Event{
		Version:    lifecycle.Version,
		EventID:    eventID,
		ObservedAt: time.Now(),
		Source:     "cli",
	}, nil
}

func registerSessionFlags(
	flags *flag.FlagSet,
	event *lifecycle.Event,
	pids *sessionPIDs,
) {
	registerSessionIdentityFlags(flags, event)
	registerSessionProcessFlags(flags, event, pids)
	registerExitCodeFlag(flags, event)
}

func registerSessionIdentityFlags(flags *flag.FlagSet, event *lifecycle.Event) {
	flags.StringVar(&event.Kind, "kind", "", "Lifecycle event kind")
	flags.StringVar(&event.Source, "source", "cli", "Lifecycle event source")
	flags.StringVar(&event.TerminalSessionID, "terminal-session-id", "", "Terminal session id")
	flags.StringVar(&event.AgentSessionID, "agent-session-id", "", "Agent session id")
	flags.StringVar(&event.UserSessionID, "user-session-id", "", "User session id")
	flags.StringVar(&event.WindowID, "window-id", "", "Window id")
	flags.StringVar(&event.TabID, "tab-id", "", "Tab id")
}

func registerSessionProcessFlags(
	flags *flag.FlagSet,
	event *lifecycle.Event,
	pids *sessionPIDs,
) {
	flags.Int64Var(&pids.shellPID, "shell-pid", 0, "Shell pid")
	flags.Int64Var(&event.ShellCreateTime, "shell-create-time", 0, "Shell create time")
	flags.Int64Var(&pids.parentPID, "parent-pid", 0, "Parent pid")
	flags.Int64Var(&pids.processPID, "process-pid", 0, "Process pid")
	flags.Int64Var(&event.ProcessCreateTime, "process-create-time", 0, "Process create time")
	flags.StringVar(&event.TTY, "tty", "", "TTY")
	flags.StringVar(&event.Cwd, "cwd", "", "Working directory")
	flags.StringVar(&event.CommandHash, "command-hash", "", "Command hash")
}

func registerExitCodeFlag(flags *flag.FlagSet, event *lifecycle.Event) {
	flags.Func("exit-code", "Exit code", func(value string) error {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		event.ExitCode = &parsed
		return nil
	})
}

func applySessionPIDs(event *lifecycle.Event, pids sessionPIDs) error {
	shellPID, err := int32PID(pids.shellPID, "shell pid")
	if err != nil {
		return err
	}
	parentPID, err := int32PID(pids.parentPID, "parent pid")
	if err != nil {
		return err
	}
	processPID, err := int32PID(pids.processPID, "process pid")
	if err != nil {
		return err
	}
	event.ShellPID = shellPID
	event.ParentPID = parentPID
	event.ProcessPID = processPID
	return nil
}

func int32PID(pid int64, name string) (int32, error) {
	belowZero := pid < 0
	aboveMax := pid > math.MaxInt32
	invalidPID := belowZero || aboveMax
	if invalidPID {
		return 0, fmt.Errorf("%s out of range: %d", name, pid)
	}
	return int32(pid), nil // #nosec G115 -- bounds checked before conversion.
}

func (a application) hydrateSessionEvent(event lifecycle.Event) (lifecycle.Event, error) {
	needsCreateTime := event.ShellPID > 0 && event.ShellCreateTime == 0
	if !needsCreateTime {
		return event, nil
	}
	createTime, err := a.deps.readCreateTime(a.ctx, event.ShellPID)
	if err != nil {
		return lifecycle.Event{}, err
	}
	event.ShellCreateTime = createTime
	return event, nil
}

type sessionPIDs struct {
	shellPID   int64
	parentPID  int64
	processPID int64
}

func parseGlobalOptions(args []string) ([]string, globalOptions, error) {
	options := globalOptions{color: dx.ColorAuto}
	commandArgs := make([]string, 0, len(args))
	for len(args) > 0 {
		if args[0] == "--" {
			return append(commandArgs, args...), options, nil
		}
		consumed, err := parseColorOption(args, &options)
		if err != nil {
			return nil, options, err
		}
		if consumed == 0 {
			commandArgs = append(commandArgs, args[0])
			consumed = 1
		}
		args = args[consumed:]
	}
	return commandArgs, options, nil
}

func parseColorOption(args []string, options *globalOptions) (int, error) {
	value, found := strings.CutPrefix(args[0], "--color=")
	if found {
		return 1, options.setColor(value)
	}
	if args[0] != "--color" {
		return 0, nil
	}
	if len(args) < 2 {
		return 0, fmt.Errorf("--color requires auto, always, or never")
	}
	return 2, options.setColor(args[1])
}

func (o *globalOptions) setColor(value string) error {
	mode, err := dx.ParseColorMode(value)
	if err != nil {
		return err
	}
	o.color = mode
	return nil
}

func cleanupTaskLabel(apply bool) string {
	if apply {
		return "Applying cleanup"
	}
	return "Previewing cleanup"
}

func operationError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func splitCommand(args []string) (string, []string) {
	args = trimSeparator(args)
	if len(args) == 0 {
		return "", args
	}
	return args[0], args[1:]
}

func trimSeparator(args []string) []string {
	if len(args) == 0 {
		return args
	}
	if args[0] == "--" {
		return args[1:]
	}
	return args
}

func (a application) handleSignals(cancel context.CancelFunc) func() {
	sigCh := make(chan os.Signal, 1)
	a.deps.notifySignalFunc(sigCh, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	var once sync.Once
	restore := func() {
		once.Do(func() {
			a.deps.stopSignalFunc(sigCh)
			a.deps.resetSignalsFunc(syscall.SIGINT, syscall.SIGTERM)
			close(done)
		})
	}
	go waitForSignal(sigCh, done, restore, cancel)
	return restore
}

func waitForSignal(
	sigCh <-chan os.Signal,
	done <-chan struct{},
	restore func(),
	cancel context.CancelFunc,
) {
	select {
	case <-sigCh:
		restore()
		cancel()
	case <-done:
	}
}

func (a application) newMonitor(
	cfg *config.Config,
	options monitorOptions,
	logger *slog.Logger,
) commandRunner {
	if a.deps.newRunner != nil {
		return a.deps.newRunner(cfg, options, logger)
	}
	lister := a.deps.newLister()
	processKiller := a.deps.newKiller()
	monitorConfig := cleanup.MonitorOptions{
		Apply:  options.apply,
		Logger: logger,
	}
	return cleanup.NewMonitor(cfg, lister, processKiller, a.notifyKilled, monitorConfig)
}

func (results cleanupResults) outcomes() audit.Outcomes {
	var outcomes audit.Outcomes
	for _, result := range results.processes {
		if result.Applied {
			recordCleanupOutcome(&outcomes.Processes, result.Error)
		}
	}
	for _, result := range results.containers {
		if result.Applied {
			recordCleanupOutcome(&outcomes.Containers, result.Error)
		}
	}
	return outcomes
}

func recordCleanupOutcome(counts *audit.Counts, errorText string) {
	if errorText != "" {
		counts.Failures++
		return
	}
	counts.Successes++
}

func (a application) notifyCleanupOutcomes(ctx context.Context, outcomes audit.Outcomes) {
	message := cleanupNotificationMessage(outcomes)
	if message == "" {
		return
	}
	if err := a.deps.send(ctx, "pk", message); err != nil {
		a.ui.Logger().Warn("Cleanup notification failed", "error", err)
	}
}

func cleanupNotificationMessage(outcomes audit.Outcomes) string {
	p, c := outcomes.Processes, outcomes.Containers
	processes := cleanupPart(p.Successes, "process", "processes", "Stopped %d leftover %s.")
	containers := cleanupPart(c.Successes, "container", "containers", "Stopped %d %s.")
	failed := p.Failures + c.Failures
	failures := cleanupPart(failed, "cleanup", "cleanups", "%d %s failed.")
	var parts []string
	for _, part := range []string{processes, containers, failures} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " ")
}

func cleanupPart(count int, singular, plural, format string) string {
	if count == 0 {
		return ""
	}
	noun := plural
	if count == 1 {
		noun = singular
	}
	return fmt.Sprintf(format, count, noun)
}

func (a application) notifyKilled(name string, pid int32) error {
	msg := fmt.Sprintf("Killed %s (PID %d)", name, pid)
	return operationError("sending kill notification", a.deps.send(a.ctx, "pk", msg))
}

func (a application) exitOnError(err error) {
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}

	a.ui.Logger().Error("pk error", "error", err)
	a.ui.Logger().Info("Run pk doctor to create a shareable diagnostic report")
	a.deps.exitFunc(commandExitCode(err))
}

func commandExitCode(err error) int {
	var usage historyUsageError
	if errors.As(err, &usage) {
		return 2
	}
	return 1
}

func isVersionCommand(args []string) bool {
	if len(args) != 1 {
		return false
	}
	isVersionFlag := args[0] == "--version"
	isVersionSubcommand := args[0] == "version"
	return isVersionFlag || isVersionSubcommand
}
