package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	clientproject "github.com/madebyentropy/tnl/internal/client/project"
	projectinit "github.com/madebyentropy/tnl/internal/client/project/init"
	"github.com/madebyentropy/tnl/internal/client/project/meta"
	"github.com/madebyentropy/tnl/internal/client/project/resolve"
	"github.com/madebyentropy/tnl/internal/clioutput"
	"github.com/madebyentropy/tnl/internal/failure"
	"golang.org/x/term"
)

type initCommand struct {
	DryRun    bool             `name:"dry-run" help:"Preview setup without writing files or installing packages."`
	NoInstall bool             `name:"no-install" help:"Write project files but leave dependency installation outstanding."`
	Output    statusOutputMode `name:"output" enum:"human,json" default:"human" help:"Output format: ${enum}."`
	Service   string           `name:"service" help:"App service to integrate; required when several app services are configured."`
}

func runInit(ctx context.Context, flags initCommand, stdout, stderr io.Writer) error {
	return runInitWithInput(ctx, flags, os.Stdin, term.IsTerminal(int(os.Stdin.Fd())), stdout, stderr)
}

func runInitWithInput(ctx context.Context, flags initCommand, input io.Reader, interactive bool, stdout, stderr io.Writer) error {
	cwd, err := invocationDirectory(ctx)
	if err != nil {
		return err
	}
	plan, err := projectinit.NewPlanForService(ctx, cwd, flags.Service, initRecoveryAction)
	if err != nil {
		return err
	}
	if flags.DryRun {
		report, err := plan.Preview(ctx, flags.NoInstall)
		if err != nil {
			return err
		}
		if flags.Output == statusOutputJSON {
			return writeInitJSON(stdout, flags, plan.Root, report)
		}
		return writeInitPlan(stdout, plan, report, flags.NoInstall)
	}
	if !plan.Deferred && filepath.Ext(plan.ConfigurationPath) == ".ts" {
		if err := clientproject.CheckTypeScriptRuntime(ctx, plan.Root); err != nil {
			return err
		}
	}
	result, err := plan.Apply(ctx, projectinit.Options{
		NoInstall: flags.NoInstall,
		Progress: func(step projectinit.Step) error {
			if len(step.Argv) == 0 {
				return nil
			}
			return writeResult(stderr, clioutput.Line("Installing project dependencies with "+step.Argv[0]+"..."))
		},
		Generate: func(ctx context.Context, appRoot, configurationPath string) ([]meta.ArtifactOutcome, error) {
			project, err := resolve.LoadWithSalt(ctx, resolve.Options{Directory: cwd, ConfigPath: configurationPath}, [32]byte{})
			if err != nil {
				return nil, err
			}
			if flags.Service != "" {
				if _, err := project.AppService(appRoot, flags.Service); err != nil {
					return nil, failure.Wrap("select app service", failure.ProjectConfigInvalid, err)
				}
			}
			artifacts, err := meta.GenerateWithOutcomes(ctx, project)
			if canonical, canonicalErr := filepath.EvalSymlinks(appRoot); canonicalErr == nil {
				appRoot = canonical
			}
			for i := range artifacts {
				artifacts[i].Path = projectinit.RelativePath(appRoot, filepath.Join(project.Root, artifacts[i].Path))
			}
			return artifacts, err
		},
	})
	if err != nil {
		if flags.Output == statusOutputJSON {
			return errors.Join(err, writeInitJSON(stdout, flags, result.Root, result.Report))
		}
		changes := initChangeBlocks(result)
		if len(changes) != 0 {
			err = errors.Join(err, writeResult(stderr, clioutput.Section("Setup stopped after these changes", changes...),
				clioutput.Text("Fix the failure, then run tnl init again. Completed changes are kept.")))
		}
		return err
	}
	if flags.Output == statusOutputJSON {
		return writeInitJSON(stdout, flags, result.Root, result.Report)
	}
	blocks := initChangeBlocks(result)
	if len(result.Actions) != 0 {
		blocks = append(blocks, clioutput.Section("Finish setup", initManualSteps(result.Actions)...))
	} else if result.Changed {
		blocks = append(blocks, clioutput.Text("For an HTTPS preview, sign in before starting your app:"), clioutput.Literal(initTnlCommand(ctx, plan, "auth", "login")))
		if plan.DevelopmentCommand != "" {
			blocks = append(blocks, clioutput.Text("Start your app:"), clioutput.Literal(initDevelopmentCommand(plan)))
		}
		waitArgs := []string{"wait"}
		if plan.Service != "" {
			waitArgs = append(waitArgs, plan.Service)
		}
		blocks = append(blocks, clioutput.Text("After starting your app, check readiness:"), clioutput.Literal(initTnlCommand(ctx, plan, waitArgs...)))
	} else {
		blocks = append(blocks, clioutput.Text("Project is already configured."))
	}
	return writeResult(stdout, blocks...)
}

func initTnlCommand(ctx context.Context, plan projectinit.Plan, args ...string) string {
	var runner []string
	directory := initCommandDirectory(plan)
	switch plan.PackageManager {
	case "npm":
		runner = []string{"npx"}
		if directory != "" {
			runner = append(runner, "--prefix", directory)
		}
	case "pnpm":
		runner = []string{"pnpm"}
		if directory != "" {
			runner = append(runner, "--dir", directory)
		}
		runner = append(runner, "exec")
	case "yarn":
		runner = []string{"yarn"}
		if directory != "" {
			runner = append(runner, "--cwd", directory)
		}
		runner = append(runner, "exec", "--")
	case "bun":
		runner = []string{"bunx"}
		if directory != "" {
			runner = append(runner, "--cwd", directory)
		}
	default:
		return checkoutCommand(ctx, args...)
	}
	return guidanceCommand(append(runner, checkoutArgv(ctx, args...)...))
}

func initCommandDirectory(plan projectinit.Plan) string {
	root := plan.Root
	if canonical, err := filepath.EvalSymlinks(root); err == nil {
		root = canonical
	}
	if current, err := os.Getwd(); err == nil {
		if canonical, err := filepath.EvalSymlinks(current); err == nil {
			current = canonical
		}
		if current == root {
			return ""
		}
	}
	return root
}

func initDevelopmentCommand(plan projectinit.Plan) string {
	root := initCommandDirectory(plan)
	if root == "" {
		return plan.DevelopmentCommand
	}
	switch plan.PackageManager {
	case "npm":
		return guidanceCommand([]string{"npm", "--prefix", root, "run", "dev"})
	case "pnpm":
		return guidanceCommand([]string{"pnpm", "--dir", root, "dev"})
	case "yarn":
		return guidanceCommand([]string{"yarn", "--cwd", root, "dev"})
	case "bun":
		return guidanceCommand([]string{"bun", "--cwd", root, "run", "dev"})
	}
	return plan.DevelopmentCommand
}

func initChangeBlocks(result projectinit.Result) []clioutput.Block {
	var blocks []clioutput.Block
	generated := ""
	for _, file := range result.Report.Files {
		if file.Status != "created" && file.Status != "updated" && file.Status != "removed" {
			continue
		}
		if _, _, found := strings.Cut(file.Path, ".tnl/generated/"); found {
			generated = strings.SplitN(file.Path, ".tnl/generated/", 2)[0] + ".tnl/generated/"
			continue
		}
		if strings.Contains(file.Path, ".tnl/local/") {
			continue
		}
		verb := "Created "
		if file.Status == "updated" {
			verb = "Updated "
		} else if file.Status == "removed" {
			verb = "Removed "
		}
		blocks = append(blocks, clioutput.Line(verb+file.Path))
	}
	if generated != "" {
		blocks = append(blocks, clioutput.Line("Generated "+generated))
	}
	if len(result.InstalledPackages) != 0 {
		blocks = append(blocks, clioutput.Line("Installed "+strings.Join(result.InstalledPackages, ", ")))
	} else {
		for _, step := range result.Report.Steps {
			if step.Kind == "install_node" && step.Status == "executed" {
				blocks = append(blocks, clioutput.Line("Installed project dependencies"))
				break
			}
		}
	}
	if result.PythonInstalled {
		blocks = append(blocks, clioutput.Line("Installed the editable Python package "+projectinit.RelativePath(result.Root, result.PythonPackagePath)))
	}
	return blocks
}

func writeInitJSON(output io.Writer, flags initCommand, root string, report projectinit.Report) error {
	err := json.NewEncoder(output).Encode(struct {
		SchemaVersion int    `json:"schema_version"`
		Project       string `json:"project"`
		DryRun        bool   `json:"dry_run"`
		NoInstall     bool   `json:"no_install"`
		projectinit.Report
	}{1, root, flags.DryRun, flags.NoInstall, report})
	return failure.Wrap("write init result", failure.OutputUnavailable, err)
}

func writeInitPlan(output io.Writer, plan projectinit.Plan, report projectinit.Report, noInstall bool) error {
	if plan.Deferred {
		return writeResult(output, clioutput.Section("Finish setup", initManualSteps(plan.Actions)...), clioutput.Text("No changes made."))
	}
	var planned, manual []clioutput.Block
	showInstall := func(install projectinit.Install) {
		if install.Command == "" {
			return
		}
		if install.Manual {
			manual = append(manual, clioutput.Literal(install.Command))
		} else {
			planned = append(planned, clioutput.Literal(install.Command))
		}
	}
	for _, file := range report.Files {
		switch file.Status {
		case "create":
			planned = append(planned, clioutput.Line("Create "+file.Path))
		case "update":
			planned = append(planned, clioutput.Line("Update "+file.Path))
		default:
			if file.Path == projectinit.RelativePath(plan.Root, plan.ConfigurationPath) {
				planned = append(planned, clioutput.Line("Use "+file.Path))
			}
		}
	}
	showInstall(plan.PackageInstall(noInstall))
	generated := projectinit.RelativePath(plan.Root, filepath.Join(filepath.Dir(plan.ConfigurationPath), meta.GeneratedDirectoryName))
	planned = append(planned, clioutput.Text("Generate files in "+generated+"."), clioutput.Text("Check Git ignore rules and project type bindings."))
	python, err := plan.PythonInstall(noInstall)
	if err != nil {
		return err
	}
	showInstall(python)
	blocks := []clioutput.Block{clioutput.Section("Planned changes", planned...)}
	for _, step := range report.Steps {
		if step.Kind == "manual" {
			manual = append(manual, initManualSteps([]string{step.Message})...)
		}
	}
	if len(manual) != 0 {
		blocks = append(blocks, clioutput.Section("Manual steps", manual...))
	}
	return writeResult(output, append(blocks, clioutput.Text("No changes made."))...)
}

func initRecoveryAction(err error) string {
	switch reason, _ := failure.ReasonOf(err); reason {
	case failure.InitPackageManager:
		return "Set packageManager in package.json to pnpm, npm, yarn, or bun."
	case failure.InitFramework:
		return "Choose the framework integration for this project."
	default:
		return presentFailure(err).action
	}
}

func initManualSteps(actions []string) []clioutput.Block {
	var steps []clioutput.Block
	for _, action := range actions {
		steps = append(steps, clioutput.Line(action))
	}
	return steps
}

func (a *commandApp) newInitCommand() *cobra.Command {
	f := a.flags
	cInit := &cobra.Command{
		Use: "init", Short: "Set up tnl in this project.", GroupID: "start",
		Long: "Set up project configuration and the framework integration for your app. Use --dry-run --output json to see the plan without evaluating configuration, or --no-install --output json to see the file changes and remaining steps. Start the app with its usual development command. Sign in with tnl auth login for a shareable HTTPS URL.",
	}
	a.leaf(cInit, &f.Init, func(call commandCall) error {
		return runInit(call.ctx, f.Init, a.out, a.errOut)
	})
	return cInit
}
