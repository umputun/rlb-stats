---
worth: later
where: .github/workflows/docker.yml
added: 2026-12-05
---
# v-prefixed branch push publishes an image and moves :latest

Docker Build treats any name starting with `v` as a release. The `build` job's `if:` accepts
`startsWith(github.event.workflow_run.head_branch, 'v')`, and the "set docker tag" step sets
`is_release=true` for `HEAD_BRANCH == v*`. A `workflow_run` event carries only `head_branch`, with no
ref type, so a pushed branch such as `vendor-bump` or `v2-dev` looks the same as tag `v1.2.3`: CI passes,
the image is published as `:<branch>`, and `:latest` moves to unreleased code.

Only push-rights holders can trigger it since PR #70 restricted publishing to push events from this
repository; the condition itself dates from PR #54. No `v` branch or tag exists yet.

Fix: move `:latest` (and publish a version tag) only when a tag named `head_branch` exists at
`head_sha`, e.g. a `git ls-remote --tags` check in "set docker tag". A version regex alone is not
enough: it still admits a branch named `v1.2.3`.
