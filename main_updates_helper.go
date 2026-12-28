//go:build !windows

package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/ks1686/genv/internal/helperinstall"
	"github.com/ks1686/genv/internal/helperpolicy"
	"github.com/ks1686/genv/internal/helperserve"
	"github.com/ks1686/genv/internal/output"
	"github.com/ks1686/genv/internal/securefs"
)

func updatesHelperCmd(args []string) int {
	if len(args) == 0 {
		printHelperUsage()
		return exitUsage
	}
	switch args[0] {
	case "help", "--help", "-h":
		printHelperUsage()
		return exitOK
	case "status":
		return updatesHelperStatusCmd(args[1:])
	case "install":
		return updatesHelperInstallCmd(args[1:])
	case "uninstall":
		return updatesHelperUninstallCmd(args[1:])
	case "policy":
		return updatesHelperPolicyCmd(args[1:])
	case "serve":
		return updatesHelperServeCmd(args[1:])
	case "enable":
		return updatesHelperEnableCmd(args[1:])
	case "disable":
		return updatesHelperDisableCmd(args[1:])
	default:
		fprintf(os.Stderr, "genv updates helper: unknown subcommand %q\n\nRun 'genv updates helper' for usage.\n", args[0])
		return exitUsage
	}
}

func printHelperUsage() {
	fPrintln(os.Stderr, "usage: genv updates helper <status|install|uninstall|policy|serve|enable|disable> [flags]")
	fPrintln(os.Stderr)
	fPrintln(os.Stderr, "subcommands:")
	fPrintln(os.Stderr, "  status              Show whether the privileged helper is installed")
	fPrintln(os.Stderr, "  install --policy F  Install helper files (root, confirmed); does not enable")
	fPrintln(os.Stderr, "  uninstall           Remove helper files; keep its logs unless --purge")
	fPrintln(os.Stderr, "  policy check F      Validate a helper policy without writing")
	fPrintln(os.Stderr, "  serve --policy F    Run the privileged socket daemon (root; unit/plist ExecStart)")
	fPrintln(os.Stderr, "  enable              Enable and start the helper service (root)")
	fPrintln(os.Stderr, "  disable             Stop and disable the helper service (root)")
	fPrintln(os.Stderr)
	fPrintln(os.Stderr, "install does not enable or start the service.")
}

func updatesHelperServeCmd(args []string) int {
	fs := flag.NewFlagSet("updates helper serve", flag.ContinueOnError)
	policy := fs.String("policy", "", "path to the installed helper policy JSON")
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper serve --policy FILE")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 || *policy == "" {
		fs.Usage()
		return exitUsage
	}
	if os.Geteuid() != 0 {
		fprintf(os.Stderr, "genv updates helper serve: must run as root\n")
		return exitLogic
	}
	cfg := helperRunConfigFn()
	ctx, stop := signal.NotifyContext(cmdContext(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := helperserve.ListenAndServe(ctx, helperserve.Config{
		Layout:     cfg.Layout,
		Host:       cfg.Host,
		TrustedUID: cfg.TrustedUID,
		TrustedGID: cfg.TrustedGID,
		PolicyPath: *policy,
	})
	if err != nil {
		fprintf(os.Stderr, "genv updates helper serve: %v\n", err)
		return exitLogic
	}
	return exitOK
}

func updatesHelperEnableCmd(args []string) int {
	fs := flag.NewFlagSet("updates helper enable", flag.ContinueOnError)
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper enable")
	}
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return exitUsage
	}
	if os.Geteuid() != 0 {
		fprintf(os.Stderr, "genv updates helper enable: run as root, for example with sudo\n")
		return exitLogic
	}
	cfg := helperRunConfigFn()
	code, _ := helperinstall.RunEnable(cmdContext(), cfg)
	return code
}

func updatesHelperDisableCmd(args []string) int {
	fs := flag.NewFlagSet("updates helper disable", flag.ContinueOnError)
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper disable")
	}
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return exitUsage
	}
	if os.Geteuid() != 0 {
		fprintf(os.Stderr, "genv updates helper disable: run as root, for example with sudo\n")
		return exitLogic
	}
	cfg := helperRunConfigFn()
	code, _ := helperinstall.RunDisable(cmdContext(), cfg)
	return code
}

func updatesHelperStatusCmd(args []string) int {
	fs := flag.NewFlagSet("updates helper status", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON to stdout")
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper status [--json]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return exitUsage
	}
	cfg := helperRunConfigFn()
	st, code := helperinstall.RunStatus(cmdContext(), cfg)
	if *jsonOut {
		env := output.Envelope{
			Version: output.SchemaVersion,
			Command: "updates helper status",
			OK:      code == exitOK,
			Data:    st,
		}
		if code != exitOK {
			env.Errors = helperStatusErrors(st)
		}
		if err := output.Write(os.Stdout, env); err != nil {
			fprintf(os.Stderr, "genv updates helper status: %v\n", err)
			return exitIO
		}
		return code
	}
	fprintf(os.Stdout, "state: %s\n", st.State)
	if st.Policy != nil {
		fprint(os.Stdout, st.Policy.Human())
	}
	for _, iss := range st.PolicyIssues {
		fprintf(os.Stderr, "%s: %s\n", iss.Field, iss.Message)
	}
	if st.InstalledVersion != "" || st.RunningVersion != "" {
		installed := st.InstalledVersion
		if installed == "" {
			installed = "none"
		}
		fprintf(os.Stdout, "installed: %s\nrunning: %s\n", installed, st.RunningVersion)
	}
	if st.VersionRelation == "downgrade" || st.VersionRelation == "differs" || (st.BinarySHA256 != "" && !st.BinaryMatchesRunning) {
		fprintf(os.Stdout, "helper binary differs from this genv (installed %s, running %s); re-run sudo genv updates helper install\n", st.InstalledVersion, st.RunningVersion)
	}
	return code
}

func updatesHelperInstallCmd(args []string) int {
	fs := flag.NewFlagSet("updates helper install", flag.ContinueOnError)
	policy := fs.String("policy", "", "path to the helper policy JSON")
	policySum := fs.String("policy-sha256", "", "sha256 of the policy file")
	binarySum := fs.String("binary-sha256", "", "sha256 of this genv binary")
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper install --policy FILE [--policy-sha256 HEX --binary-sha256 HEX]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 || *policy == "" {
		fs.Usage()
		return exitUsage
	}
	if os.Geteuid() != 0 {
		fprintf(os.Stderr, "genv updates helper install: run as root, for example with sudo\n")
		return exitLogic
	}
	cfg := helperRunConfigFn()
	cfg.PolicyPath = *policy
	cfg.PolicyPin = *policySum
	cfg.BinaryPin = *binarySum
	cfg.WarnInvoking = os.Getenv("SUDO_UID") != ""
	code, _ := helperinstall.RunInstall(cmdContext(), cfg)
	return code
}

func updatesHelperUninstallCmd(args []string) int {
	fs := flag.NewFlagSet("updates helper uninstall", flag.ContinueOnError)
	purge := fs.Bool("purge", false, "also remove the audit log and, on macOS, the error log")
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper uninstall [--purge]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return flagParseExit(err)
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return exitUsage
	}
	if os.Geteuid() != 0 {
		fprintf(os.Stderr, "genv updates helper uninstall: run as root, for example with sudo\n")
		return exitLogic
	}
	cfg := helperRunConfigFn()
	code, _ := helperinstall.RunUninstall(cmdContext(), cfg, *purge)
	return code
}

func updatesHelperPolicyCmd(args []string) int {
	if len(args) == 0 || args[0] != "check" {
		fprintf(os.Stderr, "usage: genv updates helper policy check FILE [--json]\n")
		return exitUsage
	}
	fs := flag.NewFlagSet("updates helper policy check", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON to stdout")
	fs.Usage = func() {
		fPrintln(os.Stderr, "usage: genv updates helper policy check FILE [--json]")
		fs.PrintDefaults()
	}
	var file string
	var flagArgs []string
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			continue
		}
		if file != "" {
			fs.Usage()
			return exitUsage
		}
		file = a
	}
	if err := fs.Parse(flagArgs); err != nil {
		return flagParseExit(err)
	}
	if file == "" {
		fs.Usage()
		return exitUsage
	}
	cfg := helperRunConfigFn()
	cfg.PolicyPath = file
	if *jsonOut {
		return helperPolicyCheckJSON(cfg)
	}
	code, _ := helperinstall.RunPolicyCheck(cmdContext(), cfg)
	return code
}

func helperPolicyCheckJSON(cfg helperinstall.RunConfig) int {
	data, err := securefs.ReadSourceFile(cfg.PolicyPath, helperpolicy.MaxPolicyBytes)
	if err != nil {
		fprintf(os.Stderr, "genv updates helper policy check: %v\n", err)
		return exitValidation
	}
	pol, issues := helperpolicy.Load(data, cfg.Host)
	env := output.Envelope{
		Version: output.SchemaVersion,
		Command: "updates helper policy check",
		OK:      len(issues) == 0,
	}
	if len(issues) > 0 {
		for _, iss := range issues {
			env.Errors = append(env.Errors, iss.Field+": "+iss.Message)
			fprintf(os.Stderr, "%s: %s\n", iss.Field, iss.Message)
		}
		if err := output.Write(os.Stdout, env); err != nil {
			return exitIO
		}
		return exitValidation
	}
	env.Data = pol.Summary()
	if err := output.Write(os.Stdout, env); err != nil {
		return exitIO
	}
	return exitOK
}

// helperRunConfigFn builds the process config. Tests replace it to point
// status at a private layout.
var helperRunConfigFn = helperRunConfig

func helperRunConfig() helperinstall.RunConfig {
	goos := runtime.GOOS
	layout, err := helperinstall.LayoutFor(goos)
	if err != nil {
		layout = helperinstall.Layout{}
	}
	var sup helperinstall.Supervisor
	if err == nil {
		sup = helperinstall.NewExecSupervisor(goos, "/", 0, 0, 0, layout.Label)
	}
	return helperinstall.RunConfig{
		Layout:         layout,
		Host:           helperpolicy.HostFor(goos),
		Supervisor:     sup,
		EUID:           os.Geteuid(),
		InvokingUID:    helperInvokingUID(),
		TrustedUID:     0,
		TrustedGID:     0,
		GOOS:           goos,
		RunningVersion: version,
		Stdin:          os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
		Interactive:    helperInteractive(),
		OpenExe:        securefs.OpenRunningExecutable,
	}
}

func helperInteractive() bool {
	if os.Getenv("GENV_NO_INTERACTIVE") != "" {
		return false
	}
	in, err1 := os.Stdin.Stat()
	out, err2 := os.Stdout.Stat()
	if err1 != nil || err2 != nil {
		return false
	}
	return in.Mode()&os.ModeCharDevice != 0 && out.Mode()&os.ModeCharDevice != 0
}

func helperInvokingUID() uint32 {
	if v := os.Getenv("SUDO_UID"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err == nil {
			return uint32(n)
		}
	}
	return uint32(os.Getuid())
}

func helperStatusErrors(st helperinstall.Status) []string {
	out := []string{}
	if st.State != "" && st.State != helperinstall.StateAbsent && st.State != helperinstall.StateInactive && st.State != helperinstall.StateActive {
		out = append(out, string(st.State))
	}
	for _, iss := range st.PolicyIssues {
		out = append(out, iss.Field+": "+iss.Message)
	}
	return out
}

func cmdContext() context.Context {
	return context.Background()
}
