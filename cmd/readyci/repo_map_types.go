package main

type repoMapReport struct {
	Status          string               `json:"status"`
	ConfigPath      string               `json:"config_path,omitempty"`
	Inferred        bool                 `json:"inferred,omitempty"`
	ProjectID       string               `json:"project_id,omitempty"`
	Checks          []string             `json:"checks,omitempty"`
	Signals         []repoMapSignal      `json:"signals,omitempty"`
	CheckReferences []repoCheckReference `json:"check_references,omitempty"`
	MakeReferences  []repoMakeReference  `json:"make_references,omitempty"`
	UndefinedChecks []repoUndefinedCheck `json:"undefined_checks,omitempty"`
	UndefinedMake   []repoUndefinedMake  `json:"undefined_make_targets,omitempty"`
	Unreferenced    []string             `json:"unreferenced_checks,omitempty"`
	Make            repoMakeMap          `json:"make,omitempty"`
	GitHubActions   repoGitHubActionsMap `json:"github_actions,omitempty"`
	GoModules       []repoGoModuleMap    `json:"go_modules,omitempty"`
	Cargo           *repoCargoMap        `json:"cargo,omitempty"`
	NodePackages    []repoNodePackageMap `json:"node_packages,omitempty"`
	OpenAPI         []repoOpenAPIMap     `json:"openapi,omitempty"`
	OpsPaths        []string             `json:"ops_paths,omitempty"`
	ShellPaths      []string             `json:"shell_paths,omitempty"`
	Warnings        []string             `json:"warnings,omitempty"`
}

type repoMapSignal struct {
	Kind       string   `json:"kind"`
	Path       string   `json:"path,omitempty"`
	Confidence float64  `json:"confidence"`
	Evidence   []string `json:"evidence,omitempty"`
}

type repoCheckReference struct {
	Check   string `json:"check"`
	Source  string `json:"source"`
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Context string `json:"context,omitempty"`
	Archive bool   `json:"archive,omitempty"`
}

type repoMakeReference struct {
	Target  string `json:"target"`
	Dir     string `json:"dir,omitempty"`
	Source  string `json:"source"`
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Context string `json:"context,omitempty"`
	Archive bool   `json:"archive,omitempty"`
}

type repoUndefinedCheck struct {
	Check      string               `json:"check"`
	References []repoCheckReference `json:"references"`
}

type repoUndefinedMake struct {
	Target     string              `json:"target"`
	References []repoMakeReference `json:"references"`
}

type repoMakeMap struct {
	Files   []string         `json:"files,omitempty"`
	Targets []repoMakeTarget `json:"targets,omitempty"`
}

type repoMakeTarget struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Line        int    `json:"line"`
	Conditional bool   `json:"conditional,omitempty"`
}

type repoGitHubActionsMap struct {
	Workflows []repoWorkflowMap `json:"workflows,omitempty"`
}

type repoGoModuleMap struct {
	Path string `json:"path"`
}

type repoWorkflowMap struct {
	Path     string            `json:"path"`
	Jobs     []repoWorkflowJob `json:"jobs,omitempty"`
	Problems []string          `json:"problems,omitempty"`
}

type repoWorkflowJob struct {
	runsOnChange bool                  // The workflow runs on push or pull request.
	Name         string                `json:"name"`
	RunsOn       []string              `json:"runs_on,omitempty"`
	Needs        []string              `json:"needs,omitempty"`
	Commands     []string              `json:"commands,omitempty"`
	RunSteps     []repoWorkflowRunStep `json:"run_steps,omitempty"`
}

type repoWorkflowRunStep struct {
	Command          string `json:"command"`
	Line             int    `json:"line"`
	Shell            string `json:"shell,omitempty"`
	WorkingDirectory string `json:"working_directory,omitempty"`
}

type repoCargoMap struct {
	WorkspaceRoot string                `json:"workspace_root"`
	Packages      []repoCargoPackageMap `json:"packages"`
	Rules         []repoCargoRuleMap    `json:"suggested_rules,omitempty"`
}

type repoCargoPackageMap struct {
	Name       string   `json:"name"`
	Path       string   `json:"path"`
	Check      string   `json:"check"`
	Dependents []string `json:"dependents,omitempty"`
}

type repoCargoRuleMap struct {
	Paths  []string `json:"paths"`
	Checks []string `json:"checks"`
}

type repoNodePackageMap struct {
	Path            string   `json:"path"`
	PackageManager  string   `json:"package_manager,omitempty"`
	Lockfile        string   `json:"lockfile,omitempty"`
	PreferredScript string   `json:"preferred_script,omitempty"`
	Scripts         []string `json:"scripts,omitempty"`
	ContractScripts []string `json:"contract_scripts,omitempty"`
	HasVite         bool     `json:"has_vite,omitempty"`
	HasReact        bool     `json:"has_react,omitempty"`
	HasPlaywright   bool     `json:"has_playwright,omitempty"`
}

type repoOpenAPIMap struct {
	Source             string   `json:"source"`
	GeneratedConsumers []string `json:"generated_consumers,omitempty"`
	CheckCandidates    []string `json:"check_candidates,omitempty"`
}
