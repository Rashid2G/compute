//go:build unix

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

// ResolvedUser holds the numeric UID/GID, supplementary groups, and metadata
// resolved from a Request.User specification.
type ResolvedUser struct {
	Uid        uint32
	Gid        uint32
	Groups     []uint32
	Username   string
	HomeDir    string
	Credential *syscall.Credential
}

// ResolveUserCredential parses and resolves a user specification into a Unix
// syscall.Credential. Supported formats are:
//   - "" (returns nil, nil)
//   - "<uid>" (numeric UID)
//   - "<uid>:<gid>" (numeric UID and GID)
//   - "<username>" (looked up via os/user.Lookup)
//   - "<username>:<groupname|gid>"
//   - "<uid>:<groupname>"
//
// If the requested user or group cannot be resolved, an error is returned
// instead of falling back to root.
func ResolveUserCredential(spec string) (*ResolvedUser, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}

	userPart := spec
	groupPart := ""
	hasGroup := false
	if idx := strings.IndexByte(spec, ':'); idx >= 0 {
		userPart = strings.TrimSpace(spec[:idx])
		groupPart = strings.TrimSpace(spec[idx+1:])
		hasGroup = true
	}

	if userPart == "" {
		return nil, fmt.Errorf("invalid user spec %q: empty user", spec)
	}
	if hasGroup && groupPart == "" {
		return nil, fmt.Errorf("invalid user spec %q: empty group", spec)
	}

	var ru ResolvedUser
	var uidSet, gidSet bool

	if parsedUID, err := strconv.ParseUint(userPart, 10, 32); err == nil {
		ru.Uid = uint32(parsedUID)
		uidSet = true
		if u, lookupErr := user.LookupId(userPart); lookupErr == nil {
			ru.Username = u.Username
			ru.HomeDir = u.HomeDir
			if parsedGID, gErr := strconv.ParseUint(u.Gid, 10, 32); gErr == nil {
				ru.Gid = uint32(parsedGID)
				gidSet = true
			}
			ru.Groups = lookupSupplementaryGroups(u)
		}
	} else {
		u, lookupErr := user.Lookup(userPart)
		if lookupErr != nil {
			return nil, fmt.Errorf("unknown user %q: %w", userPart, lookupErr)
		}
		parsedUID, err := strconv.ParseUint(u.Uid, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid uid %q for user %q: %w", u.Uid, userPart, err)
		}
		ru.Uid = uint32(parsedUID)
		uidSet = true
		ru.Username = u.Username
		ru.HomeDir = u.HomeDir
		if parsedGID, gErr := strconv.ParseUint(u.Gid, 10, 32); gErr == nil {
			ru.Gid = uint32(parsedGID)
			gidSet = true
		}
		ru.Groups = lookupSupplementaryGroups(u)
	}

	if hasGroup {
		if parsedGID, err := strconv.ParseUint(groupPart, 10, 32); err == nil {
			ru.Gid = uint32(parsedGID)
			gidSet = true
		} else {
			g, lookupErr := user.LookupGroup(groupPart)
			if lookupErr != nil {
				return nil, fmt.Errorf("unknown group %q: %w", groupPart, lookupErr)
			}
			parsedGID, err := strconv.ParseUint(g.Gid, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("invalid gid %q for group %q: %w", g.Gid, groupPart, err)
			}
			ru.Gid = uint32(parsedGID)
			gidSet = true
		}
	}

	if !uidSet {
		return nil, fmt.Errorf("failed to resolve uid for %q", spec)
	}
	if !gidSet {
		ru.Gid = ru.Uid
	}

	ru.Credential = &syscall.Credential{
		Uid:    ru.Uid,
		Gid:    ru.Gid,
		Groups: ru.Groups,
	}
	return &ru, nil
}

func lookupSupplementaryGroups(u *user.User) []uint32 {
	if u == nil {
		return nil
	}
	gids, err := u.GroupIds()
	if err != nil || len(gids) == 0 {
		return nil
	}
	groups := make([]uint32, 0, len(gids))
	for _, g := range gids {
		if id, err := strconv.ParseUint(g, 10, 32); err == nil {
			groups = append(groups, uint32(id))
		}
	}
	return groups
}

// applyUserCredential resolves req.User and applies syscall.Credential plus
// HOME/USER environment defaults to cmd.
func applyUserCredential(cmd *exec.Cmd, req Request) error {
	ru, err := ResolveUserCredential(req.User)
	if err != nil {
		return err
	}
	if ru == nil {
		return nil
	}

	// Only attach Credential when running as root or switching away from the
	// current process uid/gid. On Linux, unprivileged processes fail with EPERM
	// if they call setgroups/setresuid even for their own uid/gid.
	if os.Geteuid() == 0 || ru.Uid != uint32(os.Geteuid()) || ru.Gid != uint32(os.Getegid()) {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.Credential = ru.Credential
	}

	// Ensure HOME/USER are populated when not explicitly overridden in req.Env.
	env := cmd.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	if ru.HomeDir != "" && !hasEnvKey(req.Env, "HOME") {
		env = setEnvKey(env, "HOME", ru.HomeDir)
	}
	if ru.Username != "" && !hasEnvKey(req.Env, "USER") {
		env = setEnvKey(env, "USER", ru.Username)
	}
	cmd.Env = env
	return nil
}

func hasEnvKey(m map[string]string, key string) bool {
	if m == nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func setEnvKey(env []string, key, val string) []string {
	prefix := key + "="
	entry := prefix + val
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = entry
			return env
		}
	}
	return append(env, entry)
}
