package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	clientcontrol "github.com/madebyentropy/tnl/internal/client/control"
	clientproject "github.com/madebyentropy/tnl/internal/client/project"
	projectinit "github.com/madebyentropy/tnl/internal/client/project/init"
	"github.com/madebyentropy/tnl/internal/cliflags"
	"github.com/madebyentropy/tnl/internal/clioutput"
	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/failure/diagnostic"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/policy/authorization"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

type presentedFailure struct {
	reason  failure.Reason
	message string
	action  string
}

type commandGuidance struct {
	error
	message string
	help    []string
}

func (e *commandGuidance) Unwrap() error { return e.error }

func commandGuidanceOf(err error) *commandGuidance {
	hint, _ := errors.AsType[*commandGuidance](err)
	if !failure.Only(err, hint) {
		return nil
	}
	return hint
}

func guidanceCommand(args []string) string {
	words := make([]string, len(args))
	for i, arg := range args {
		words[i] = shellWord(arg)
	}
	return strings.Join(words, " ")
}

func invalidCommandInput(cmd *cobra.Command, err error, message string) error {
	help := append(strings.Fields(cmd.CommandPath()), "--help")
	return failure.Wrap("parse command", failure.InvalidCommand, &commandGuidance{err, message, help})
}

func classifyInputErrors(root *cobra.Command) {
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		message := flagErrorMessage(err)
		if message == "" {
			message = "Invalid flag."
		}
		if invalid, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
			if choices := cliflags.FlagHelp(invalid.GetFlag()).Choices; len(choices) != 0 {
				message += ". Choose " + strings.Join(choices, ", ") + "."
			}
		}
		return invalidCommandInput(cmd, err, message)
	})
	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		if args := cmd.Args; args != nil {
			cmd.Args = func(selected *cobra.Command, argv []string) error {
				err := args(selected, argv)
				if err == nil || errors.Is(err, pflag.ErrHelp) {
					return err
				}
				if _, typed := failure.Of(err); typed {
					return err
				}
				if len(argv) != 0 && selected.HasAvailableSubCommands() && selected.Annotations["default"] == "" {
					if name := commandSuggestion(selected, argv[0]); name != "" {
						path := selected.CommandPath()
						help := append(strings.Fields(path), name, "--help")
						message := "Unknown command under " + path + "."
						return failure.Wrap("select command", failure.InvalidCommand, &commandGuidance{err, message, help})
					}
				}
				return invalidCommandInput(selected, err, "Invalid command arguments.")
			}
		}
		for _, child := range cmd.Commands() {
			visit(child)
		}
	}
	visit(root)
}

type commandFollowup struct {
	error
	block clioutput.Block // nil if the follow-up was already printed
}

func (e *commandFollowup) Unwrap() error { return e.error }

func withCommandFollowup(err error, diagnostics io.Writer, label, command string) error {
	block := clioutput.Section(label, clioutput.Literal(command))
	if err == nil || failure.Only(err, context.Canceled) {
		// a clean stop has no terminal error to carry the command.
		return errors.Join(err, writeResult(diagnostics, block))
	}
	return &commandFollowup{err, block}
}

// use pflag's structured names, never its error text or the supplied value.
func flagErrorMessage(err error) string {
	if unknown, ok := errors.AsType[*pflag.NotExistError](err); ok && unknown != nil && failure.Only(err, unknown) {
		name := unknown.GetSpecifiedName()
		const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		if len(name) == 0 || len(name) > 64 || strings.Trim(name, letters+"-") != "" {
			return "Unknown flag."
		}
		if unknown.GetSpecifiedShortnames() != "" {
			return "Unknown flag: -" + name
		}
		return "Unknown flag: --" + name
	}
	if missing, ok := errors.AsType[*pflag.ValueRequiredError](err); ok && missing != nil && failure.Only(err, missing) {
		return "Missing value for --" + missing.GetFlag().Name
	}
	if invalid, ok := errors.AsType[*pflag.InvalidValueError](err); ok && invalid != nil && failure.Only(err, invalid) {
		return "Invalid value for --" + invalid.GetFlag().Name
	}
	if syntax, ok := errors.AsType[*pflag.InvalidSyntaxError](err); ok && syntax != nil && failure.Only(err, syntax) {
		return "Invalid flag syntax."
	}
	return ""
}

type missingServiceName struct{ name string }

func (*missingServiceName) Error() string { return "service is not configured" }

func unconfiguredService(name string) error {
	return failure.Wrap("wait for service", failure.ServiceNotConfigured, &missingServiceName{name: name})
}

// presentHumanFailure adds bounded policy guidance without changing machine output.
func presentHumanFailure(err error) presentedFailure {
	if guidance := commandGuidanceOf(err); guidance != nil {
		presented := presentFailure(err)
		if guidance.message != "" {
			presented.message = guidance.message
		}
		presented.action = guidanceCommand(guidance.help)
		return presented
	}
	if service, ok := errors.AsType[*missingServiceName](err); ok && service != nil && failure.Only(err, service) && naming.ValidServiceName(service.name) {
		return presentedFailure{reason: failure.ServiceNotConfigured,
			message: fmt.Sprintf("Service %q is not configured.", service.name), action: "Check the service name in your project configuration."}
	}
	if failure.Only(err, authorization.ErrIPPrefixLimit) {
		return presentedFailure{reason: failure.InvalidCommand, message: authorization.ErrIPPrefixLimit.Error(),
			action: "remove prefixes and retry; equivalent addresses count once"}
	}
	var namespace *clientcontrol.ServiceNamespaceError
	if errors.As(err, &namespace) && namespace != nil {
		if allowed, ok := namespace.AllowedNamespace(); ok && failure.Only(err, namespace) {
			return presentedFailure{reason: failure.ServerResourceNotFound, message: "service hostname is not permitted",
				action: "use a hostname below " + allowed}
		}
		// a matching denial must not hide an independent operation or cleanup fault.
		definition, _ := failure.DefinitionFor(failure.Unexpected)
		return presentedFailure{reason: failure.Unexpected, message: definition.Message, action: definition.Action}
	}
	return presentFailure(err)
}

// presentFailure uses authored messages and explicitly approved fields.
func presentFailure(err error) presentedFailure {
	if runtime, ok := errors.AsType[*clientproject.TypeScriptRuntimeError](err); ok && failure.Only(err, runtime) {
		return presentedFailure{reason: failure.InitFailed, message: runtime.Error(), action: "Install a supported Node.js version, then run tnl init again."}
	}
	if install, ok := errors.AsType[*projectinit.InstallError](err); ok && failure.Only(err, install) {
		message := "Could not install project dependencies in " + install.Root + "."
		if install.ExecutableUnavailable() {
			message = "The package manager is not available on PATH."
		} else if code := install.ExitCode(); code >= 0 {
			message = fmt.Sprintf("The package manager exited with status %d while installing dependencies in %s.", code, install.Root)
		}
		return presentedFailure{
			reason:  failure.InitFailed,
			message: message,
			action:  "Run " + guidanceCommand(install.Arguments) + " from that directory to see the package manager's diagnostic, then run tnl init again.",
		}
	}
	if selection, ok := errors.AsType[*projectinit.DetectionError](err); ok && failure.Only(err, selection) {
		return presentedFailure{reason: failure.InitFailed, message: selection.Message}
	}
	if probe, ok := errors.AsType[*pingFailure](err); ok && probe != nil && failure.Only(err, probe) {
		reason, _ := failure.ReasonOf(err)
		return presentedFailure{reason: reason, message: probe.message()}
	}
	var problem *clientcontrol.ProblemError
	if errors.As(err, &problem) {
		if id, ok := problem.CredentialDeliveryResourceID(); ok {
			return presentedFailure{reason: failure.ServerConflict, message: "credential delivery unavailable", action: "revoke " + id + ", then create with a new key"}
		}
	}
	if code, ok := diagnostic.CodeOf(err); ok {
		return presentedFailure{reason: failure.Reason(code), message: diagnostic.Summary(code)}
	}
	if reason, definition, ok := failure.Describe(err); ok {
		return presentedFailure{reason: reason, message: definition.Message, action: definition.Action}
	}
	definition, _ := failure.DefinitionFor(failure.Unexpected)
	return presentedFailure{reason: failure.Unexpected, message: definition.Message, action: definition.Action}
}
