# Contributing

Thank you for improving local-rwx. Start by reading `agents/PLAN.md`; its correctness rules are release blockers, not suggestions.

## Development

Requirements: Go from `go.mod`, Docker, kind, kubectl, Helm 3, and GNU Make.

Before opening a change:

```sh
make generate
make test
make build
make verify
```

For data-path, controller, manifest, chart, or Kubernetes behavior changes, also run:

```sh
make e2e
make packaging-acceptance
```

Do not hand-edit `deploy/manifest/local-rwx.yaml`; change `deploy/generate/main.go`, regenerate, and synchronize the Helm and Kustomize install paths. Add focused tests before changing production behavior. Report exact commands and real output; never invent benchmark or acceptance results.

`charts/local-rwx/Chart.yaml` is the release-version source. Keep `version` and `appVersion` equal. The generator derives image tags from `appVersion`, Helm uses it when image tags are empty, and the release workflow rejects a Git tag that does not match it.

## Sign-off (DCO)

This project uses the [Developer Certificate of Origin](https://developercertificate.org/),
not a CLA. Every commit needs a `Signed-off-by` line matching the author, which `git commit -s`
adds:

```sh
git commit -s -m "fix(provisioner): ..."
```

Amend an unsigned commit with `git commit -s --amend`, or a series with
`git rebase --signoff <base>`. Signing off certifies you wrote the change or have the right to
submit it under Apache-2.0; it is not a copyright assignment.

## Changes and review

Keep commits small and use Conventional Commit subjects. Explain user-visible failure modes and ensure errors produce actionable PVC Events. New RBAC verbs, capabilities, host mounts, or outward-facing release actions require explicit review. Do not push images, charts, tags, or releases from a contribution workflow.

Security issues must follow `SECURITY.md`, not a public issue.
