## Summary

- What changed and why:

## Upgrade & Host-State Impact

*(Required when changing `internal/network`, `internal/node/network`, `internal/runtime`, `internal/storage`, `internal/store/migrations`, `internal/config`, or `scripts/`.)*

- [ ] No existing host/DB state affected (fresh and upgraded hosts behave identically), **OR**
- [ ] Existing host/DB state from prior versions was inventoried and handled cleanly on startup/cutover:
  - Legacy state affected (e.g. `iptables` rules, bridges, disks, DB schema, config):
  - Automatic cleanup / migration behavior:
  - Dirty-state upgrade unit test added/updated:

## Verification

- [ ] `gofmt -l ./cmd ./internal ./pkg`
- [ ] `make vet` / `go vet ./...`
- [ ] Focused `go test` (and `-race` where available)
- [ ] Web typecheck/build/tests (if `web/` changed)
- [ ] `shellcheck -S error scripts/*.sh` / `./scripts/validate-compose.sh` (if scripts or compose changed)
- [ ] Post-deploy live smoke check (`./scripts/smoke-deploy.sh`) run on a KVM host (or noted why not run)

## Linked Issues

- <!-- `Closes #<n>` or `Refs #<n>` -->
