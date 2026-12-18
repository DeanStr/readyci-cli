package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/config"
	"github.com/DeanStr/readyci-cli/pkg/preflightapi"
	"github.com/DeanStr/readyci-cli/pkg/syncbundle"
	"github.com/DeanStr/readyci-cli/pkg/verificationplan"
)

var version = "0.1.0-dev"

const (
	publicDefaultAPIURL      = "https://api.readyci.com"
	defaultRunTimeoutSeconds = 20 * 60
)

func defaultAPIURL() string {
	return publicDefaultAPIURL
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		var exitErr exitCodeError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.code)
		}
		os.Exit(renderCLIError(os.Args[1:], err))
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		if len(args) == 2 && args[1] == "--all" {
			printFullUsage()
			return nil
		}
		printUsage()
		return nil
	}

	switch args[0] {
	case "setup":
		return setupCommand(args[1:])
	case "login":
		return loginCommand(args[1:])
	case "auth":
		return authCommand(args[1:])
	case "config":
		return configCommand(args[1:])
	case "plan":
		return planCommand(args[1:])
	case "import":
		return importCommand(args[1:])
	case "sync":
		return syncCommand(args[1:])
	case "doctor":
		return doctorCommand(args[1:])
	case "usage":
		return usageCommand(args[1:])
	case "feedback":
		return feedbackCommand(args[1:])
	case "project":
		return projectCommand(args[1:])
	case "secrets":
		return secretsCommand(args[1:])
	case "run":
		return runCommand(args[1:])
	case "check":
		return checkCommand(args[1:])
	case "affected":
		return affectedCommand(args[1:])
	case "warm":
		return warmCommand(args[1:])
	case "runs":
		return runsCommand(args[1:])
	case "groups":
		return groupsCommand(args[1:])
	case "verify":
		return verificationCommand(args[1:])
	case "sessions":
		return sessionsCommand(args[1:])
	case "agent":
		return agentCommand(args[1:])
	case "artifacts":
		return artifactsCommand(args[1:])
	case "fixtures":
		return fixturesCommand(args[1:])
	case "cache":
		return cacheCommand(args[1:])
	case "admin":
		return adminCommand(args[1:])
	case "version":
		fmt.Println(version)
		return nil
	default:
		printUsage()
		return cliConfigError(fmt.Sprintf("unknown command %q", args[0]), nil)
	}
}

type runCommandFlags struct {
	requestSecrets     *bool
	apiURL             *string
	apiToken           *string
	projectID          *string
	region             *string
	runnerSizeOverride *string
	timeoutOverride    *string
	changes            *string
	networkMode        *string
	networkAllowlist   *string
	docker             *bool
	keepFailed         *bool
	concurrencyGroup   *string
	concurrencyLimit   *int
	retryCount         *int
	jsonOutput         *bool
	detach             *bool
	openRun            *bool
	dashboardURL       *string
	cachePaths         stringSliceFlag
}

func newRunCommandFlags() (*flag.FlagSet, *runCommandFlags) {
	flags := &runCommandFlags{}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	flags.apiURL, flags.apiToken = apiFlags(fs)
	flags.projectID = fs.String("project", envDefault("READYCI_PROJECT_ID", ""), "project id")
	flags.region = fs.String("region", envDefault("READYCI_REGION", ""), "runner region/location")
	flags.runnerSizeOverride = fs.String("runner-size", envDefault("READYCI_RUNNER_SIZE", ""), "runner size: small, standard, large, or xlarge")
	flags.timeoutOverride = fs.String("timeout", envDefault("READYCI_TIMEOUT", ""), "run timeout, such as 20m, 1h, or seconds")
	flags.changes = fs.String("changes", "working", "changed-file mode: working, staged, or all")
	flags.networkMode = fs.String("network-mode", envDefault("READYCI_NETWORK_MODE", ""), "network mode: none, default, or allowlist")
	flags.networkAllowlist = fs.String("network-allowlist", envDefault("READYCI_NETWORK_ALLOWLIST", ""), "comma-separated hosts/IPs for --network-mode allowlist")
	flags.docker = fs.Bool("docker", false, "request Docker/Testcontainers support inside the runner")
	flags.keepFailed = fs.Bool("keep-failed", false, "retain failed workspace archive in the persistent cache")
	flags.concurrencyGroup = fs.String("concurrency-group", "", "serialize runs in this per-project concurrency group")
	flags.concurrencyLimit = fs.Int("concurrency-limit", 0, "max active runs in --concurrency-group; defaults to 1 when group is set")
	flags.retryCount = fs.Int("retry", 0, "retry failed commands this many times")
	flags.requestSecrets = fs.Bool("request-secrets", false, "request authorized project secrets for this command")
	flags.jsonOutput = fs.Bool("json", false, "print the job, attempts, selection, and timings as JSON")
	flags.detach = fs.Bool("detach", false, "create and upload the run without waiting for completion")
	flags.openRun = fs.Bool("open", false, "open the dashboard run detail after creation")
	flags.dashboardURL = fs.String("dashboard-url", envDefault("READYCI_DASHBOARD_URL", ""), "Ready CI dashboard URL for --open")
	fs.Var(&flags.cachePaths, "cache-path", "workspace or home-relative path to back with the persistent cache; repeatable")
	return fs, flags
}

func runCommand(args []string) error {
	fs, flags := newRunCommandFlags()
	if err := fs.Parse(args); err != nil {
		return cliConfigError(err.Error(), err)
	}
	if fs.NArg() == 0 {
		return cliConfigError("usage: readyci run [--api-url URL] [--runner-size SIZE] [--timeout DURATION] [--detach] <command>", nil)
	}
	cfg, _, err := config.LoadProjectConfig(".")
	if err != nil {
		return err
	}
	runtime, err := flags.runtimeOverrides(fs)
	if err != nil {
		return cliConfigError(err.Error(), err)
	}
	plan, err := resolveLiteralRunPlan(cfg, commandFromArgs(fs.Args()), checkResolveOptions{
		APIURL: *flags.apiURL, ProjectID: *flags.projectID, Changes: *flags.changes, RequestSecrets: *flags.requestSecrets,
		RetryCount: *flags.retryCount, RetryProvided: flagProvided(fs, "retry"),
		KeepFailed: *flags.keepFailed, CachePaths: flags.cachePaths, Open: *flags.openRun, DashboardURL: *flags.dashboardURL,
	}, runtime)
	if err != nil {
		return err
	}
	token, err := effectiveAPIToken(*flags.apiURL, *flags.apiToken)
	if err != nil {
		return err
	}
	plan.Options.APIToken = token
	plan.Options.Detach = *flags.detach
	return executeSessionPlans([]checkRunPlan{plan}, nil, token, *flags.jsonOutput)
}

// runtimeOverrides captures a caller's overrides before applying checkout defaults.
// A flag with an empty value clears its environment default and must survive replay.
func (f runCommandFlags) runtimeOverrides(fs *flag.FlagSet) (preflightapi.LiteralRuntimeOptions, error) {
	optionalString := func(name, value string) *string {
		if flagProvided(fs, name) || value != "" {
			return &value
		}
		return nil
	}
	runtime := preflightapi.LiteralRuntimeOptions{
		Region:      optionalString("region", strings.TrimSpace(*f.region)),
		RunnerSize:  optionalString("runner-size", strings.TrimSpace(*f.runnerSizeOverride)),
		NetworkMode: optionalString("network-mode", *f.networkMode),
	}
	if timeout := optionalString("timeout", strings.TrimSpace(*f.timeoutOverride)); timeout != nil {
		seconds, err := parseTimeoutSeconds(0, *timeout)
		if err != nil {
			return runtime, err
		}
		runtime.TimeoutSeconds = &seconds
	}
	if list := splitCSV(*f.networkAllowlist); flagProvided(fs, "network-allowlist") || len(list) > 0 {
		explicit := append([]string{}, list...)
		runtime.NetworkAllowlist = &explicit
	}
	if flagProvided(fs, "docker") {
		runtime.Docker = f.docker
	}
	if flagProvided(fs, "concurrency-group") {
		runtime.ConcurrencyGroup = f.concurrencyGroup
	}
	if flagProvided(fs, "concurrency-limit") {
		runtime.ConcurrencyLimit = f.concurrencyLimit
	}
	return runtime, nil
}

// Both a new literal run and a rerun resolve the current project defaults
// without consulting any named check or requesting dependency preparation.
func resolveLiteralRunPlan(cfg config.ProjectConfig, command string, opts checkResolveOptions, runtime preflightapi.LiteralRuntimeOptions) (checkRunPlan, error) {
	// A direct runs API call did not inherit checkout execution settings. Only
	// source selection belongs to the current checkout when replaying it.
	if standalone := runtime.Standalone; standalone != nil {
		cfg = config.ProjectConfig{
			ProjectID: cfg.ProjectID, Sync: cfg.Sync, Image: standalone.Image, CacheMode: standalone.CacheMode,
			Artifacts: config.ArtifactConfig{Paths: standalone.ArtifactPaths},
			Cache:     config.CacheConfig{Size: strconv.FormatInt(standalone.CacheLaneSizeBytes, 10)},
		}
	}
	effectiveRegion := cfg.Region
	if runtime.Region != nil && *runtime.Region != "" {
		effectiveRegion = *runtime.Region
	}
	if err := preflightapi.ValidateRegion(effectiveRegion); err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	effectiveNetworkMode := cfg.Network.Mode
	if runtime.NetworkMode != nil && *runtime.NetworkMode != "" {
		effectiveNetworkMode = *runtime.NetworkMode
	}
	if effectiveNetworkMode == "" {
		effectiveNetworkMode = preflightapi.DefaultNetworkMode
	}
	if err := validateNetworkMode(effectiveNetworkMode); err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	effectiveDocker := boolValue(cfg.Resources.Default.Docker)
	if runtime.Docker != nil {
		effectiveDocker = *runtime.Docker
	}
	networkModeExplicit := runtime.NetworkMode != nil || cfg.Network.Mode != ""
	effectiveNetworkMode, err := effectiveRunNetworkMode(effectiveNetworkMode, effectiveDocker, networkModeExplicit)
	if err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	var allowlist []string
	if runtime.NetworkAllowlist != nil {
		allowlist = *runtime.NetworkAllowlist
	} else if effectiveNetworkMode == "allowlist" {
		allowlist = append([]string(nil), cfg.Network.Allowlist...)
	}
	allowlist, err = verificationplan.NormalizeRunNetworkAllowlist(effectiveNetworkMode, allowlist)
	if err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}

	if runtime.NetworkAllowlist != nil {
		runtime.NetworkAllowlist = &allowlist
	}

	runnerSize := cfg.RunnerSize
	if cfg.Resources.Default.Size != "" {
		runnerSize = cfg.Resources.Default.Size
	}
	if runtime.RunnerSize != nil && *runtime.RunnerSize != "" {
		runnerSize = *runtime.RunnerSize
	}
	if err := validateRunnerSize(runnerSize); err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	timeoutText := defaultString(cfg.Resources.Default.Timeout, cfg.Timeout)
	if runtime.TimeoutSeconds != nil && *runtime.TimeoutSeconds != 0 {
		timeoutText = strconv.Itoa(*runtime.TimeoutSeconds)
	}
	timeoutSeconds, err := parseTimeoutSeconds(cfg.TimeoutSeconds, timeoutText)
	if err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	cachePathValues := append([]string(nil), cfg.Cache.Paths...)
	cachePathValues = append(cachePathValues, opts.CachePaths...)
	cacheKeyFiles := append([]string(nil), cfg.Cache.KeyFiles...)
	cacheLaneSizeBytes, err := parseByteSize(cfg.Cache.Size)
	if err != nil {
		return checkRunPlan{}, cliConfigError(fmt.Sprintf("cache.size: %v", err), err)
	}
	cacheMode, err := normalizeCacheMode(projectCacheMode(cfg))
	if err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	cacheLaneSizeBytes = cacheLaneSizeForMode(cacheMode, cacheLaneSizeBytes)
	effectiveConcurrencyGroup, effectiveConcurrencyLimit, err := effectiveProjectConcurrency(cfg)
	if err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	effectiveConcurrencyGroup, effectiveConcurrencyLimit, err = preflightapi.ResolveConcurrencyOverrides(effectiveConcurrencyGroup, effectiveConcurrencyLimit, runtime.ConcurrencyGroup, runtime.ConcurrencyLimit)
	if err != nil {
		return checkRunPlan{}, cliConfigError(err.Error(), err)
	}
	options := remoteRunOptions{
		EnvironmentRequirements: preflightapi.CloneEnvironmentRequirements(cfg.EnvironmentRequirements),
		APIURL:                  opts.APIURL,
		SecretsRequested:        boolPtr(opts.RequestSecrets),
		ProjectID:               defaultString(opts.ProjectID, cfg.ProjectID),
		Region:                  effectiveRegion,
		Command:                 command,
		Image:                   cfg.Image,
		ConcurrencyGroup:        effectiveConcurrencyGroup,
		ConcurrencyLimit:        effectiveConcurrencyLimit,
		RunnerSize:              runnerSize,
		TimeoutSeconds:          timeoutSeconds,
		CacheMode:               cacheMode,
		CacheLaneSizeBytes:      cacheLaneSizeBytes,
		ArtifactPaths:           append([]string(nil), cfg.Artifacts.Paths...),
		NetworkMode:             effectiveNetworkMode,
		NetworkAllowlist:        allowlist,
		Docker:                  effectiveDocker,
		ChangeMode:              opts.Changes,
		SyncGitDescribe:         cfg.Sync.GitDescribe,
		SyncExclude:             append([]string(nil), cfg.Sync.Exclude...), SyncReviewedFixtures: append([]syncbundle.ReviewedFixture(nil), cfg.Sync.ReviewedFixtures...),
		IncludeUntracked: cfg.Sync.IncludeUntracked,
		CachePaths:       cachePathValues,
		CacheKeyFiles:    cacheKeyFiles,
		KeepFailed:       opts.KeepFailed,
		Open:             opts.Open,
		DashboardURL:     opts.DashboardURL,
	}
	return checkRunPlan{
		Name: "command", Options: options, Retries: literalCommandRetries(opts.RetryCount, opts.RetryProvided), RetryProvided: opts.RetryProvided,
		LiteralRunOptions: &preflightapi.LiteralRunOptions{CachePaths: opts.CachePaths, KeepFailed: opts.KeepFailed, Runtime: &runtime},
	}, nil
}
