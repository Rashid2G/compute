package main

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
)

func (a *app) cmdAuth(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute auth <login|whoami|token>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "login":
		return a.cmdAuthLogin(ctx, rest)
	case "whoami":
		return a.cmdAuthWhoami(ctx, rest)
	case "token":
		return a.cmdAuthToken(rest)
	default:
		return errUsage("unknown auth subcommand: " + sub)
	}
}

func (a *app) cmdAuthLogin(ctx context.Context, args []string) error {
	fs := a.newFlagSet("auth login")
	username := fs.String("username", "", "Username")
	password := fs.String("password", "", "Password")
	apiKey := fs.String("api-key", "", "Store an API key/token directly without password login")
	setCurrent := fs.Bool("set-current", true, "Set the updated profile as current_profile")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	profName := strings.TrimSpace(a.profile)
	if profName == "" {
		profName = strings.TrimSpace(cfg.CurrentProfile)
	}
	if profName == "" {
		profName = "default"
	}
	resolved := cfg.Resolve(profName)
	serverURL := resolved.ServerURL
	if strings.TrimSpace(a.serverURL) != "" {
		serverURL = strings.TrimRight(strings.TrimSpace(a.serverURL), "/")
	}
	tenant := resolved.DefaultTenant
	if strings.TrimSpace(a.tenant) != "" {
		tenant = strings.TrimSpace(a.tenant)
	}

	var issuedToken string
	var userName string

	if strings.TrimSpace(*apiKey) != "" {
		issuedToken = strings.TrimSpace(*apiKey)
	} else {
		user := strings.TrimSpace(*username)
		pass := *password
		reader := bufio.NewReader(a.stdin)
		if user == "" {
			fmt.Fprint(a.stderr, "Username: ")
			line, _ := reader.ReadString('\n')
			user = strings.TrimSpace(line)
		}
		if pass == "" {
			fmt.Fprint(a.stderr, "Password: ")
			line, _ := reader.ReadString('\n')
			pass = strings.TrimRight(line, "\r\n")
		}
		if user == "" || pass == "" {
			return errUsage("username and password (or --api-key) are required")
		}

		c := a.client
		if c == nil {
			c = client.New(serverURL, client.WithTenant(tenant))
		}
		resp, err := c.Login(ctx, api.LoginRequest{Username: user, Password: pass})
		if err != nil {
			return err
		}
		issuedToken = resp.Token
		userName = resp.User.Username
		if tenant == "" && resp.User.TenantID != "" {
			tenant = resp.User.TenantID
		}
	}

	cfg.SetProfile(profName, client.Profile{
		ServerURL:     serverURL,
		Token:         issuedToken,
		DefaultTenant: tenant,
	})
	if *setCurrent {
		cfg.CurrentProfile = profName
	}

	savedPath, err := client.SaveConfig(cfg, a.configPath)
	if err != nil {
		return err
	}

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"ok":          true,
			"profile":     profName,
			"server_url":  serverURL,
			"tenant":      tenant,
			"username":    userName,
			"config_path": savedPath,
		})
	}
	if userName != "" {
		fmt.Fprintf(a.stdout, "Logged in as %s (profile %q -> %s)\n", userName, profName, savedPath)
	} else {
		fmt.Fprintf(a.stdout, "Saved token for profile %q -> %s\n", profName, savedPath)
	}
	return nil
}

func (a *app) cmdAuthWhoami(ctx context.Context, args []string) error {
	fs := a.newFlagSet("auth whoami")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	user, err := c.Me(ctx)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(user)
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "ID\t%s\n", user.ID)
	fmt.Fprintf(tw, "USERNAME\t%s\n", user.Username)
	fmt.Fprintf(tw, "EMAIL\t%s\n", user.Email)
	fmt.Fprintf(tw, "ROLE\t%s\n", user.Role)
	fmt.Fprintf(tw, "TENANT\t%s\n", user.TenantID)
	return tw.Flush()
}

func (a *app) cmdAuthToken(args []string) error {
	fs := a.newFlagSet("auth token")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(a.token) != "" {
		if a.jsonOut {
			return a.printJSON(map[string]string{"token": a.token})
		}
		fmt.Fprintln(a.stdout, a.token)
		return nil
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	p := cfg.Resolve(a.profile)
	if p.Token == "" {
		return errUsage("no token configured; run 'compute auth login' or set COMPUTE_API_TOKEN")
	}
	if a.jsonOut {
		return a.printJSON(map[string]string{"token": p.Token})
	}
	fmt.Fprintln(a.stdout, p.Token)
	return nil
}
