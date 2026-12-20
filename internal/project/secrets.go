package project

// ResolveExecSecrets resolves declared secret names strictly in memory using
// lookup. It returns a map of resolved secret values and a list of names that
// could not be resolved.
func ResolveExecSecrets(names []string, lookup func(string) (string, bool)) (resolved map[string]string, missing []string) {
	resolved = make(map[string]string)
	seenMissing := make(map[string]struct{})
	for _, name := range names {
		if name == "" {
			continue
		}
		if lookup == nil {
			if _, ok := seenMissing[name]; !ok {
				seenMissing[name] = struct{}{}
				missing = append(missing, name)
			}
			continue
		}
		val, ok := lookup(name)
		if ok {
			resolved[name] = val
		} else {
			if _, dup := seenMissing[name]; !dup {
				seenMissing[name] = struct{}{}
				missing = append(missing, name)
			}
		}
	}
	return resolved, missing
}

// RedactEnvForLog returns a copy of env with any variable named in secretNames
// replaced by "[REDACTED]". The input map is never modified.
func RedactEnvForLog(env map[string]string, secretNames []string) map[string]string {
	out := make(map[string]string, len(env))
	if len(env) == 0 {
		return out
	}
	secretSet := make(map[string]struct{}, len(secretNames))
	for _, name := range secretNames {
		if name != "" {
			secretSet[name] = struct{}{}
		}
	}
	for k, v := range env {
		if _, isSecret := secretSet[k]; isSecret {
			out[k] = "[REDACTED]"
		} else {
			out[k] = v
		}
	}
	return out
}
