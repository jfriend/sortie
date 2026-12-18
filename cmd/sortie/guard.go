package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sortie-ai/sortie/internal/config"
	"github.com/sortie-ai/sortie/internal/workflow"
	"github.com/sortie-ai/sortie/internal/workspace"
)

func printGuardHelp(w io.Writer) {
	fmt.Fprint(w, //nolint:errcheck // help output write failure is unrecoverable
		`Check workflow guardrails before a push.

sortie guard pre-push reads the lines Git writes to a pre-push hook and
exits 1 when a commit being pushed touches a path matched by
guardrails.protected_paths. The check is advisory. The orchestrator still
compares the workspace with its merge base after a run, and that post-run
check is what blocks handoff and auto-merge when this hook is absent or
bypassed.

Point the hook at this command:

  sortie guard pre-push --workflow /path/to/WORKFLOW.md

Usage:
  sortie guard pre-push [--workflow PATH] [--repo PATH]

Flags:
  --workflow PATH   Workflow file (default: WORKFLOW.md)
  --repo PATH       Repository to inspect (default: the working directory)

Global flags:
  -h, --help        Print this help message and quit

Exit status:
  0  protected paths are not configured, or the push does not touch one
  1  a protected path is touched, the check cannot be completed, or the
     arguments are wrong
`)
}

func runGuard(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printGuardHelp(stderr)
		return 1
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "-help" {
		printGuardHelp(stdout)
		return 0
	}
	if args[0] != "pre-push" {
		fmt.Fprintf(stderr, "sortie guard: unknown command %q\n", args[0]) //nolint:errcheck // stderr write failure is unrecoverable
		printGuardHelp(stderr)
		return 1
	}
	return runGuardPrePush(ctx, args[1:], stdin, stdout, stderr)
}

func runGuardPrePush(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if containsHelpFlag(args) {
		printGuardHelp(stdout)
		return 0
	}
	fs := flag.NewFlagSet("sortie guard pre-push", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	workflowPath := fs.String("workflow", "WORKFLOW.md", "Workflow file")
	repo := fs.String("repo", ".", "Repository to inspect")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			printGuardHelp(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "sortie guard pre-push: %v\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "sortie guard pre-push: unexpected argument %q\n", fs.Arg(0)) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}

	wf, err := workflow.Load(*workflowPath)
	if err != nil {
		fmt.Fprintf(stderr, "sortie guard pre-push: %v\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	cfg, err := config.NewServiceConfig(wf.Config)
	if err != nil {
		fmt.Fprintf(stderr, "sortie guard pre-push: %v\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if !cfg.Guardrails.Enabled() {
		return 0
	}

	lines, err := readPrePushLines(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "sortie guard pre-push: %v\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}

	var hits []string
	seen := map[string]bool{}
	for _, line := range lines {
		localSHA, remoteSHA, skip, err := parsePrePushLine(line)
		if err != nil {
			fmt.Fprintf(stderr, "sortie guard pre-push: %v\n", err) //nolint:errcheck // stderr write failure is unrecoverable
			return 1
		}
		if skip {
			continue
		}
		req := workspace.ProtectedPathRequest{
			Patterns: cfg.Guardrails.ProtectedPaths,
			To:       localSHA,
		}
		if isZeroSHA(remoteSHA) {
			req.RequireBase = true
		} else {
			req.From = remoteSHA
		}
		result, err := workspace.CheckProtectedPaths(ctx, *repo, req)
		if err != nil {
			fmt.Fprintf(stderr, "sortie guard pre-push: %s\n", err.Error()) //nolint:errcheck // stderr write failure is unrecoverable
			return 1
		}
		for _, path := range result.Paths {
			if seen[path] {
				continue
			}
			seen[path] = true
			hits = append(hits, path)
		}
	}
	if len(hits) == 0 {
		return 0
	}
	fmt.Fprintf(stderr, "sortie guard pre-push: %s%s\n", workspace.ProtectedPathViolationPrefix, strings.Join(hits, ", ")) //nolint:errcheck // stderr write failure is unrecoverable
	return 1
}

func readPrePushLines(stdin io.Reader) ([]string, error) {
	if stdin == nil {
		stdin = os.Stdin
	}
	if f, ok := stdin.(*os.File); ok {
		info, err := f.Stat()
		if err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return nil, fmt.Errorf("reads the pre-push hook lines on standard input")
		}
	}
	var lines []string
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}

func parsePrePushLine(line string) (localSHA, remoteSHA string, skip bool, err error) {
	fields := strings.Fields(line)
	if len(fields) != 4 {
		return "", "", false, fmt.Errorf("expected local-ref local-sha remote-ref remote-sha, got %q", line)
	}
	localSHA = fields[1]
	remoteSHA = fields[3]
	if !isHexSHA(localSHA) || !isHexSHA(remoteSHA) {
		return "", "", false, fmt.Errorf("expected hexadecimal revisions, got %q", line)
	}
	if isZeroSHA(localSHA) {
		return localSHA, remoteSHA, true, nil
	}
	return localSHA, remoteSHA, false, nil
}

func isHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

func isZeroSHA(s string) bool {
	return strings.Trim(s, "0") == "" && s != ""
}
