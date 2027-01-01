package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
	"github.com/Rashid2G/compute/pkg/version"
)

type app struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	jsonOut    bool
	configPath string
	profile    string
	serverURL  string
	token      string
	tenant     string

	client *client.Client
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a := &app{
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
	}

	remaining, showHelp, err := a.extractGlobalFlags(args)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	if showHelp || len(remaining) == 0 {
		a.printUsage(stdout)
		if showHelp {
			return 0
		}
		return 2
	}

	cmd := remaining[0]
	subArgs := remaining[1:]

	ctx := context.Background()

	switch cmd {
	case "help", "-h", "--help":
		a.printUsage(stdout)
		return 0
	case "version":
		err = a.cmdVersion(ctx, subArgs)
	case "status":
		err = a.cmdStatus(ctx, subArgs)
	case "auth":
		err = a.cmdAuth(ctx, subArgs)
	case "cluster", "bootstrap":
		err = a.cmdCluster(ctx, subArgs)
	case "sandbox", "sbx", "vm":
		err = a.cmdSandbox(ctx, subArgs)
	case "node", "nodes":
		err = a.cmdNode(ctx, subArgs)
	case "network", "net", "networks":
		err = a.cmdNetwork(ctx, subArgs)
	case "volume", "vol", "volumes":
		err = a.cmdVolume(ctx, subArgs)
	case "job", "jobs":
		err = a.cmdJob(ctx, subArgs)
	case "artifact", "artifacts":
		err = a.cmdArtifact(ctx, subArgs)
	case "migration", "migrations":
		err = a.cmdMigration(ctx, subArgs)
	case "ingress":
		err = a.cmdIngress(ctx, subArgs)
	case "port", "ports":
		err = a.cmdPort(ctx, subArgs)
	case "api-key", "api-keys", "apikey":
		err = a.cmdAPIKey(ctx, subArgs)
	case "capabilities":
		err = a.cmdCapabilities(ctx, subArgs)
	default:
		fmt.Fprintf(stderr, "unknown command: %s\n\n", cmd)
		a.printUsage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if a.jsonOut {
			_ = a.printJSON(map[string]any{"error": err.Error()})
		} else {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 1
	}
	return 0
}

// extractGlobalFlags strips global flags from anywhere in args (before or after
// subcommands) while respecting "--" as the end-of-flags delimiter.
func (a *app) extractGlobalFlags(args []string) ([]string, bool, error) {
	var out []string
	var showHelp bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		switch {
		case arg == "--json":
			a.jsonOut = true
		case arg == "--help" || arg == "-h":
			if len(out) == 0 {
				showHelp = true
			} else {
				out = append(out, arg)
			}
		case arg == "--server" || arg == "--token" || arg == "--profile" || arg == "--tenant" || arg == "--config":
			if i+1 >= len(args) {
				return nil, false, fmt.Errorf("flag %s requires a value", arg)
			}
			i++
			a.setGlobalFlag(arg, args[i])
		case strings.HasPrefix(arg, "--server="):
			a.serverURL = strings.TrimPrefix(arg, "--server=")
		case strings.HasPrefix(arg, "--token="):
			a.token = strings.TrimPrefix(arg, "--token=")
		case strings.HasPrefix(arg, "--profile="):
			a.profile = strings.TrimPrefix(arg, "--profile=")
		case strings.HasPrefix(arg, "--tenant="):
			a.tenant = strings.TrimPrefix(arg, "--tenant=")
		case strings.HasPrefix(arg, "--config="):
			a.configPath = strings.TrimPrefix(arg, "--config=")
		default:
			out = append(out, arg)
		}
	}
	return out, showHelp, nil
}

func (a *app) setGlobalFlag(flagName, value string) {
	switch flagName {
	case "--server":
		a.serverURL = value
	case "--token":
		a.token = value
	case "--profile":
		a.profile = value
	case "--tenant":
		a.tenant = value
	case "--config":
		a.configPath = value
	}
}

func (a *app) loadConfig() (*client.Config, error) {
	return client.LoadConfig(a.configPath)
}

func (a *app) ensureClient() (*client.Client, error) {
	if a.client != nil {
		return a.client, nil
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	var opts []client.Option
	if strings.TrimSpace(a.token) != "" {
		opts = append(opts, client.WithToken(a.token))
	}
	if strings.TrimSpace(a.tenant) != "" {
		opts = append(opts, client.WithTenant(a.tenant))
	}
	opts = append(opts, client.WithUserAgent("compute-cli/"+version.Version))

	p := cfg.Resolve(a.profile)
	baseURL := p.ServerURL
	if strings.TrimSpace(a.serverURL) != "" {
		baseURL = strings.TrimRight(strings.TrimSpace(a.serverURL), "/")
	}
	baseOpts := []client.Option{client.WithToken(p.Token), client.WithTenant(p.DefaultTenant)}
	baseOpts = append(baseOpts, opts...)
	a.client = client.New(baseURL, baseOpts...)
	return a.client, nil
}

func (a *app) newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.stderr)
	return fs
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *app) newTabWriter() *tabwriter.Writer {
	return tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
}

func (a *app) printUsage(w io.Writer) {
	fmt.Fprintf(w, `Compute CLI — manage isolated sandboxes and cluster resources

Usage:
  compute [global flags] <command> [subcommand] [flags]

Global Flags:
  --server <url>      Control-plane API URL (env: COMPUTE_API_URL)
  --token <token>     Bearer token or API key (env: COMPUTE_API_TOKEN)
  --profile <name>    Config profile name (env: COMPUTE_PROFILE)
  --tenant <id>       Default tenant ID (env: COMPUTE_TENANT)
  --config <path>     Path to config.json (env: COMPUTE_CONFIG)
  --json              Emit structured JSON output
  -h, --help          Show help

Commands:
  auth          login | whoami | token
  api-key       list | create | delete  (aliases: api-keys, apikey)
  capabilities  Show cluster runtime and feature capabilities
  cluster       init | join | doctor | images | token | reset  (alias: bootstrap)
  sandbox       list | create | get | update | start | stop | pause | resume | hibernate | delete | exec | console | ssh | watch  (aliases: sbx, vm)
  node          list | get | cordon | uncordon | delete | token create | token list | token delete
  network       list | create | get | delete | endpoints  (alias: net)
  volume        list | create | get | resize | delete | snapshot | attach | detach  (alias: vol)
  job           list | create | get | delete
  artifact      list | create | push | get | delete
  migration     list | create | get | delete
  ingress       list | create | delete
  port          list | create | delete
  status        Show cluster health, readiness, and overview
  version       Show CLI and server version information
`)
}

func (a *app) cmdVersion(ctx context.Context, args []string) error {
	fs := a.newFlagSet("version")
	clientOnly := fs.Bool("client", false, "Print only client version without querying server")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cliInfo := version.Get("compute", "Compute CLI")
	var srvInfo *api.VersionInfo
	var srvErr error
	if !*clientOnly {
		c, err := a.ensureClient()
		if err == nil {
			rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			srvInfo, srvErr = c.Version(rctx)
			cancel()
		} else {
			srvErr = err
		}
	}

	if a.jsonOut {
		payload := map[string]any{"client": cliInfo}
		if srvInfo != nil {
			payload["server"] = srvInfo
		} else if srvErr != nil && !*clientOnly {
			payload["server_error"] = srvErr.Error()
		}
		return a.printJSON(payload)
	}

	fmt.Fprintf(a.stdout, "Client: %s\n", cliInfo.String())
	if *clientOnly {
		return nil
	}
	if srvInfo != nil {
		fmt.Fprintf(a.stdout, "Server: %s (api %s)\n", srvInfo.Version, srvInfo.APIVersion)
	} else if srvErr != nil {
		fmt.Fprintf(a.stdout, "Server: unreachable (%v)\n", srvErr)
	}
	return nil
}

func (a *app) cmdStatus(ctx context.Context, args []string) error {
	fs := a.newFlagSet("status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}

	health, hErr := c.Health(ctx)
	ready, rErr := c.Ready(ctx)
	overview, oErr := c.Overview(ctx)

	if a.jsonOut {
		out := map[string]any{
			"server": c.BaseURL(),
		}
		if health != nil {
			out["health"] = health
		}
		if hErr != nil {
			out["health_error"] = hErr.Error()
		}
		if ready != nil {
			out["ready"] = ready
		}
		if rErr != nil {
			out["ready_error"] = rErr.Error()
		}
		if overview != nil {
			out["overview"] = overview
		}
		if oErr != nil {
			out["overview_error"] = oErr.Error()
		}
		return a.printJSON(out)
	}

	tw := a.newTabWriter()
	fmt.Fprintf(tw, "SERVER\t%s\n", c.BaseURL())
	if health != nil {
		fmt.Fprintf(tw, "HEALTH\t%s\n", health.Status)
	} else {
		fmt.Fprintf(tw, "HEALTH\terror (%v)\n", hErr)
	}
	if ready != nil {
		fmt.Fprintf(tw, "READY\t%t (%s)\n", ready.Ready, ready.Status)
	} else {
		fmt.Fprintf(tw, "READY\terror (%v)\n", rErr)
	}
	if overview != nil {
		fmt.Fprintf(tw, "NODES\t%d/%d ready\n", overview.NodesReady, overview.NodesTotal)
		fmt.Fprintf(tw, "SANDBOXES\t%d/%d running\n", overview.SandboxesRunning, overview.SandboxesTotal)
		fmt.Fprintf(tw, "JOBS\t%d active\n", overview.JobsActive)
		fmt.Fprintf(tw, "NETWORKS\t%d\n", overview.NetworksTotal)
		fmt.Fprintf(tw, "VOLUMES\t%d\n", overview.VolumesTotal)
		fmt.Fprintf(tw, "ARTIFACTS\t%d\n", overview.ArtifactsTotal)
		fmt.Fprintf(tw, "MIGRATIONS\t%d active\n", overview.MigrationsActive)
		fmt.Fprintf(tw, "ALLOCATED\t%dm vCPU, %dMB RAM, %dMB Disk\n",
			overview.Allocated.MilliVCPU, overview.Allocated.MemoryMB, overview.Allocated.DiskMB)
		fmt.Fprintf(tw, "ALLOCATABLE\t%dm vCPU, %dMB RAM, %dMB Disk\n",
			overview.Allocatable.MilliVCPU, overview.Allocatable.MemoryMB, overview.Allocatable.DiskMB)
	} else if oErr != nil {
		fmt.Fprintf(tw, "OVERVIEW\terror (%v)\n", oErr)
	}
	return tw.Flush()
}

func requireArg(args []string, name string) (string, []string, error) {
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return "", nil, fmt.Errorf("missing required argument: %s", name)
	}
	return args[0], args[1:], nil
}

func parseKeyValuePairs(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(pairs))
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("invalid key=value pair %q", p)
		}
		m[strings.TrimSpace(k)] = v
	}
	return m, nil
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func errUsage(msg string) error {
	return errors.New(msg)
}
