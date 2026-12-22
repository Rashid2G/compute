package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	computeclient "github.com/Rashid2G/compute/pkg/client"
	"golang.org/x/term"
)

type CLIConfigFile struct {
	APIKey string `json:"api_key,omitempty"`
	Email  string `json:"email,omitempty"`
	UserID string `json:"user_id,omitempty"`
	OrgID  string `json:"org_id,omitempty"`
}

func saveCLIConfig(conf CLIConfigFile) (string, error) {
	return computeclient.SaveCLIConfigFile(conf)
}

func formatKeyTimestamp(raw interface{}) string {
	if raw == nil {
		return "-"
	}
	var ms int64
	switch v := raw.(type) {
	case float64:
		ms = int64(v)
	case int64:
		ms = v
	case int:
		ms = int64(v)
	case json.Number:
		if i, err := v.Int64(); err == nil {
			ms = i
		} else if f, err := v.Float64(); err == nil {
			ms = int64(f)
		}
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return "-"
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC().Format("2006-01-02 15:04:05")
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			ms = i
		} else if f, err := strconv.ParseFloat(s, 64); err == nil {
			ms = int64(f)
		} else {
			return s
		}
	default:
		return fmt.Sprintf("%v", raw)
	}
	if ms <= 0 {
		return "-"
	}
	if ms > 1e11 {
		return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05")
	}
	return time.Unix(ms, 0).UTC().Format("2006-01-02 15:04:05")
}

// apiKeyStatus reports whether an API key has been revoked.
func apiKeyStatus(raw interface{}) string {
	if raw == nil {
		return "active"
	}
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" || s == "-" || strings.HasPrefix(s, "0001-01-01") || strings.HasPrefix(s, "1970-01-01") {
			return "active"
		}
		return "revoked"
	case float64:
		if v <= 0 {
			return "active"
		}
		return "revoked"
	case int64:
		if v <= 0 {
			return "active"
		}
		return "revoked"
	case int:
		if v <= 0 {
			return "active"
		}
		return "revoked"
	case json.Number:
		if i, err := v.Int64(); err == nil && i <= 0 {
			return "active"
		}
		return "revoked"
	default:
		return "revoked"
	}
}

func handleAuthCommand(ctx context.Context, client *DaemonClient, args []string) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Println("Usage: compute auth <login|signup|whoami|keys|logout> [options]")
		return
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "login":
		loginCmd := flag.NewFlagSet("auth login", flag.ExitOnError)
		username := loginCmd.String("username", "", "Username or email")
		password := loginCmd.String("password", "", "User password")
		loginCmd.Parse(subArgs)

		var stdinReader *bufio.Reader
		readLine := func() string {
			if stdinReader == nil {
				stdinReader = bufio.NewReader(os.Stdin)
			}
			line, _ := stdinReader.ReadString('\n')
			return strings.TrimRight(line, "\r\n")
		}

		if *username == "" {
			fmt.Print("Username/Email: ")
			*username = strings.TrimSpace(readLine())
		}
		if *password == "" {
			fmt.Print("Password: ")
			if term.IsTerminal(int(os.Stdin.Fd())) {
				pwBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
				fmt.Println()
				if err == nil {
					*password = strings.TrimRight(string(pwBytes), "\r\n")
				}
			} else {
				*password = readLine()
			}
		}

		if *username == "" || *password == "" {
			fmt.Fprintln(os.Stderr, "Error: username and password are required")
			os.Exit(1)
		}

		token, user, err := client.Login(ctx, *username, *password)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Login failed: %v\n", err)
			os.Exit(1)
		}

		// Set token in client so we can create an API key
		client.SetAPIKey(token)

		// Create a long-lived machine API key for the CLI
		apiKey, err := client.CreateAPIKey(ctx, "cli-"+*username, 0)
		if err != nil {
			// Fallback to session token
			apiKey = token
		}

		userID := ""
		email := ""
		if user != nil {
			if id, ok := user["id"].(string); ok {
				userID = id
			}
			if em, ok := user["email"].(string); ok {
				email = em
			}
		}

		savedPath, saveErr := saveCLIConfig(CLIConfigFile{
			APIKey: apiKey,
			Email:  email,
			UserID: userID,
		})
		if saveErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to save credentials locally: %v\n", saveErr)
		}

		fmt.Printf("Login successful! Logged in as %s\n", email)
		if apiKey != "" && apiKey != token {
			if savedPath != "" {
				fmt.Printf("New CLI API key configured in %s\n", savedPath)
			} else {
				fmt.Println("New CLI API key configured in ~/.compute/config.json")
			}
		}

	case "signup":
		signupCmd := flag.NewFlagSet("auth signup", flag.ExitOnError)
		email := signupCmd.String("email", "", "User email")
		username := signupCmd.String("username", "", "Username")
		name := signupCmd.String("name", "", "Display name")
		password := signupCmd.String("password", "", "Password")
		signupCmd.Parse(subArgs)

		if *email == "" || *username == "" || *password == "" {
			fmt.Fprintln(os.Stderr, "Usage: compute auth signup --email <email> --username <username> --password <pw> [--name <name>]")
			os.Exit(1)
		}

		if *name == "" {
			*name = *username
		}

		if err := client.Signup(ctx, *email, *username, *name, *password); err != nil {
			fmt.Fprintf(os.Stderr, "Signup failed: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Signup successful for %s! You can now log in with: compute auth login\n", *email)

	case "whoami", "me":
		fs := flag.NewFlagSet("auth whoami", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output user as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		me, err := client.GetMe(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v (Are you logged in?)\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(me)
			return
		}

		userObj, _ := me["user"].(map[string]interface{})
		fmt.Println("Current User:")
		if userObj != nil {
			fmt.Printf("  ID:           %v\n", userObj["id"])
			fmt.Printf("  Email:        %v\n", userObj["email"])
			fmt.Printf("  Username:     %v\n", userObj["username"])
			fmt.Printf("  Display Name: %v\n", userObj["display_name"])
			fmt.Printf("  System Role:  %v\n", userObj["role"])
		}
		if orgID, ok := me["org_id"].(string); ok && orgID != "" {
			fmt.Printf("  Org ID:       %s\n", orgID)
		}
		if role, ok := me["role"].(string); ok && role != "" {
			fmt.Printf("  Org Role:     %s\n", role)
		}

	case "keys":
		if len(subArgs) == 0 || subArgs[0] == "list" || subArgs[0] == "ls" {
			var listArgs []string
			if len(subArgs) > 1 {
				listArgs = subArgs[1:]
			}
			fs := flag.NewFlagSet("auth keys list", flag.ContinueOnError)
			fs.SetOutput(os.Stderr)
			asJSON := fs.Bool("json", false, "Output API keys as JSON")
			if err := fs.Parse(reorderFlagsFirst(listArgs, nil)); err != nil {
				os.Exit(1)
			}
			keys, err := client.ListAPIKeys(ctx)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error listing API keys: %v\n", err)
				os.Exit(1)
			}
			if shouldJSON(*asJSON) {
				if keys == nil {
					keys = []map[string]interface{}{}
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(keys)
				return
			}
			if len(keys) == 0 {
				fmt.Println("No API keys found. Create one with: compute auth keys create --name <name>")
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tKEY PREFIX\tSTATUS\tCREATED AT")
			for _, k := range keys {
				prefix := ""
				if p, ok := k["prefix"].(string); ok {
					prefix = p
				} else if p, ok := k["key_prefix"].(string); ok {
					prefix = p
				}
				fmt.Fprintf(w, "%v\t%v\t%s...\t%s\t%s\n", k["id"], k["name"], prefix, apiKeyStatus(k["revoked_at"]), formatKeyTimestamp(k["created_at"]))
			}
			w.Flush()
			return
		}

		keyAction := subArgs[0]
		switch keyAction {
		case "create":
			createCmd := flag.NewFlagSet("auth keys create", flag.ExitOnError)
			name := createCmd.String("name", "cli-key", "Descriptive key name")
			createCmd.Parse(subArgs[1:])

			key, err := client.CreateAPIKey(ctx, *name, 0)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to create API key: %v\n", err)
				os.Exit(1)
			}
			fmt.Println("API Key Created Successfully!")
			fmt.Printf("Key: %s\n", key)
			fmt.Println("Save this key securely. It will not be shown again.")

		case "revoke", "delete", "rm":
			if len(subArgs) < 2 {
				fmt.Fprintln(os.Stderr, "Usage: compute auth keys revoke <key-id>")
				os.Exit(1)
			}
			keyID := subArgs[1]
			if err := client.RevokeAPIKey(ctx, keyID); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to revoke key: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("API key %s revoked.\n", keyID)

		default:
			fmt.Fprintf(os.Stderr, "Unknown keys action: %s\n", keyAction)
			os.Exit(1)
		}

	case "logout":
		_ = computeclient.RemoveCLIConfigFiles()
		fmt.Println("Logged out successfully. Removed credentials.")

	default:
		fmt.Fprintf(os.Stderr, "Unknown auth command '%s'. Available: login, signup, whoami, keys, logout\n", sub)
		os.Exit(1)
	}
}
