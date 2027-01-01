package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// --- Jobs ---

func (a *app) cmdJob(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute job <list|create|get|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		fs := a.newFlagSet("job list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListJobs(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tPHASE\tATTEMPTS\tSANDBOX")
		for _, j := range list.Items {
			sbx := j.Status.ActiveSandboxID
			if sbx == "" {
				sbx = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", j.ID, j.Name, j.Status.Phase, j.Status.Attempts, sbx)
		}
		return tw.Flush()
	case "create":
		fs := a.newFlagSet("job create")
		name := fs.String("name", "", "Job name")
		image := fs.String("image", "", "Template image reference")
		runtime := fs.String("runtime", string(model.RuntimeFirecracker), "Runtime (firecracker|qemu|podman)")
		command := fs.String("command", "", "Comma-separated command and args")
		retries := fs.Int("retries", 0, "Retry limit")
		timeout := fs.Int("timeout", 0, "Timeout in seconds")
		vcpu := fs.Int64("milli-vcpu", 1000, "Milli-vCPU")
		memMB := fs.Int64("memory-mb", 512, "Memory MB")
		diskMB := fs.Int64("disk-mb", 4096, "Disk MB")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*name) == "" {
			return errUsage("--name is required")
		}
		cmd := splitComma(*command)
		if len(cmd) == 0 && len(fs.Args()) > 0 {
			cmd = fs.Args()
		}
		reqVec := model.ResourceVector{MilliVCPU: *vcpu, MemoryMB: *memMB, DiskMB: *diskMB}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		job, err := c.CreateJob(ctx, api.CreateJobRequest{
			Name: strings.TrimSpace(*name),
			Spec: model.JobSpec{
				Command:    cmd,
				Retries:    *retries,
				TimeoutSec: *timeout,
				Template: model.SandboxSpec{
					DesiredState: model.DesiredStateRunning,
					Runtime:      model.RuntimeKind(*runtime),
					ImageRef:     *image,
					Resources:    model.ResourceRequirements{Requests: reqVec, Limits: reqVec},
				},
			},
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(job)
		}
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", job.ID, job.Name, job.Status.Phase)
		return nil
	case "get", "inspect":
		id, r, err := requireArg(rest, "job-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("job get")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		j, err := c.GetJob(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(j)
		}
		tw := a.newTabWriter()
		fmt.Fprintf(tw, "ID\t%s\n", j.ID)
		fmt.Fprintf(tw, "NAME\t%s\n", j.Name)
		fmt.Fprintf(tw, "PHASE\t%s\n", j.Status.Phase)
		fmt.Fprintf(tw, "ATTEMPTS\t%d\n", j.Status.Attempts)
		if j.Status.ExitCode != nil {
			fmt.Fprintf(tw, "EXIT_CODE\t%d\n", *j.Status.ExitCode)
		}
		return tw.Flush()
	case "delete", "rm":
		id, r, err := requireArg(rest, "job-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("job delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteJob(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown job subcommand: " + sub)
	}
}

// --- Artifacts ---

func (a *app) cmdArtifact(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute artifact <list|create|push|get|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "push":
		return a.cmdArtifactPush(ctx, rest)
	case "list", "ls":
		fs := a.newFlagSet("artifact list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListArtifacts(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tKIND\tARCH\tSIZE\tPHASE")
		for _, art := range list.Items {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
				art.ID, art.Name, art.Spec.Kind, art.Spec.Arch, art.Spec.SizeBytes, art.Status.Phase)
		}
		return tw.Flush()
	case "create":
		fs := a.newFlagSet("artifact create")
		name := fs.String("name", "", "Artifact name")
		digest := fs.String("digest", "", "SHA-256 content digest")
		kind := fs.String("kind", string(model.ArtifactKindRootFSExt4), "Artifact kind")
		arch := fs.String("arch", "amd64", "Architecture")
		size := fs.Int64("size", 0, "Size in bytes")
		sourceURL := fs.String("source-url", "", "Source URL")
		visibility := fs.String("visibility", "private", "Visibility")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*name) == "" || (strings.TrimSpace(*digest) == "" && strings.TrimSpace(*sourceURL) == "") {
			return errUsage("--name and either --digest or --source-url are required")
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		art, err := c.CreateArtifact(ctx, api.CreateArtifactRequest{
			Name: strings.TrimSpace(*name),
			Spec: model.ArtifactSpec{
				Digest:     strings.TrimSpace(*digest),
				Kind:       model.ArtifactKind(*kind),
				Arch:       strings.TrimSpace(*arch),
				SizeBytes:  *size,
				SourceURL:  strings.TrimSpace(*sourceURL),
				Visibility: strings.TrimSpace(*visibility),
			},
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(art)
		}
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", art.ID, art.Name, art.Spec.Kind)
		return nil
	case "get", "inspect":
		id, r, err := requireArg(rest, "artifact-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("artifact get")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		art, err := c.GetArtifact(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(art)
		}
		tw := a.newTabWriter()
		fmt.Fprintf(tw, "ID\t%s\n", art.ID)
		fmt.Fprintf(tw, "NAME\t%s\n", art.Name)
		fmt.Fprintf(tw, "KIND\t%s\n", art.Spec.Kind)
		fmt.Fprintf(tw, "DIGEST\t%s\n", art.Spec.Digest)
		fmt.Fprintf(tw, "SIZE_BYTES\t%d\n", art.Spec.SizeBytes)
		fmt.Fprintf(tw, "PHASE\t%s\n", art.Status.Phase)
		return tw.Flush()
	case "delete", "rm":
		id, r, err := requireArg(rest, "artifact-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("artifact delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteArtifact(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown artifact subcommand: " + sub)
	}
}

// --- Migrations ---

func (a *app) cmdMigration(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute migration <list|create|get|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		fs := a.newFlagSet("migration list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListMigrations(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tSANDBOX\tSRC\tDST\tSTRATEGY\tPHASE")
		for _, m := range list.Items {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				m.ID, m.Spec.SandboxID, m.Status.SourceNodeID, m.Status.TargetNodeID, m.Spec.Strategy, m.Status.Phase)
		}
		return tw.Flush()
	case "create":
		fs := a.newFlagSet("migration create")
		name := fs.String("name", "", "Migration name")
		sandboxID := fs.String("sandbox", "", "Sandbox ID to migrate")
		targetNode := fs.String("target-node", "", "Target node ID")
		targetPool := fs.String("target-pool", "", "Target pool ID")
		strategy := fs.String("strategy", string(model.MigrationStrategyCold), "Strategy (Cold|PreCopy)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*sandboxID) == "" {
			return errUsage("--sandbox is required")
		}
		n := strings.TrimSpace(*name)
		if n == "" {
			n = "migrate-" + strings.TrimSpace(*sandboxID)
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		mig, err := c.CreateMigration(ctx, api.CreateMigrationRequest{
			Name: n,
			Spec: model.MigrationSpec{
				SandboxID:    strings.TrimSpace(*sandboxID),
				TargetNodeID: strings.TrimSpace(*targetNode),
				TargetPoolID: strings.TrimSpace(*targetPool),
				Strategy:     model.MigrationStrategy(*strategy),
			},
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(mig)
		}
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", mig.ID, mig.Spec.SandboxID, mig.Status.Phase)
		return nil
	case "get", "inspect":
		id, r, err := requireArg(rest, "migration-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("migration get")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		m, err := c.GetMigration(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(m)
		}
		tw := a.newTabWriter()
		fmt.Fprintf(tw, "ID\t%s\n", m.ID)
		fmt.Fprintf(tw, "SANDBOX\t%s\n", m.Spec.SandboxID)
		fmt.Fprintf(tw, "SOURCE_NODE\t%s\n", m.Status.SourceNodeID)
		fmt.Fprintf(tw, "TARGET_NODE\t%s\n", m.Status.TargetNodeID)
		fmt.Fprintf(tw, "STRATEGY\t%s\n", m.Spec.Strategy)
		fmt.Fprintf(tw, "PHASE\t%s\n", m.Status.Phase)
		return tw.Flush()
	case "delete", "rm":
		id, r, err := requireArg(rest, "migration-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("migration delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteMigration(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown migration subcommand: " + sub)
	}
}

// --- Ingress ---

func (a *app) cmdIngress(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute ingress <list|create|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		fs := a.newFlagSet("ingress list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListIngressRoutes(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tHOST\tSANDBOX\tPORT\tPHASE")
		for _, ing := range list.Items {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
				ing.ID, ing.Name, ing.Spec.Hostname, ing.Spec.SandboxID, ing.Spec.TargetPort, ing.Status.Phase)
		}
		return tw.Flush()
	case "create":
		fs := a.newFlagSet("ingress create")
		name := fs.String("name", "", "Ingress route name")
		sandboxID := fs.String("sandbox", "", "Target sandbox ID")
		hostname := fs.String("host", "", "Hostname")
		pathPrefix := fs.String("path", "", "Path prefix")
		port := fs.Int("port", 80, "Target port inside sandbox")
		tls := fs.Bool("tls", false, "Enable TLS")
		public := fs.Bool("public", false, "Expose publicly")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*name) == "" || strings.TrimSpace(*sandboxID) == "" || strings.TrimSpace(*hostname) == "" {
			return errUsage("--name, --sandbox, and --host are required")
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		ing, err := c.CreateIngressRoute(ctx, api.CreateIngressRouteRequest{
			Name: strings.TrimSpace(*name),
			Spec: model.IngressRouteSpec{
				SandboxID:  strings.TrimSpace(*sandboxID),
				Hostname:   strings.TrimSpace(*hostname),
				PathPrefix: strings.TrimSpace(*pathPrefix),
				TargetPort: *port,
				TLS:        *tls,
				Public:     *public,
			},
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(ing)
		}
		fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", ing.ID, ing.Name, ing.Spec.Hostname)
		return nil
	case "delete", "rm":
		id, r, err := requireArg(rest, "ingress-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("ingress delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteIngressRoute(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown ingress subcommand: " + sub)
	}
}

// --- Ports ---

func (a *app) cmdPort(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute port <list|create|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		fs := a.newFlagSet("port list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListPortForwards(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tSANDBOX\tPROTO\tLISTEN\tTARGET\tPHASE")
		for _, pf := range list.Items {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%s\n",
				pf.ID, pf.Name, pf.Spec.SandboxID, pf.Spec.Protocol, pf.Spec.ListenPort, pf.Spec.TargetPort, pf.Status.Phase)
		}
		return tw.Flush()
	case "create":
		fs := a.newFlagSet("port create")
		name := fs.String("name", "", "Port forward name")
		sandboxID := fs.String("sandbox", "", "Target sandbox ID")
		proto := fs.String("protocol", "tcp", "Protocol (tcp|udp)")
		listenPort := fs.Int("listen", 0, "Host listen port")
		targetPort := fs.Int("target", 0, "Sandbox target port")
		public := fs.Bool("public", false, "Bind publicly")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*name) == "" || strings.TrimSpace(*sandboxID) == "" || *targetPort <= 0 {
			return errUsage("--name, --sandbox, and --target are required")
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		pf, err := c.CreatePortForward(ctx, api.CreatePortForwardRequest{
			Name: strings.TrimSpace(*name),
			Spec: model.PortForwardSpec{
				SandboxID:  strings.TrimSpace(*sandboxID),
				Protocol:   strings.TrimSpace(*proto),
				ListenPort: *listenPort,
				TargetPort: *targetPort,
				Public:     *public,
			},
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(pf)
		}
		fmt.Fprintf(a.stdout, "%s\t%s\t%d->%d\n", pf.ID, pf.Name, pf.Spec.ListenPort, pf.Spec.TargetPort)
		return nil
	case "delete", "rm":
		id, r, err := requireArg(rest, "port-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("port delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeletePortForward(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown port subcommand: " + sub)
	}
}
