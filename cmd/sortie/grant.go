package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	envGrantURL   = "SORTIE_URL"
	envGrantToken = "SORTIE_GRANT_TOKEN"
)

func runGrant(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || containsHelpFlag(args) {
		printGrantHelp(stdout)
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	switch args[0] {
	case "add":
		return runGrantAdd(ctx, args[1:], stdout, stderr)
	case "list":
		return runGrantList(ctx, args[1:], stdout, stderr)
	case "revoke":
		return runGrantRevoke(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "sortie grant: unknown command %q\n", args[0]) //nolint:errcheck // stderr write failure is unrecoverable
		printGrantHelp(stderr)
		return 1
	}
}

type grantClient struct {
	baseURL string
	token   string
	client  *http.Client
}

func newGrantClient(baseURL, token, tokenFile string) (grantClient, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "http://127.0.0.1:7678"
	}
	secret := strings.TrimSpace(token)
	if tokenFile != "" {
		body, err := os.ReadFile(tokenFile) //nolint:gosec // G304: the operator names this file with --token-file
		if err != nil {
			return grantClient{}, fmt.Errorf("read token file: %w", err)
		}
		secret = strings.TrimSpace(string(body))
	}
	return grantClient{
		baseURL: base,
		token:   secret,
		client:  &http.Client{Timeout: 30 * time.Second},
	}, nil
}

func (c grantClient) do(ctx context.Context, method, path string, payload any) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return c.client.Do(req)
}

func grantFlags(name string) (*flag.FlagSet, *string, *string, *string) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	base := fs.String("base-url", os.Getenv(envGrantURL), "Daemon base URL (default http://127.0.0.1:7678, or "+envGrantURL+")")
	tokenFile := fs.String("token-file", "", "File holding the admin token; overrides "+envGrantToken)
	format := fs.String("format", "json", "Output format: json, text")
	return fs, base, tokenFile, format
}

func runGrantAdd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs, base, tokenFile, format := grantFlags("sortie grant add")
	issue := fs.String("issue", "", "Issue id or identifier")
	sessions := fs.Int("sessions", 0, "Extra sessions to grant")
	reason := fs.String("reason", "", "Why this grant is being added")
	approvedBy := fs.String("approved-by", "", "Person who approved the grant")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			printGrantHelp(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "sortie grant add: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if msg := grantAddError(*issue, *sessions, *reason, *approvedBy, fs.NArg()); msg != "" {
		fmt.Fprintf(stderr, "sortie grant add: %s\n", msg) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	client, err := newGrantClient(*base, os.Getenv(envGrantToken), *tokenFile)
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant add: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if client.token == "" {
		fmt.Fprintln(stderr, "sortie grant add: set "+envGrantToken+" or --token-file") //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	payload := map[string]any{
		"issue":       strings.TrimSpace(*issue),
		"sessions":    *sessions,
		"reason":      strings.TrimSpace(*reason),
		"approved_by": strings.TrimSpace(*approvedBy),
		"source":      "cli",
	}
	resp, err := client.do(ctx, http.MethodPost, "/api/v1/budget-grants", payload)
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant add: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort close
	return writeGrantResponse(stdout, stderr, *format, resp)
}

func grantAddError(issue string, sessions int, reason, approvedBy string, extra int) string {
	switch {
	case extra > 0:
		return "unexpected arguments"
	case strings.TrimSpace(issue) == "":
		return "--issue is required"
	case strings.TrimSpace(reason) == "":
		return "--reason is required"
	case strings.TrimSpace(approvedBy) == "":
		return "--approved-by is required"
	case sessions <= 0:
		return "--sessions must be a positive whole number"
	default:
		return ""
	}
}

func runGrantList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs, base, tokenFile, format := grantFlags("sortie grant list")
	issue := fs.String("issue", "", "Limit the history to this issue id or identifier")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			printGrantHelp(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "sortie grant list: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	client, err := newGrantClient(*base, os.Getenv(envGrantToken), *tokenFile)
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant list: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	path := "/api/v1/budget-grants"
	if strings.TrimSpace(*issue) != "" {
		path += "?issue=" + url.QueryEscape(strings.TrimSpace(*issue))
	}
	resp, err := client.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant list: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort close
	return writeGrantResponse(stdout, stderr, *format, resp)
}

func runGrantRevoke(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	idArg, flagArgs, splitErr := splitGrantID(args)
	if splitErr != nil {
		fmt.Fprintf(stderr, "sortie grant revoke: %s\n", splitErr) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	fs, base, tokenFile, format := grantFlags("sortie grant revoke")
	reason := fs.String("reason", "", "Why this grant is being revoked")
	approvedBy := fs.String("approved-by", "", "Person who approved the revocation")
	if err := fs.Parse(flagArgs); err != nil {
		if err == flag.ErrHelp {
			printGrantHelp(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "sortie grant revoke: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if idArg == "" || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "sortie grant revoke: a grant id is required") //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	id, err := strconv.ParseInt(idArg, 10, 64)
	if err != nil || id <= 0 {
		fmt.Fprintln(stderr, "sortie grant revoke: the grant id must be a positive integer") //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if strings.TrimSpace(*reason) == "" {
		fmt.Fprintln(stderr, "sortie grant revoke: --reason is required") //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if strings.TrimSpace(*approvedBy) == "" {
		fmt.Fprintln(stderr, "sortie grant revoke: --approved-by is required") //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	client, err := newGrantClient(*base, os.Getenv(envGrantToken), *tokenFile)
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant revoke: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if client.token == "" {
		fmt.Fprintln(stderr, "sortie grant revoke: set "+envGrantToken+" or --token-file") //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	resp, err := client.do(ctx, http.MethodDelete, "/api/v1/budget-grants/"+strconv.FormatInt(id, 10), map[string]string{
		"reason":      strings.TrimSpace(*reason),
		"approved_by": strings.TrimSpace(*approvedBy),
	})
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant revoke: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort close
	return writeGrantResponse(stdout, stderr, *format, resp)
}

func writeGrantResponse(stdout, stderr io.Writer, format string, resp *http.Response) int {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		fmt.Fprintf(stderr, "sortie grant: %s\n", err) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(stderr, "sortie grant: %s\n", grantErrorText(resp.StatusCode, raw)) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	if format == "text" {
		fmt.Fprintln(stdout, grantText(raw)) //nolint:errcheck // stdout write failure is unrecoverable
		return 0
	}
	if format != "json" {
		fmt.Fprintf(stderr, "sortie grant: invalid --format value %q: must be \"text\" or \"json\"\n", format) //nolint:errcheck // stderr write failure is unrecoverable
		return 1
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		fmt.Fprintln(stdout, string(raw)) //nolint:errcheck // stdout write failure is unrecoverable
		return 0
	}
	fmt.Fprintln(stdout, pretty.String()) //nolint:errcheck // stdout write failure is unrecoverable
	return 0
}

func grantErrorText(status int, raw []byte) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err == nil && body.Error.Message != "" {
		return body.Error.Message
	}
	return http.StatusText(status)
}

func grantText(raw []byte) string {
	var list struct {
		Grants []map[string]any `json:"grants"`
	}
	if err := json.Unmarshal(raw, &list); err == nil && list.Grants != nil {
		if len(list.Grants) == 0 {
			return "no budget grants"
		}
		lines := make([]string, len(list.Grants))
		for i, grant := range list.Grants {
			lines[i] = fmt.Sprintf("%v  %v  %v  %v  approved_by=%v  granted_by=%v  %v  created_at=%v  revoked_at=%v", grant["id"], grant["kind"], grant["amount"], grant["issue_identifier"], grant["approved_by"], grant["granted_by"], grant["reason"], grant["created_at"], grant["revoked_at"])
		}
		return strings.Join(lines, "\n")
	}
	var one map[string]any
	if err := json.Unmarshal(raw, &one); err == nil {
		return fmt.Sprintf("%v  %v  %v  %v  approved_by=%v  granted_by=%v  %v  created_at=%v  revoked_at=%v", one["id"], one["kind"], one["amount"], one["issue_identifier"], one["approved_by"], one["granted_by"], one["reason"], one["created_at"], one["revoked_at"])
	}
	return string(raw)
}

// splitGrantID pulls the grant id out from among the flags, so
// `revoke 7 --reason "..."` and `revoke --reason "..." 7` both work.
// The flag package stops at the first non-flag.
func splitGrantID(args []string) (id string, rest []string, err error) {
	valued := map[string]bool{"--base-url": true, "--token-file": true, "--format": true, "--reason": true, "--issue": true, "--approved-by": true}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if valued[arg] {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("%s requires a value", arg)
			}
			rest = append(rest, arg, args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			rest = append(rest, arg)
			continue
		}
		if id != "" {
			return "", nil, fmt.Errorf("unexpected argument %q", arg)
		}
		id = arg
	}
	return id, rest, nil
}
