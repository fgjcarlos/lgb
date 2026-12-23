# Contributing to LGB

Thanks for your interest in LGB. The project is public and feedback is welcome, but it is currently maintainer-led. The maintainer decides what fits the roadmap and when changes are merged.

## Governance

- Project direction, roadmap prioritization, and final merge decisions belong to @fgjcarlos.
- Issues and pull requests that do not align with the roadmap may be closed, even if the idea is valid in general.
- Please keep discussions practical, respectful, and focused on LGB's goal: a bidirectional gateway between Rockwell PLCs and open IIoT standards.

## Before opening an issue

Use issues for actionable work:

- Bug reports with reproduction steps.
- Focused feature proposals.
- Documentation improvements.
- Small implementation tasks from the roadmap.

Please do not use issues for broad support requests, vague ideas, generic SCADA questions, or unrelated Rockwell troubleshooting. Low-context issues may be closed.

## Before opening a pull request

For non-trivial changes, open an issue first and wait for maintainer feedback before investing time.

Pull requests should:

- Target the `main` branch.
- Be small and focused on one topic.
- Reference an issue whenever possible.
- Include tests when behavior changes.
- Update documentation when user-facing behavior changes.
- Avoid unrelated formatting or refactoring.
- Avoid committing secrets, real credentials, real PLC IP addresses, broker URLs, certificates, or local machine paths.

## Development workflow

1. Fork the repository.
2. Create a branch from `main`.
3. Make a focused change.
4. Run the relevant checks locally.
5. Open a pull request using the PR template.

For the Go backend, run:

```bash
go test ./...
```

If you touch the PLC driver, MQTT, Sparkplug B, the config watcher or the server
startup, also run the tests that use real services. They need an MQTT broker:

```bash
docker run --rm -d --name lgb-test-mqtt -p 127.0.0.1:1883:1883 \
  eclipse-mosquitto:2.0 mosquitto -c /mosquitto-no-auth.conf
make test-integration
make test-e2e
docker stop lgb-test-mqtt
```

To build the local gateway binary (the SPA is embedded in it), build the UI
first and then compile Go with Make:

```bash
make build-with-ui
```

`bin/` is ignored and generated binaries should not be committed. Version tags
(`v*.*.*`) trigger a GitHub Release containing Linux, Windows, and macOS
archives for amd64 and arm64, plus SHA-256 checksums. The same release publishes
a multi-platform `ghcr.io/fgjcarlos/lgb:<tag>` image. Pull requests touching
release inputs run a GoReleaser snapshot; no image or release is published from
pull requests.

## Review and merge policy

- All changes to `main` go through pull requests.
- The `Backend tests` and `Frontend build` checks must pass before merging.
- `main` keeps a linear history: PRs are squashed or rebased, not merged with a merge commit.
- Conversations must be resolved before merge.
- The maintainer may request changes, re-scope a PR, or close it if it does not fit the roadmap.

## Security

Do not report security issues in public issues. See [SECURITY.md](./SECURITY.md).
